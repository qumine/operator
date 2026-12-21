package server

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"

	agentv1 "github.com/qumine/operator/api/agent/v1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/agent"
	"github.com/qumine/operator/optest"
)

const (
	aliceUUID = "11111111-2222-4333-8444-555555555555"
	bobUUID   = "22222222-3333-4444-8555-666666666666"
	carolUUID = "33333333-4444-4555-8666-777777777777"
)

// The operator publishes only what the API accepts: entries with a UUID,
// name or level it refuses are left out and counted, additions beyond 32
// are counted in moreAdded, and a report that could not read the files is
// no report.
func TestAccessReportFiltered(t *testing.T) {
	now := time.Date(2026, 12, 15, 10, 0, 0, 500_000_000, time.UTC)
	rep := &agentv1.AccessReport{
		Generation: 7,
		OperatorsAdded: []agentv1.AccessOperator{
			{UUID: aliceUUID, Name: "Alice", Level: 2, BypassesPlayerLimit: true},
			{UUID: "AAAAAAAA-3333-4444-8555-666666666666", Name: "Bob", Level: 4},
			{UUID: carolUUID, Name: "Carol", Level: 0},
			{UUID: carolUUID, Name: "Carol", Level: 5},
			{UUID: carolUUID, Name: "AVeryLongPlayerName", Level: 4},
		},
		OperatorsRemoved: []agentv1.AccessPlayer{{UUID: bobUUID, Name: "Bob"}, {UUID: "", Name: "Nobody"}},
		PlayersRemoved:   []agentv1.AccessPlayer{{UUID: carolUUID, Name: ".Carol"}, {UUID: carolUUID, Name: "bad name"}},
		AllowlistEnabled: new(false),
		MoreAdded:        2,
		Invalid:          1,
	}
	for i := range 33 {
		rep.PlayersAdded = append(rep.PlayersAdded, agentv1.AccessPlayer{UUID: fmt.Sprintf("%08x-0000-4000-8000-000000000000", i), Name: fmt.Sprintf("P%d", i)})
	}
	got := accessStatus(rep, now)
	want := &v1alpha1.AccessStatus{
		Generation:       7,
		OperatorsAdded:   []v1alpha1.ServerOperator{{UUID: aliceUUID, Name: "Alice", Level: 2, BypassesPlayerLimit: true}},
		OperatorsRemoved: []v1alpha1.Player{{UUID: bobUUID, Name: "Bob"}},
		PlayersRemoved:   []v1alpha1.Player{{UUID: carolUUID, Name: ".Carol"}},
		AllowlistEnabled: new(false),
		MoreAdded:        3,
		Invalid:          1 + 4 + 1 + 1,
		ObservedTime:     metav1.Time{Time: time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)},
	}
	for i := range 32 {
		want.PlayersAdded = append(want.PlayersAdded, v1alpha1.Player{UUID: fmt.Sprintf("%08x-0000-4000-8000-000000000000", i), Name: v1alpha1.PlayerName(fmt.Sprintf("P%d", i))})
	}
	if !equality.Semantic.DeepEqual(got, want) {
		gj, _ := json.Marshal(got)
		wj, _ := json.Marshal(want)
		t.Errorf("status.access =\n%s\nwant\n%s", gj, wj)
	}
	*rep.AllowlistEnabled = true
	if *got.AllowlistEnabled {
		t.Error("status.access shares allowlistEnabled with the agent's report")
	}

	if a := accessStatus(&agentv1.AccessReport{Generation: 7}, now); a == nil || a.OperatorsAdded != nil || a.PlayersRemoved != nil {
		t.Errorf("a report without changes = %+v, want empty lists: in sync", a)
	}
	for _, rep := range []*agentv1.AccessReport{nil, {Generation: 7, Error: "ops.json: too large", OperatorsRemoved: []agentv1.AccessPlayer{{UUID: bobUUID, Name: "Bob"}}}} {
		if a := accessStatus(rep, now); a != nil {
			t.Errorf("report %+v = %+v, want none", rep, a)
		}
	}
}

