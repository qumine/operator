package server

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	gatewayv1alpha1 "github.com/qumine/operator/api/gateway/v1alpha1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/agent"
	"github.com/qumine/operator/optest"
	"github.com/qumine/operator/resolve"
	"github.com/qumine/operator/workload"
)

// sleepCase is an awake OnDemand server that is not idle: it was active a
// moment ago and its Pod is ready.
type sleepCase struct {
	srv   *v1alpha1.MinecraftServer
	obs   *observed
	p     resolve.Result
	route *gatewayv1alpha1.MinecraftRoute
}

func newSleepCase(token string) sleepCase {
	now := metav1.Now()
	route := &gatewayv1alpha1.MinecraftRoute{UID: "route-1", Generation: 2,
		Status: gatewayv1alpha1.MinecraftRouteStatus{WakeRequests: 4}}
	route.Spec.ParentRefs = append(route.Spec.ParentRefs, optest.Class().Spec.Exposure.Gateway.ParentRef)
	pod := &corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodRunning,
		Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: now}},
		ContainerStatuses: []corev1.ContainerStatus{{Name: "server", Ready: true,
			State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: now}}}}}}
	srv := optest.NewServer("asked", "asked")
	srv.UID = "8f2b9a1e-4c3d-4e5f-9a6b-7c8d9e0f1a2b"
	srv.Spec.RunStrategy = v1alpha1.RunOnDemand
	srv.Spec.SleepRequest = token
	srv.Status.Activity = &v1alpha1.ActivityStatus{RouteUID: "route-1", ChangeTime: now}
	srv.Status.Wake = &v1alpha1.WakeStatus{RouteUID: "route-1", ObservedRequests: 4}
	return sleepCase{
		srv: srv, route: route,
		obs: &observed{route: route, pod: pod, sts: &appsv1.StatefulSet{Annotations: map[string]string{}}},
		p: resolve.Result{Accepted: resolve.Accepted{RunStrategy: v1alpha1.RunOnDemand, IdleTimeout: metav1.Duration{Duration: time.Hour}},
			Hostnames: []string{"asked.play.example.com"}},
	}
}

func (c sleepCase) decide(capturing bool) runDecision {
	return (&Reconciler{}).decideRun(c.srv, c.obs, c.p, 2*time.Minute, capturing)
}

func drains(d runDecision) bool {
	return d.annotations[AnnotationDrainStarted] != "" && d.route.Drain && d.route.WakeOnJoin && d.route.State == RouteSleeping
}

// Even before a Pod exists the operator must persist the wake baseline
// before consuming the sleep token. The running case is in TestSleepRequestSleeps.
func TestSleepBeforePodCreation(t *testing.T) {
	c := newSleepCase("now-1")
	c.obs.pod = nil
	c.obs.sts.Annotations[annSleepRequest] = "before"
	c.srv.Status.Wake = nil
	d := c.decide(false)
	if !d.persistWakeFirst || d.wake == nil || d.wake.ObservedRequests != 4 || drains(d) || d.annotations[annSleepRequest] != "before" {
		t.Fatalf("the first pass must persist the baseline without consuming the token: %+v", d)
	}
	c.srv.Status.Wake = d.wake
	d = c.decide(false)
	if !drains(d) || d.replicas != 1 || d.annotations[annSleepRequest] != "now-1" || !d.sleepRequested {
		t.Errorf("the second pass must start the drain: %+v", d)
	}
}

// A request while the server's agent captures a backup waits: the token is
// not recorded, the server stays up and says why, and the drain starts once
// the capture is done.
func TestSleepRequestWaitsForTheAgentCapture(t *testing.T) {
	c := newSleepCase("now-1")
	d := c.decide(true)
	if d.replicas != 1 || drains(d) || d.persistWakeFirst || d.annotations[annSleepRequest] != "" || d.sleepRequested || d.sleepIgnored != "" {
		t.Fatalf("the request did not wait for the capture: %+v", d)
	}
	if goingToSleep(d) == "" {
		t.Error("the wait is not explained")
	}
	if d = c.decide(false); !drains(d) || d.annotations[annSleepRequest] != "now-1" {
		t.Errorf("the drain does not start after the capture: %+v", d)
	}
}

