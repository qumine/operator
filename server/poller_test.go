package server

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentv1 "github.com/qumine/operator/api/agent/v1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/agent"
	"github.com/qumine/operator/optest"
)

type countingAgents struct {
	mu    sync.Mutex
	calls map[string]int
}

func (a *countingAgents) Status(_ context.Context, ep agent.Endpoint) (agentv1.Status, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls[ep.Address]++
	return agentv1.Status{State: agentv1.StateRunning, Players: agentv1.Players{Online: 2, Max: 20}}, nil
}

func (a *countingAgents) count(address string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.calls[address]
}

// A server's agent is polled and its running time ticked while a pass finds
// its Pod ready, and its first reading enqueues the server. A pass that
// finds the server stopped, asleep or gone ends that server's goroutine,
// and Start returns only once every goroutine ended.
func TestPollerStopsWithItsServer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		agents := &countingAgents{calls: map[string]int{}}
		var mu sync.Mutex
		ticks := map[types.UID]int{}
		p := newPoller(agents, func(uid types.UID, _ string) {
			mu.Lock()
			defer mu.Unlock()
			ticks[uid]++
		})
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error)
		go func() { done <- p.Start(ctx) }()
		stopped, running := types.NamespacedName{Namespace: "games", Name: "stopped"}, types.NamespacedName{Namespace: "games", Name: "running"}
		p.watch(ctx, pollTarget{server: stopped, uid: "uid-stopped", endpoint: agent.Endpoint{Address: "10.0.0.1:8080"}})
		p.watch(ctx, pollTarget{server: running, uid: "uid-running", endpoint: agent.Endpoint{Address: "10.0.0.2:8080"}})
		for range 2 {
			<-p.changed
		}
		if r, ok := p.reading(running); !ok || r.players.Online != 2 || !r.used {
			t.Fatalf("reading = %+v, %v; want two players and the used bytes", r, ok)
		}

		p.watch(ctx, pollTarget{server: stopped})
		synctest.Wait()
		if _, ok := p.reading(stopped); ok {
			t.Error("the stopped server keeps its reading")
		}
		polls := agents.count("10.0.0.1:8080")
		time.Sleep(3 * playersPollPeriod)
		synctest.Wait()
		if n := agents.count("10.0.0.1:8080"); n != polls {
			t.Errorf("the stopped server's agent was polled %d more times", n-polls)
		}
		if n := agents.count("10.0.0.2:8080"); n != 4 {
			t.Errorf("the running server's agent was polled %d times in three periods, want 4", n)
		}
		mu.Lock()
		if ticks["uid-running"] != 4 || ticks["uid-stopped"] != polls {
			t.Errorf("ticks = %v; want 4 for the running server and %d for the stopped one", ticks, polls)
		}
		mu.Unlock()

		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}

// crashingAgents answers until crashed is set.
type crashingAgents struct{ crashed atomic.Bool }

func (a *crashingAgents) Status(context.Context, agent.Endpoint) (agentv1.Status, error) {
	if a.crashed.Load() {
		return agentv1.Status{}, errors.New("connection refused")
	}
	return agentv1.Status{State: agentv1.StateRunning}, nil
}

// A tick counts running time only once the agent answered, and only for
// the session its poll started for: the time between a session's last tick
// and its stop is lost when a pass sees the stop, as it was when only passes
// counted.
func TestTicksNeedTheAgentsAnswer(t *testing.T) {
	for _, c := range []struct {
		name string
		then func(*Reconciler, *v1alpha1.MinecraftServer, *corev1.Pod, *crashingAgents, *string)
	}{
		{"the agent stopped answering", func(_ *Reconciler, _ *v1alpha1.MinecraftServer, _ *corev1.Pod, a *crashingAgents, _ *string) {
			a.crashed.Store(true)
		}},
		{"a pass saw a newer session", func(r *Reconciler, srv *v1alpha1.MinecraftServer, pod *corev1.Pod, _ *crashingAgents, session *string) {
			pod.Status.ContainerStatuses[0].RestartCount++
			srv.Status.Usage, *session, _ = r.accountUsage(srv, pod, *session)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := &Reconciler{}
				srv := optest.NewServer("crashed", "crashed")
				srv.UID = "8f2b9a1e-4c3d-4e5f-9a6b-7c8d9e0f1a2b"
				pod := &corev1.Pod{UID: "pod-1", Status: corev1.PodStatus{Phase: corev1.PodRunning,
					ContainerStatuses: []corev1.ContainerStatus{{Name: "server", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}}}
				usage, session, _ := r.accountUsage(srv, pod, "")
				srv.Status.Usage = usage
				agents := &crashingAgents{}
				p := newPoller(agents, r.tickUsage)
				ctx, cancel := context.WithCancel(t.Context())
				done := make(chan error)
				go func() { done <- p.Start(ctx) }()
				p.watch(ctx, pollTarget{server: client.ObjectKeyFromObject(srv), uid: srv.UID, session: session, endpoint: agent.Endpoint{Address: "10.0.0.1:8080"}})
				<-p.changed

				c.then(r, srv, pod, agents, &session)
				time.Sleep(playersPollPeriod)
				synctest.Wait()
				pod.Status.ContainerStatuses[0].State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1}}
				usage = srv.Status.Usage
				if u, _, _ := r.accountUsage(srv, pod, session); u != nil {
					usage = u
				}
				if usage.RunningSeconds != 0 {
					t.Errorf("running seconds = %d, want 0: no answer confirmed the open session", usage.RunningSeconds)
				}
				cancel()
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}

// An agent that never answers, while the Pod stays ready, still gives a pass
// every minute, so a stop loses at most a minute: the passes count running
// time from the Pod's container state, and the poller ticks none.
func TestPassesWhileTheAgentIsSilent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &Reconciler{}
		srv := optest.NewServer("silent", "silent")
		srv.UID = "8f2b9a1e-4c3d-4e5f-9a6b-7c8d9e0f1a2b"
		pod := &corev1.Pod{UID: "pod-1", Status: corev1.PodStatus{Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{{Name: "server", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}}}
		usage, session, _ := r.accountUsage(srv, pod, "")
		srv.Status.Usage = usage
		agents := &crashingAgents{}
		agents.crashed.Store(true)
		var ticks atomic.Int32
		p := newPoller(agents, func(uid types.UID, s string) {
			ticks.Add(1)
			r.tickUsage(uid, s)
		})
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error)
		go func() { done <- p.Start(ctx) }()
		var mu sync.Mutex
		passes := 0
		pass := func() {
			var u *v1alpha1.UsageStatus
			if u, session, _ = r.accountUsage(srv, pod, session); u != nil {
				srv.Status.Usage = u
			}
		}
		go func() {
			for {
				select {
				case <-p.changed:
				case <-ctx.Done():
					return
				}
				mu.Lock()
				passes++
				pass()
				mu.Unlock()
			}
		}()
		p.watch(ctx, pollTarget{server: client.ObjectKeyFromObject(srv), uid: srv.UID, session: session, endpoint: agent.Endpoint{Address: "10.0.0.1:8080"}})

		start := time.Now()
		time.Sleep(10*playersPollPeriod - time.Second)
		synctest.Wait()
		mu.Lock()
		pod.Status.ContainerStatuses[0].State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1}}
		pass()
		lost := time.Since(start) - time.Duration(srv.Status.Usage.RunningSeconds)*time.Second
		if passes != 10 || lost > playersPollPeriod {
			t.Errorf("%d passes in 10 minutes and the stop lost %v; want 10 and at most %v", passes, lost, playersPollPeriod)
		}
		mu.Unlock()
		if n := ticks.Load(); n != 0 {
			t.Errorf("the poller ticked %d times without an answer", n)
		}
		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}