// status.access describes the access generation the operator stamps, or
// nothing: a report from an older generation (the agent has not applied the
// change, or a live apply waits for the next start) is held back, and one
// published for another generation is cleared, so that nothing adopts drift
// from an older spec onto the new one.
func TestNextAccess(t *testing.T) {
	at := func(gen int64, sec int) *v1alpha1.AccessStatus {
		return &v1alpha1.AccessStatus{Generation: gen, OperatorsRemoved: []v1alpha1.Player{{UUID: bobUUID, Name: "Bob"}},
			ObservedTime: metav1.Time{Time: time.Date(2026, 12, 15, 10, 0, sec, 0, time.UTC)}}
	}
	inSync := &v1alpha1.AccessStatus{Generation: 5, ObservedTime: metav1.Time{Time: time.Date(2026, 12, 15, 11, 0, 0, 0, time.UTC)}}
	for _, c := range []struct {
		name      string
		prev, rep *v1alpha1.AccessStatus
		want      *v1alpha1.AccessStatus
	}{
		{"it replaces drift of an older generation", at(4, 1), inSync, inSync},
		{"the same content keeps its observedTime", at(5, 1), at(5, 2), at(5, 1)},
		{"it leaves drift of the stamped generation", at(5, 1), at(4, 2), at(5, 1)},
		{"it clears drift of another generation", at(4, 1), at(4, 2), nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := nextAccess(c.prev, c.rep, 5); !equality.Semantic.DeepEqual(got, c.want) {
				t.Errorf("nextAccess = %+v, want %+v", got, c.want)
			}
		})
	}
}

func TestNextAccessKeepsAgentReportIsolated(t *testing.T) {
	prev := &v1alpha1.AccessStatus{
		Generation: 5, PlayersRemoved: []v1alpha1.Player{{UUID: bobUUID, Name: "Bob"}},
		OperatorsAdded: []v1alpha1.ServerOperator{{UUID: aliceUUID, Name: "Alice", Level: 2}},
	}
	rep := prev.DeepCopy()
	rep.ObservedTime = metav1.NewTime(time.Unix(100, 0))
	if nextAccess(prev, rep, 5) != prev || rep.ObservedTime.Unix() != 100 {
		t.Fatal("an unchanged report must preserve both timestamps")
	}
	rep.OperatorsAdded[0].Level++
	got := nextAccess(prev, rep, 5)
	if !equality.Semantic.DeepEqual(got, rep) {
		t.Fatal("operator change was lost")
	}
	// Even the unchanged list must be independent when publishing a change.
	got.PlayersRemoved[0].Name = "Changed"
	if rep.PlayersRemoved[0].Name != "Bob" || prev.PlayersRemoved[0].Name != "Bob" {
		t.Fatal("new status shares player data with the agent or cache")
	}
}

// reportingAgents play the servers' agents and report access as set.
type reportingAgents struct {
	*optest.Agents
	mu     sync.Mutex
	report *agentv1.AccessReport
}

func (a *reportingAgents) Status(context.Context, agent.Endpoint) (agentv1.Status, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	var rep *agentv1.AccessReport
	if a.report != nil {
		// A fresh copy each read, as from the wire.
		raw, _ := json.Marshal(a.report)
		rep = new(agentv1.AccessReport)
		_ = json.Unmarshal(raw, rep)
	}
	return agentv1.Status{State: agentv1.StateRunning, Players: agentv1.Players{Max: 20}, Access: rep}, nil
}

func (a *reportingAgents) set(rep *agentv1.AccessReport) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.report = rep
}

// A poll that reads the same access report again keeps its reading, its
// observedTime included, and enqueues nothing; a changed report enqueues
// the server.
func TestPollerKeepsAnUnchangedAccessReport(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		agents := &reportingAgents{}
		agents.set(&agentv1.AccessReport{Generation: 3, OperatorsRemoved: []agentv1.AccessPlayer{{UUID: bobUUID, Name: "Bob"}}})
		p := newPoller(agents, func(types.UID, string) {})
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error)
		go func() { done <- p.Start(ctx) }()
		srv := types.NamespacedName{Namespace: "games", Name: "drifting"}
		p.watch(ctx, pollTarget{server: srv, uid: "uid", session: "pod-1/0", endpoint: agent.Endpoint{Address: "10.0.0.1:8080"}})
		<-p.changed
		first, _ := p.reading(srv)
		if first.access == nil || first.access.Generation != 3 || len(first.access.OperatorsRemoved) != 1 {
			t.Fatalf("access = %+v, want Bob removed at generation 3", first.access)
		}

		time.Sleep(playersPollPeriod)
		synctest.Wait()
		select {
		case <-p.changed:
			t.Error("the same report enqueued the server")
		default:
		}
		if r, _ := p.reading(srv); r.access == nil || !r.access.ObservedTime.Equal(&first.access.ObservedTime) {
			t.Errorf("the same report replaced the reading's access: %+v", r.access)
		}

		agents.set(&agentv1.AccessReport{Generation: 3})
		time.Sleep(playersPollPeriod)
		<-p.changed
		if r, _ := p.reading(srv); r.access == nil || r.access.OperatorsRemoved != nil || !r.access.ObservedTime.After(first.access.ObservedTime.Time) {
			t.Errorf("access = %+v after the drift was undone, want in sync, observed later", r.access)
		}
		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}