// An idle server does not sleep while its agent captures a backup, which
// would fail when the server stops: the drain neither starts nor, once the
// gateway applied it, finishes until the capture is done.
func TestIdleSleepWaitsForTheAgentCapture(t *testing.T) {
	c := newSleepCase("")
	idle := metav1.NewTime(time.Now().Add(-2 * time.Hour))
	c.srv.Status.Activity.ChangeTime = idle
	c.obs.pod.Status.Conditions[0].LastTransitionTime = idle
	// One reconciler: it remembers the gateway's last report.
	r := &Reconciler{}
	decide := func(capturing bool) runDecision { return r.decideRun(c.srv, c.obs, c.p, 2*time.Minute, capturing) }
	decide(false)
	c.route.Status.Activity = &gatewayv1alpha1.RouteActivity{ReportSequence: 1}
	if d := decide(true); d.replicas != 1 || drains(d) || d.persistWakeFirst {
		t.Fatalf("the drain started during the capture: %+v", d)
	}
	d := decide(false)
	if !drains(d) {
		t.Fatalf("an idle server without a backup must drain: %+v", d)
	}
	c.obs.sts.Annotations = d.annotations
	c.route.Spec.Drain = true
	c.route.Generation = 0 // as parentStatus reports it
	c.route.Status.Parents = []gatewayv1alpha1.RouteParentStatus{parentStatus("java", true)}
	if d := decide(true); d.replicas != 1 || d.sleeping {
		t.Errorf("the server stopped during the capture: %+v", d)
	}
	if d := decide(false); !d.sleeping {
		t.Errorf("the server does not stop after the capture: %+v", d)
	}
}

// Without its route the request waits for the pass that applies it.
func TestSleepRequestWaitsForTheRoute(t *testing.T) {
	c := newSleepCase("now-1")
	c.obs.route = nil
	d := c.decide(false)
	if drains(d) || d.annotations[annSleepRequest] != "" || d.sleepRequested || d.sleepIgnored != "" {
		t.Fatalf("the request did not wait for the route: %+v", d)
	}
	if d.requeue <= 0 || d.requeue > time.Second {
		t.Errorf("requeue after %s; want the request retried", d.requeue)
	}
	c.obs.route = c.route
	if d = c.decide(false); !drains(d) || d.annotations[annSleepRequest] != "now-1" {
		t.Errorf("the request does not act once the route exists: %+v", d)
	}
}

// In any other state a new token is recorded without effect, so it is never
// replayed later, and the run state stays as it was.
func TestSleepRequestIsRecordedWithoutEffect(t *testing.T) {
	tests := []struct {
		name     string
		mutate   func(*sleepCase)
		replicas int32
	}{
		{"runStrategy Always", func(c *sleepCase) { c.p.Accepted.RunStrategy = v1alpha1.RunAlways }, 1},
		{"runStrategy Stopped", func(c *sleepCase) { c.p.Accepted.RunStrategy = v1alpha1.RunStopped }, 0},
		{"asleep", func(c *sleepCase) {
			c.obs.sts.Annotations[AnnotationSleeping] = "true"
			c.obs.pod = nil
		}, 0},
		{"going to sleep", func(c *sleepCase) {
			c.obs.sts.Annotations[AnnotationDrainStarted] = time.Now().Format(time.RFC3339)
		}, 1},
		{"no hostnames", func(c *sleepCase) { c.p.Hostnames = nil }, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newSleepCase("now-1")
			c.obs.sts.Annotations[annSleepRequest] = "before"
			tt.mutate(&c)
			d := c.decide(false)
			if d.annotations[annSleepRequest] != "now-1" || d.sleepRequested || d.sleepIgnored == "" {
				t.Errorf("token %q, requested %v, ignored %q; want it recorded without effect", d.annotations[annSleepRequest], d.sleepRequested, d.sleepIgnored)
			}
			if d.replicas != tt.replicas || d.persistWakeFirst || tt.name != "going to sleep" && d.annotations[AnnotationDrainStarted] != "" {
				t.Errorf("replicas %d, drain %q, persistWakeFirst %v; the run state must not change", d.replicas,
					d.annotations[AnnotationDrainStarted], d.persistWakeFirst)
			}
		})
	}
}