// emptyingAgents reports two players on the first read and none after.
type emptyingAgents struct{ reads atomic.Int32 }

func (a *emptyingAgents) Status(context.Context, agent.Endpoint) (agentv1.Status, error) {
	if a.reads.Add(1) == 1 {
		return agentv1.Status{State: agentv1.StateRunning, Players: agentv1.Players{Online: 2, Max: 20}}, nil
	}
	return agentv1.Status{State: agentv1.StateRunning}, nil
}

// A restarted poll publishes its first reading, also one that equals the
// zero reading: players that dropped to 0 across the restart reach the
// status at the first read.
func TestFirstReadingIsPublished(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPoller(&emptyingAgents{}, func(types.UID, string) {})
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error)
		go func() { done <- p.Start(ctx) }()
		srv := types.NamespacedName{Namespace: "games", Name: "emptied"}
		ready := pollTarget{server: srv, uid: "uid", session: "pod-1/0", endpoint: agent.Endpoint{Address: "10.0.0.1:8080"}}
		p.watch(ctx, ready)
		<-p.changed
		p.watch(ctx, pollTarget{server: srv})
		p.watch(ctx, ready)
		time.Sleep(playersPollPeriod)
		synctest.Wait()
		if r, ok := p.reading(srv); !ok || r.players != (v1alpha1.PlayersStatus{}) {
			t.Errorf("reading = %+v, %v; want 0 players published", r, ok)
		}
		select {
		case <-p.changed:
		default:
			t.Error("the first reading did not enqueue the server")
		}
		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}

// growingAgents reports more used bytes on every read.
type growingAgents struct {
	mu    sync.Mutex
	reads int
}

func (a *growingAgents) Status(context.Context, agent.Endpoint) (agentv1.Status, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.reads++
	return agentv1.Status{State: agentv1.StateRunning, DataUsedBytes: int64(a.reads) * 1000}, nil
}

// Readiness that flaps restarts a server's poll, but not its cadences: its
// agent is still read at most once a playersPollPeriod, and its used bytes
// refreshed at most every usedBytesPollEvery.
func TestPollCadencesSurviveRestarts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		agents := &growingAgents{}
		p := newPoller(agents, func(types.UID, string) {})
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error)
		go func() { done <- p.Start(ctx) }()
		srv := types.NamespacedName{Namespace: "games", Name: "flapping"}
		var used []int64
		go func() {
			for {
				select {
				case <-p.changed:
				case <-ctx.Done():
					return
				}
				if r, ok := p.reading(srv); ok && r.used && !slices.Contains(used, r.usedBytes) {
					used = append(used, r.usedBytes)
				}
			}
		}()
		// For 5 minutes, readiness flaps every 30 s: ready for 29 s, then
		// not for 1 s.
		ready := pollTarget{server: srv, uid: "uid", session: "pod-1/0", endpoint: agent.Endpoint{Address: "10.0.0.1:8080"}}
		for range usedBytesPollEvery / (30 * time.Second) {
			p.watch(ctx, ready)
			time.Sleep(29 * time.Second)
			p.watch(ctx, pollTarget{server: srv})
			time.Sleep(time.Second)
		}
		synctest.Wait()
		if agents.reads != 5 {
			t.Errorf("the agent was read %d times in 5 minutes, want 5", agents.reads)
		}
		if len(used) != 1 {
			t.Errorf("used bytes refreshed as %v in 5 minutes, want once", used)
		}
		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}
