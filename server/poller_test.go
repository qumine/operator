package server

import (
	"context"
	"errors"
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

// startPoller runs p until the test ends, which fails unless Start then returns
// without an error.
func startPoller(t *testing.T, p *poller) {
	t.Helper()
	done := make(chan error)
	go func() { done <- p.Start(t.Context()) }()
	t.Cleanup(func() {
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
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
		startPoller(t, p)
		stopped, running := types.NamespacedName{Namespace: "games", Name: "stopped"}, types.NamespacedName{Namespace: "games", Name: "running"}
		p.watch(t.Context(), pollTarget{server: stopped, uid: "uid-stopped", endpoint: agent.Endpoint{Address: "10.0.0.1:8080"}})
		p.watch(t.Context(), pollTarget{server: running, uid: "uid-running", endpoint: agent.Endpoint{Address: "10.0.0.2:8080"}})
		for range 2 {
			<-p.changed
		}
		if r, ok := p.reading(running); !ok || r.players.Online != 2 || !r.used {
			t.Fatalf("reading = %+v, %v; want two players and the used bytes", r, ok)
		}

		p.watch(t.Context(), pollTarget{server: stopped})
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
	})
}

// crashingAgents answers until crashed is set.
type crashingAgents struct{ crashed atomic.Bool }

func (a *crashingAgents) Status(context.Context, agent.Endpoint) (agentv1.Status, error) {
	if a.crashed.Load() {
		return agentv1.Status{}, errors.New("connection refused")
	}
	return agentv1.Status{State: agentv1.StateRunning, Voice: &agentv1.VoiceStatus{Probe: true, Gateways: 1}}, nil
}

// Without the agent's answer nothing is known about the voice bridge, Geyser or
// the map, so their last health is dropped. Its return enqueues the server,
// also when everything is as it was before.
func TestPollerDropsHealthWhileTheAgentIsAway(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		agents := &crashingAgents{}
		p := newPoller(agents, func(types.UID, string) {})
		p.check = func(_ context.Context, url string) error {
			if url != "http://10.0.0.1:19132/v1/join" && url != "http://10.0.0.1:8100/settings.json" {
				return errors.New("not found")
			}
			return nil
		}
		startPoller(t, p)
		var enqueued atomic.Int32
		go func() {
			for {
				select {
				case <-p.changed:
					enqueued.Add(1)
				case <-t.Context().Done():
					return
				}
			}
		}()
		srv := types.NamespacedName{Namespace: "games", Name: "sidecars"}
		pod := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "geyser"}, {Name: "bluemap"}}}, Status: corev1.PodStatus{PodIP: "10.0.0.1"}}
		p.watch(t.Context(), pollTarget{server: srv, uid: "uid", session: "pod-1/0", endpoint: agent.Endpoint{Address: "10.0.0.1:8080"},
			geyser: geyserURL(pod), blueMap: blueMapURL(pod)})
		serving := sidecarHealth{checked: true, ready: true}
		healthy := agentReading{voice: voiceReport(&agentv1.VoiceStatus{Probe: true, Gateways: 1}), geyser: serving, blueMap: serving}
		time.Sleep(playersPollPeriod / 2) // each step then ends between two polls
		for i, step := range []struct {
			when    string
			crashed bool
			want    agentReading
		}{
			{"at first", false, healthy},
			{"without an answer", true, agentReading{}},
			{"once the agent answers again", false, healthy},
		} {
			agents.crashed.Store(step.crashed)
			time.Sleep(playersPollPeriod)
			synctest.Wait()
			if n := int(enqueued.Load()); n != i+1 {
				t.Errorf("%s: the server was enqueued %d times, want %d", step.when, n, i+1)
			}
			if r, _ := p.reading(srv); r.voice != step.want.voice || r.geyser != step.want.geyser || r.blueMap != step.want.blueMap {
				t.Errorf("%s: voice %+v, Geyser %+v, map %+v", step.when, r.voice, r.geyser, r.blueMap)
			}
		}
	})
}

// A tick counts running time only once the agent answered, and only for
// the session its poll started for: the time between a session's last tick
// and its stop is lost when a pass sees the stop.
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
				srv := identifiedServer("crashed")
				pod := runningPod()
				usage, session, _ := r.accountUsage(srv, pod, "")
				srv.Status.Usage = usage
				agents := &crashingAgents{}
				p := newPoller(agents, r.tickUsage)
				startPoller(t, p)
				p.watch(t.Context(), pollTarget{server: client.ObjectKeyFromObject(srv), uid: srv.UID, session: session, endpoint: agent.Endpoint{Address: "10.0.0.1:8080"}})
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
			})
		})
	}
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
		startPoller(t, p)
		srv := types.NamespacedName{Namespace: "games", Name: "emptied"}
		ready := pollTarget{server: srv, uid: "uid", session: "pod-1/0", endpoint: agent.Endpoint{Address: "10.0.0.1:8080"}}
		p.watch(t.Context(), ready)
		<-p.changed
		p.watch(t.Context(), pollTarget{server: srv})
		p.watch(t.Context(), ready)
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
	})
}