// A token acted on or recorded before, and a cleared one, change nothing.
func TestSleepRequestActsOnce(t *testing.T) {
	for _, tt := range []struct{ name, spec, recorded string }{
		{"the same token", "now-1", "now-1"},
		{"a cleared token", "", "now-1"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := newSleepCase(tt.spec)
			c.obs.sts.Annotations[annSleepRequest] = tt.recorded
			d := c.decide(false)
			if drains(d) || d.persistWakeFirst || d.replicas != 1 || d.sleepRequested || d.sleepIgnored != "" || d.goingToSleep != "" {
				t.Errorf("an old token acted: %+v", d)
			}
			if d.annotations[annSleepRequest] != tt.spec {
				t.Errorf("recorded %q, want the spec's %q", d.annotations[annSleepRequest], tt.spec)
			}
		})
	}
}

// Progressing says that an awake server is going to sleep, whether it
// drains for a request or for idleness, or waits for a backup to do so.
func TestProgressingWhileGoingToSleep(t *testing.T) {
	ready := newSleepCase("").obs.pod
	crashing := ready.DeepCopy()
	crashing.Status.Conditions[0].Status = corev1.ConditionFalse
	crashing.Status.ContainerStatuses[0].RestartCount = 5
	crashing.Status.ContainerStatuses[0].State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}
	tests := []struct {
		name     string
		pod      *corev1.Pod
		replicas int32
		reason   string
	}{
		{"running", ready, 1, v1alpha1.ServerReasonGoingToSleep},
		{"failed", crashing, 1, v1alpha1.ServerReasonGoingToSleep},
		{"stopping", ready, 0, reasonStopping},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := optest.NewServer("asked", "asked")
			obs := &observed{pod: tt.pod, sts: &appsv1.StatefulSet{Spec: appsv1.StatefulSetSpec{Replicas: new(tt.replicas)}}}
			st := newStatusBuilder(srv, obs, time.Now())
			st.goingToSleep = "new joins are refused and the server is going to sleep"
			c := optest.Condition(&v1alpha1.MinecraftServer{Status: st.build()}, v1alpha1.ServerConditionProgressing)
			if c.Reason != tt.reason {
				t.Errorf("Progressing = %s %s: %s, want reason %s", c.Status, c.Reason, c.Message, tt.reason)
			}
			if tt.reason == v1alpha1.ServerReasonGoingToSleep && (c.Status != metav1.ConditionTrue || c.Message != st.goingToSleep) {
				t.Errorf("Progressing = %s: %s", c.Status, c.Message)
			}
		})
	}
}

// A restored idle timestamp says nothing about gateway liveness. An operator
// restart during an outage must not initiate a drain on stale observations.
func TestIdleSleepNeedsFreshGatewayReport(t *testing.T) {
	c := newSleepCase("")
	old := metav1.NewTime(time.Now().Add(-2 * time.Hour))
	c.srv.Status.Activity.ChangeTime = old
	c.obs.pod.Status.Conditions[0].LastTransitionTime = old
	c.route.Status.Activity = &gatewayv1alpha1.RouteActivity{ReportSequence: 42}
	r := &Reconciler{}
	decide := func() runDecision { return r.decideRun(c.srv, c.obs, c.p, 2*time.Minute, false) }
	if d := decide(); d.replicas != 1 || drains(d) || d.persistWakeFirst {
		t.Fatalf("stale report after restart drained server: %+v", d)
	}
	r.mem.with(c.srv.UID, func(m *serverMemory) {
		for key, h := range m.reports {
			h.changed = old.Time
			m.reports[key] = h
		}
	})
	if d := decide(); d.replicas != 1 || d.degraded != v1alpha1.ServerReasonGatewayNotReporting || drains(d) {
		t.Fatalf("gateway outage must keep the server up: %+v", d)
	}
	c.route.Status.Activity.ReportSequence++
	if d := decide(); !drains(d) || d.degraded != "" {
		t.Fatalf("fresh report must restore normal idle behavior: %+v", d)
	}
	c.route.Spec.ParentRefs[0].Name = "replacement"
	if d := decide(); drains(d) || d.persistWakeFirst {
		t.Fatal("reused heartbeat after parent change")
	}
	c.route.Status.Activity.ReportSequence++
	if !drains(decide()) {
		t.Fatal("new parent never confirmed idle")
	}
	c.route.UID = "route-2"
	c.srv.Status.Activity.RouteUID = "route-2"
	c.srv.Status.Wake.RouteUID = "route-2"
	c.route.Status.Activity.ReportSequence++
	if d := decide(); drains(d) || d.persistWakeFirst {
		t.Fatal("reused heartbeat after route replacement")
	}
}