// In-game drift the agent reports at the stamped access generation reaches
// status.access, stays there unchanged without status writes, across other
// spec changes and while the server is stopped; a change of spec.access
// clears it until the agent reports at the new generation.
func TestAccessDriftPublished(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		agents := &reportingAgents{Agents: optest.NewAgents(optest.NewMemoryStore())}
		agents.set(&agentv1.AccessReport{Generation: 1, OperatorsRemoved: []agentv1.AccessPlayer{{UUID: aliceUUID, Name: "Alice"}},
			PlayersAdded: []agentv1.AccessPlayer{{UUID: bobUUID, Name: "Bob"}, {UUID: "not-a-uuid", Name: "Mallory"}}})
		c := optest.NewCluster(t, indexes)
		p := newPoller(agents, func(types.UID, string) {})
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error)
		go func() { done <- p.Start(ctx) }()
		go func() {
			for {
				select {
				case <-p.changed:
				case <-ctx.Done():
					return
				}
			}
		}()
		c.Run(&v1alpha1.MinecraftServerList{}, &Reconciler{Client: c, APIReader: c, OperatorNamespace: optest.OperatorNamespace,
			Agents: optest.Keyring, AgentClient: agents, Events: &events.FakeRecorder{}, Network: optest.Network, poller: p})
		c.Fixtures("drift-class", false)
		srv := c.RunningServer("drift", "drift-class", func(s *v1alpha1.MinecraftServer) {
			s.Spec.Access = &v1alpha1.Access{Operators: []v1alpha1.ServerOperator{{UUID: aliceUUID, Name: "Alice", Level: 4}},
				Allowlist: &v1alpha1.Allowlist{Enabled: true}}
		})
		synctest.Wait()
		c.Settle()
		stampedGeneration := func() int64 {
			cm := &corev1.ConfigMap{Namespace: srv.Namespace, Name: accessName(srv)}
			c.Read(cm)
			return accessGeneration(t, cm)
		}
		if g := stampedGeneration(); g != 1 {
			t.Fatalf("access generation = %d, want 1", g)
		}
		s := c.Server("drift")
		a := s.Status.Access
		if a == nil || a.Generation != 1 || len(a.OperatorsRemoved) != 1 || a.OperatorsRemoved[0].UUID != aliceUUID ||
			len(a.PlayersAdded) != 1 || a.PlayersAdded[0].Name != "Bob" || a.Invalid != 1 || a.ObservedTime.IsZero() {
			t.Fatalf("status.access = %+v, want Alice deopped and Bob added, one invalid entry", a)
		}

		time.Sleep(playersPollPeriod)
		synctest.Wait()
		c.Settle()
		if got := c.Server("drift"); got.ResourceVersion != s.ResourceVersion {
			t.Error("the same report wrote the status again")
		}

		optest.Edit(c, srv, func(s *v1alpha1.MinecraftServer) { s.Spec.RestartRequest = "motd-1" })
		c.Settle()
		if a := c.Server("drift").Status.Access; a == nil || a.Generation != 1 {
			t.Fatalf("a restart request changed status.access: %+v", a)
		}

		optest.Edit(c, srv, func(s *v1alpha1.MinecraftServer) { s.Spec.RunStrategy = v1alpha1.RunStopped })
		c.Settle()
		c.StopPodWhenScaledDown("drift")
		c.Settle()
		s = c.Server("drift")
		if s.Status.Phase != v1alpha1.ServerStopped {
			t.Fatalf("phase = %s, want Stopped", s.Status.Phase)
		}
		if a := s.Status.Access; a == nil || a.Generation != 1 || len(a.OperatorsRemoved) != 1 {
			t.Fatalf("status.access = %+v once stopped, want the last report", a)
		}

		// Hosting adopts the drift: spec.access matches the server now.
		optest.Edit(c, srv, func(s *v1alpha1.MinecraftServer) {
			s.Spec.Access = &v1alpha1.Access{Allowlist: &v1alpha1.Allowlist{Enabled: true, Players: []v1alpha1.Player{{UUID: bobUUID, Name: "Bob"}}}}
		})
		c.Settle()
		gen := stampedGeneration()
		if gen <= 1 {
			t.Fatalf("access generation = %d after the change, want a new one", gen)
		}
		if a := c.Server("drift").Status.Access; a != nil {
			t.Fatalf("status.access = %+v after spec.access changed, want none", a)
		}

		// The agent starts on the old file first: its report is held back.
		optest.Edit(c, srv, func(s *v1alpha1.MinecraftServer) { s.Spec.RunStrategy = v1alpha1.RunAlways })
		c.Settle()
		c.StartPod("drift")
		c.Settle()
		time.Sleep(playersPollPeriod)
		synctest.Wait()
		c.Settle()
		if a := c.Server("drift").Status.Access; a != nil {
			t.Fatalf("status.access = %+v from a report at the older generation, want none", a)
		}

		agents.set(&agentv1.AccessReport{Generation: gen})
		time.Sleep(playersPollPeriod)
		synctest.Wait()
		c.Settle()
		if a := c.Server("drift").Status.Access; a == nil || a.Generation != gen || a.OperatorsRemoved != nil || a.PlayersAdded != nil {
			t.Fatalf("status.access = %+v, want in sync at generation %d", a, gen)
		}
		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}