// A direct connection can leave the gateway idle while the game is occupied.
func TestIdleSleepWithDirectPlayers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newSleepCase("")
		c.obs.pod.UID = "pod"
		old := metav1.NewTime(time.Now().Add(-2 * time.Hour))
		c.srv.Status.Activity.ChangeTime = old
		c.obs.pod.Status.Conditions[0].LastTransitionTime = old
		c.route.Status.Activity = &gatewayv1alpha1.RouteActivity{ReportSequence: 1}
		r := &Reconciler{}
		r.poller = newPoller(&countingAgents{calls: map[string]int{}}, r.tickUsage)
		decide := func() runDecision { return r.decideRun(c.srv, c.obs, c.p, 2*time.Minute, false) }
		decide()
		c.route.Status.Activity.ReportSequence++
		c.srv.Status.Players = &v1alpha1.PlayersStatus{Online: 2}
		if d := decide(); !drains(d) {
			t.Fatalf("stored count alone blocked idle sleep: %+v", d)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		target := pollTarget{
			server: client.ObjectKeyFromObject(c.srv), uid: c.srv.UID,
			session: workload.Session(c.obs.pod), endpoint: agent.Endpoint{Address: "game"},
		}
		r.poller.publish(ctx, target.server, 0, agentReading{session: target.session})
		if d := decide(); !drains(d) {
			t.Fatalf("zero players blocked idle sleep: %+v", d)
		}
		go r.poller.poll(ctx, target, 0)
		<-r.poller.changed
		time.Sleep(3 * playersPollPeriod)
		synctest.Wait()
		cancel()
		if d := decide(); d.replicas != 1 || drains(d) || d.persistWakeFirst {
			t.Fatalf("steady positive polls did not keep the game awake: %+v", d)
		}
		c.srv.Spec.SleepRequest = "now"
		if d := decide(); !drains(d) {
			t.Fatalf("players blocked explicit sleep: %+v", d)
		}
		c.srv.Spec.SleepRequest = ""
		cs := workload.ServerContainer(c.obs.pod)
		cs.LastTerminationState.Terminated = &corev1.ContainerStateTerminated{FinishedAt: metav1.Now()}
		if d := decide(); !drains(d) {
			t.Fatalf("players blocked clean exit: %+v", d)
		}
		cs.LastTerminationState.Terminated = nil
		cs.RestartCount++
		if d := decide(); !drains(d) {
			t.Fatalf("previous session blocked idle sleep: %+v", d)
		}
		cs.RestartCount--
		time.Sleep(2*playersPollPeriod + time.Second)
		c.route.Status.Activity.ReportSequence++
		if d := decide(); !drains(d) {
			t.Fatalf("stale reading blocked idle sleep: %+v", d)
		}
	})
}

// A join during a requested drain must still go through sleep, even if
// the Pod is ready and a backup delays scale-down.
func TestJoinCannotCancelRequestedDrain(t *testing.T) {
	c := newSleepCase("now-1")
	c.obs.sts.Spec.Replicas = new(int32(1))
	c.obs.sts.Annotations = c.decide(false).annotations
	c.route.Spec.Drain = true
	c.route.Status.WakeRequests++
	c.obs.sts.Annotations[AnnotationDrainStarted] = time.Now().Add(-time.Hour).Format(time.RFC3339)
	d := c.decide(true)
	if !drains(d) || d.replicas != 1 || d.wake != nil {
		t.Fatalf("expected the drain to wait for capture: %+v", d)
	}
	c.obs.sts.Annotations = d.annotations
	if d = c.decide(false); !d.sleeping || d.replicas != 0 || d.wake != nil {
		t.Fatalf("expected sleep before acknowledging the wake: %+v", d)
	}
}

// Under OnRequest neither a join while the server drains nor one counted
// before the policy reached the gateway wakes it, then or once joins may
// again. A start request still does.
func TestOnlyARequestWakes(t *testing.T) {
	c := newSleepCase("now-1")
	c.srv.Spec.WakePolicy = v1alpha1.WakeOnRequest
	d := c.decide(false)
	if d.annotations[AnnotationDrainStarted] == "" || d.route.State != RouteSleeping || !d.route.Drain || d.route.WakeOnJoin {
		t.Fatalf("the drain asks the gateway to wake on join: %+v", d)
	}
	c.obs.pod = nil
	c.obs.sts.Annotations = map[string]string{AnnotationSleeping: "true", annSleepRequest: "now-1"}
	c.route.Status.WakeRequests++
	if d = c.decide(false); !d.sleeping || d.replicas != 0 || d.route.WakeOnJoin || d.wake == nil || d.wake.ObservedRequests != 5 {
		t.Fatalf("a counted join must be acknowledged without a wake: %+v", d)
	}
	c.srv.Status.Wake = d.wake
	c.srv.Spec.WakePolicy = v1alpha1.WakeOnJoin
	if d = c.decide(false); !d.sleeping || !d.route.WakeOnJoin {
		t.Fatalf("allowing joins again must not wake the server: %+v", d)
	}
	c.srv.Spec.WakePolicy = v1alpha1.WakeOnRequest
	c.srv.Spec.StartRequest = "start-1"
	if d = c.decide(false); d.sleeping || d.replicas != 1 || d.route.State != RouteStarting || d.route.WakeOnJoin {
		t.Errorf("a start request does not wake the server: %+v", d)
	}
}

// An idle drain that a join would cancel goes on under OnRequest.
func TestJoinCannotCancelTheDrainUnderOnRequest(t *testing.T) {
	c := newSleepCase("")
	c.srv.Spec.WakePolicy = v1alpha1.WakeOnRequest
	c.obs.sts.Spec.Replicas = new(int32(1))
	c.obs.sts.Annotations = map[string]string{annIdleDrain: "true", AnnotationDrainStarted: time.Now().Add(-time.Hour).Format(time.RFC3339)}
	c.route.Spec.Drain = true
	c.route.Status.WakeRequests++
	if d := c.decide(false); !d.sleeping || d.replicas != 0 {
		t.Errorf("a join kept the server up: %+v", d)
	}
}

// A start request during a drain is not lost: it withdraws an idle drain,
// and one that goes on ends in a wake.
func TestStartRequestDuringDrain(t *testing.T) {
	for _, policy := range []v1alpha1.WakePolicy{v1alpha1.WakeOnJoin, v1alpha1.WakeOnRequest} {
		c := newSleepCase("now-1")
		c.srv.Spec.WakePolicy = policy
		c.srv.Spec.StartRequest = "start-1"
		c.obs.sts.Spec.Replicas = new(int32(1))
		c.obs.sts.Annotations = map[string]string{annIdleDrain: "true", annSleepRequest: "now-1",
			AnnotationDrainStarted: time.Now().Add(-time.Hour).Format(time.RFC3339)}
		c.route.Spec.Drain = true
		if d := c.decide(false); d.sleeping || d.replicas != 1 || d.route.Drain || d.startWaits || d.annotations[annStartRequest] != "start-1" {
			t.Errorf("%s: an idle drain goes on: %+v", policy, d)
		}
		delete(c.obs.sts.Annotations, annIdleDrain)
		d := c.decide(false)
		if !d.sleeping || !d.startWaits || d.annotations[annStartRequest] != "" {
			t.Fatalf("%s: a requested drain lost the start: %+v", policy, d)
		}
		c.obs.sts.Annotations = d.annotations
		if d = c.decide(false); d.sleeping || d.replicas != 1 || d.annotations[annStartRequest] != "start-1" {
			t.Errorf("%s: asleep, the start does not wake the server: %+v", policy, d)
		}
	}
}

// A start request while a requested sleep waits for a backup keeps the
// server up, during the backup and after it.
func TestStartRequestEndsAWaitingSleep(t *testing.T) {
	c := newSleepCase("now-1")
	if d := c.decide(true); d.goingToSleep == "" {
		t.Fatalf("the sleep does not wait: %+v", d)
	}
	c.srv.Spec.StartRequest = "start-1"
	d := c.decide(true)
	if d.replicas != 1 || drains(d) || d.goingToSleep != "" || d.annotations[annSleepRequest] != "now-1" || d.annotations[annStartRequest] != "start-1" {
		t.Fatalf("the sleep still waits: %+v", d)
	}
	c.obs.sts.Annotations = d.annotations
	if d = c.decide(false); d.replicas != 1 || drains(d) || d.sleeping {
		t.Errorf("the server sleeps after the backup: %+v", d)
	}
}