// While a restore holds a server the poller has no reading of it, and a
// poll that ran before the restore ended (an agent of the world it
// replaces) never publishes one again; only a poll started after it does.
func TestPollerForgetsReadingsAcrossARestore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		agents := &reportingAgents{}
		agents.set(&agentv1.AccessReport{Generation: 3, OperatorsRemoved: []agentv1.AccessPlayer{{UUID: bobUUID, Name: "Bob"}}})
		p := newPoller(agents, func(types.UID, string) {})
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error)
		go func() { done <- p.Start(ctx) }()
		srv := types.NamespacedName{Namespace: "games", Name: "restored"}
		target := func(session string) pollTarget {
			return pollTarget{server: srv, uid: "uid", session: session, endpoint: agent.Endpoint{Address: "10.0.0.1:8080"}}
		}
		p.watch(ctx, target("old-pod/0"))
		<-p.changed
		if _, ok := p.reading(srv); !ok {
			t.Fatal("no reading before the restore")
		}
		quiet := func(when string) {
			t.Helper()
			time.Sleep(playersPollPeriod)
			synctest.Wait()
			select {
			case <-p.changed:
				t.Errorf("a reading was published %s", when)
			default:
			}
			if r, ok := p.reading(srv); ok {
				t.Errorf("reading %+v %s, want none", r.access, when)
			}
		}

		p.hold(srv)
		if r, ok := p.reading(srv); ok {
			t.Fatalf("reading %+v once a restore holds the server, want none", r.access)
		}
		agents.set(&agentv1.AccessReport{Generation: 3, PlayersAdded: []agentv1.AccessPlayer{{UUID: aliceUUID, Name: "Alice"}}})
		quiet("by a poll from before the hold")
		// The old container restarts while the restore waits for it to stop.
		p.watch(ctx, target("old-pod/1"))
		quiet("by a poll started during the hold")

		p.release(srv)
		agents.set(&agentv1.AccessReport{Generation: 3})
		quiet("after the restore by a poll that ran during it")

		p.watch(ctx, target("restored-pod/0"))
		<-p.changed
		if r, ok := p.reading(srv); !ok || r.access == nil || r.access.OperatorsRemoved != nil || r.access.PlayersAdded != nil {
			t.Errorf("reading %+v after the restore, want the restored agent's", r.access)
		}
		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}

func TestPollAccessChangeDetection(t *testing.T) {
	player := []agentv1.AccessPlayer{{Name: "Bob", UUID: bobUUID}}
	reports := []*agentv1.AccessReport{
		nil, {Error: "read failed"}, {}, {Generation: 1}, {Invalid: 1}, {MoreAdded: 1},
		{AllowlistEnabled: new(false)}, {AllowlistEnabled: new(true)},
		{PlayersAdded: player}, {PlayersRemoved: player}, {OperatorsRemoved: player},
		{OperatorsAdded: []agentv1.AccessOperator{{Name: "Alice", UUID: aliceUUID, Level: 2}}},
	}
	now := time.Now()
	for i, first := range reports {
		prev := agentReading{}.withAccess(first, now)
		for j, second := range reports {
			next := prev.withAccess(second, now.Add(time.Minute))
			same := equality.Semantic.DeepEqual(prev.access, accessStatus(second, now))
			if (prev.access == next.access) != same {
				t.Fatalf("reports %d and %d: want unchanged=%t", i, j, same)
			}
		}
	}
}
