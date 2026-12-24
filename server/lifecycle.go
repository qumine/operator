package server

import (
	"reflect"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	gatewayv1alpha1 "github.com/qumine/operator/api/gateway/v1alpha1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/resolve"
	"github.com/qumine/operator/workload"
)

// Operator-owned StatefulSet annotations for the run state. They live on an
// object the operator owns, so they survive a status loss.
const (
	AnnotationSleeping     = "qumine.io/sleeping"
	AnnotationDrainStarted = "qumine.io/drain-started"
	annIdleDrain           = "qumine.io/idle-drain"
	annIdleWake            = "qumine.io/idle-wake"
	annStartRequest        = "qumine.io/start-request"
	annSleepRequest        = "qumine.io/sleep-request"
	annLastSession         = "qumine.io/last-session"
	annLastScheduled       = "qumine.io/last-scheduled-backup"

	persistInterval    = 15 * time.Minute
	playersPollPeriod  = time.Minute
	usedBytesPollEvery = 5 * time.Minute
	minActivityPeriod  = 30 * time.Second
	maxActivityPeriod  = time.Hour
)

type runDecision struct {
	replicas int32
	route    RouteOptions
	// annotations are the run-state annotations to keep on the StatefulSet
	// (an empty value removes one).
	annotations map[string]string
	sleeping    bool
	// wake is the wake baseline to persist; persistWakeFirst means it must
	// be written before anything else happens.
	wake             *v1alpha1.WakeStatus
	persistWakeFirst bool
	activity         *v1alpha1.ActivityStatus
	degraded         string
	degradedMsg      string
	requeue          time.Duration
	// sleepOutcome is what a new spec.sleepRequest led to in this pass, ""
	// when there is none or it waits; sleepIgnored says why it was recorded
	// without effect.
	sleepOutcome string
	sleepIgnored string
	// goingToSleep says why a requested sleep waits.
	goingToSleep string
	// startWaits is whether a new spec.startRequest waits for a drain to
	// end in sleep, which it then ends.
	startWaits bool
}

// Outcomes of a new spec.sleepRequest.
const (
	sleepRequested     = "Requested"
	sleepNoHostnames   = "NoHostnames"
	sleepNotApplicable = "NotApplicable"
)

func (d *runDecision) after(t time.Duration) {
	if t > 0 && (d.requeue == 0 || t < d.requeue) {
		d.requeue = t
	}
}

// decideRun applies the run strategy; sleep and wake of OnDemand servers
// follow MinecraftServerStatus in the API. An OnDemand server whose agent
// captures a backup stays up until it is done.
func (r *Reconciler) decideRun(srv *v1alpha1.MinecraftServer, obs *observed, p resolve.Result, stopGrace time.Duration,
	capturing bool) runDecision {
	s := newRunDecider(srv, obs, p, capturing, time.Now())
	switch {
	case p.Accepted.RunStrategy == v1alpha1.RunStopped:
		s.route = RouteOptions{State: RouteStopped, Drain: true}
		s.ignoreSleep(sleepNotApplicable, "the server is stopped")
	case p.Accepted.RunStrategy == v1alpha1.RunAlways:
		s.replicas = 1
		s.route = RouteOptions{State: RouteStarting}
		s.ignoreSleep(sleepNotApplicable, "runStrategy is Always")
	case s.recorded[AnnotationSleeping] == "true":
		s.asleep()
	case s.recorded[AnnotationDrainStarted] != "":
		s.draining(stopGrace)
	default:
		r.awake(s)
	}
	return s.runDecision
}

// runDecider holds what the sleep and wake of a server are decided from, and
// the decision so far.
type runDecider struct {
	runDecision

	srv       *v1alpha1.MinecraftServer
	obs       *observed
	hostnames []string
	// capturing means the server's agent captures a backup.
	capturing bool
	now       time.Time
	// recorded are the run-state annotations the StatefulSet has now.
	recorded map[string]string
	// sleepNew and startNew mean spec.sleepRequest and spec.startRequest are
	// not recorded yet.
	sleepNew, startNew bool

	idleTimeout time.Duration
	// interval is how often the gateway reports activity.
	interval time.Duration

	// seen is the UID and wake counter of the server's route.
	seen v1alpha1.WakeStatus
	// uncounted means the route counted joins since the wake baseline, joined
	// that they wake the server, which they may only while onJoin is set.
	uncounted, joined, onJoin bool
	// exited means the server stopped by itself (an in-game /stop).
	exited bool
}

func newRunDecider(srv *v1alpha1.MinecraftServer, obs *observed, p resolve.Result, capturing bool, now time.Time) *runDecider {
	s := &runDecider{
		srv: srv, obs: obs, hostnames: p.Hostnames, capturing: capturing, now: now,
		idleTimeout: p.Accepted.IdleTimeout.Duration,
		interval:    min(max(p.Accepted.IdleTimeout.Duration/3, minActivityPeriod), maxActivityPeriod),
		// Under OnRequest the gateway neither counts joins nor holds them. A
		// count from before the policy changed must not wake the server either.
		onJoin: srv.Spec.WakePolicy != v1alpha1.WakeOnRequest,
		// An in-game /stop restarts the container, so its Pod is not ready when
		// the exit shows.
		// Some distributions exit zero on invalid configuration. Until a
		// replacement accepts players, this is a startup failure, not /stop.
		exited: srv.Status.Upgrade == nil && len(p.Hostnames) > 0 && cleanExit(srv, obs.pod),
	}
	if obs.sts != nil {
		s.recorded = obs.sts.Annotations
	}
	s.sleepNew = srv.Spec.SleepRequest != "" && srv.Spec.SleepRequest != s.recorded[annSleepRequest]
	s.startNew = srv.Spec.StartRequest != "" && srv.Spec.StartRequest != s.recorded[annStartRequest]
	// A sleep request that does not act is recorded, so it is never
	// replayed later.
	s.annotations = map[string]string{
		AnnotationSleeping: "", AnnotationDrainStarted: "", annStartRequest: srv.Spec.StartRequest, annSleepRequest: srv.Spec.SleepRequest,
	}
	if s.obs.route != nil {
		s.seen = v1alpha1.WakeStatus{RouteUID: v1alpha1.UID(s.obs.route.UID), ObservedRequests: s.obs.route.Status.WakeRequests}
	}
	baseline := s.seen.ObservedRequests // without a persisted baseline, lost status never wakes a server
	if w := srv.Status.Wake; w != nil {
		baseline = 0 // a recreated route counts from zero
		if w.RouteUID == s.seen.RouteUID {
			baseline = w.ObservedRequests
		}
	}
	s.uncounted = s.seen.ObservedRequests > baseline
	s.joined = s.onJoin && s.uncounted
	return s
}

// ignoreSleep says why a new sleep request is recorded without effect.
func (s *runDecider) ignoreSleep(outcome, why string) {
	if s.sleepNew {
		s.sleepOutcome, s.sleepIgnored = outcome, why
	}
}

// moveBaseline acknowledges the wakes the route counted so far.
func (s *runDecider) moveBaseline() { s.wake = new(s.seen) }

func (s *runDecider) awakeRoute() RouteOptions {
	return RouteOptions{State: RouteStarting, ActivityInterval: &metav1.Duration{Duration: s.interval}}
}

func (s *runDecider) sleepingRoute() RouteOptions {
	return RouteOptions{State: RouteSleeping, Drain: true, WakeOnJoin: s.onJoin}
}

// asleep wakes a sleeping server for a join or a start request.
func (s *runDecider) asleep() {
	if s.obs.route != nil && s.joined || s.startNew {
		// Wake: scale up now, move the baseline in the status written
		// afterwards, so a crash in between cannot lose the wake.
		s.replicas = 1
		s.route = s.awakeRoute()
		s.route.WakeOnJoin = s.onJoin
		if s.obs.route != nil {
			s.moveBaseline()
		}
		s.ignoreSleep(sleepNotApplicable, "the server is waking up")
		return
	}
	s.sleeping = true
	s.annotations[AnnotationSleeping] = "true"
	s.annotations[annStartRequest] = s.recorded[annStartRequest]
	s.route = s.sleepingRoute()
	s.ignoreSleep(sleepNotApplicable, "the server is already asleep")
	// Joins that came too late to count are acknowledged, so that they
	// don't wake the server once joins may again.
	if s.obs.route != nil && (s.srv.Status.Wake == nil || !s.onJoin && s.uncounted) {
		s.moveBaseline()
	}
}

// draining stops a server once its route is drained, or withdraws the drain.
func (s *runDecider) draining(stopGrace time.Duration) {
	raw := s.recorded[AnnotationDrainStarted]
	// Only an automatic drain can be withdrawn. Older, unmarked drains
	// may be explicit sleeps. A new sleep request or /stop wins too.
	idle := s.recorded[annIdleDrain] == "true" && !s.sleepNew && !s.exited
	if idle && s.canWithdrawDrain() {
		s.replicas = 1
		s.route = s.awakeRoute()
		s.moveBaseline()
		// Restart the idle timeout durably, even if the gateway has
		// not advanced activeSequence yet.
		s.annotations[annIdleWake] = s.now.UTC().Format(time.RFC3339Nano)
		s.after(s.interval)
		return
	}

	started, _ := time.Parse(time.RFC3339, raw)
	// The timeout runs only while the route asks for the drain, so a
	// route write that failed never ends in a stop past joining players.
	published := s.obs.route == nil || s.obs.route.Spec.Drain
	if !s.capturing && (programmed(s.obs.route) || published && !s.now.Before(started.Add(stopGrace))) {
		s.sleeping = true
		s.annotations[AnnotationSleeping] = "true"
	} else {
		s.replicas = 1
		s.annotations[AnnotationDrainStarted] = raw
		if idle {
			s.annotations[annIdleDrain] = "true"
		}
		// The end of a capture reconciles the server.
		if !s.capturing {
			s.after(time.Second)
		}
	}
	s.route = s.sleepingRoute()
	if s.startNew {
		// As a join's, this wake must not get lost in the drain.
		s.startWaits = true
		s.annotations[annStartRequest] = s.recorded[annStartRequest]
		if s.sleeping {
			s.after(time.Second)
		}
	}
	s.ignoreSleep(sleepNotApplicable, "the server is already going to sleep")
}

// canWithdrawDrain reports a join or start request that still finds the
// server up and accepting players.
func (s *runDecider) canWithdrawDrain() bool {
	return s.obs.route != nil && len(s.hostnames) > 0 && (s.joined || s.startNew) &&
		s.obs.sts.DeletionTimestamp == nil && ptr.Deref(s.obs.sts.Spec.Replicas, 0) == 1 &&
		workload.Ready(s.obs.pod) && workload.Started(s.obs.pod)
}

// awake sends a running server to sleep on request, after /stop, or once it
// was idle for long enough.
func (r *Reconciler) awake(s *runDecider) {
	s.replicas = 1
	s.route = s.awakeRoute()
	s.annotations[annIdleWake] = s.recorded[annIdleWake]
	if s.sleepNew && s.sleepOnRequest() {
		return
	}
	if s.obs.route == nil || !s.exited && !workload.Ready(s.obs.pod) {
		return
	}
	idleSince, fresh, reporting := r.observeActivity(s)
	if !reporting {
		s.degraded, s.degradedMsg = v1alpha1.ServerReasonGatewayNotReporting,
			"the gateway stopped reporting activity, so the server is kept running"
	}
	if wake, err := time.Parse(time.RFC3339Nano, s.recorded[annIdleWake]); err == nil && wake.After(idleSince) {
		idleSince = wake
	}
	if c := workload.PodCondition(s.obs.pod, corev1.PodReady); c != nil && c.LastTransitionTime.After(idleSince) {
		idleSince = c.LastTransitionTime.Time
	}
	idle := fresh && len(s.hostnames) > 0 && !s.now.Before(idleSince.Add(s.idleTimeout))
	sleep := s.exited || idle && !r.playersOnline(s.srv, s.obs.pod, s.now)
	if !sleep || s.capturing {
		s.after(s.interval)
		s.after(idleSince.Add(s.idleTimeout).Sub(s.now) + time.Second)
		return
	}
	if !s.exited {
		s.annotations[annIdleDrain] = "true"
	}
	s.drain()
}

// sleepOnRequest acts on a new sleep request, and reports whether that
// decides the pass. A requested sleep needs no idleness or gateway reports,
// and puts a starting or failed server to sleep too. Until it acts, the
// request stays unrecorded.
func (s *runDecider) sleepOnRequest() bool {
	switch {
	case len(s.hostnames) == 0:
		s.ignoreSleep(sleepNoHostnames, "the server has no hostnames, so a join could not wake it")
	case s.obs.route == nil:
		// The route is applied in this pass.
		s.annotations[annSleepRequest] = s.recorded[annSleepRequest]
		s.after(time.Second)
	case s.capturing && s.startNew:
		s.ignoreSleep(sleepNotApplicable, "a start request keeps the server up")
	case s.capturing:
		// The backup's end reconciles the server.
		s.annotations[annSleepRequest] = s.recorded[annSleepRequest]
		s.goingToSleep = "the server goes to sleep once the running backup is done"
	default:
		s.drain()
		if s.persistWakeFirst {
			s.annotations[annSleepRequest] = s.recorded[annSleepRequest]
		} else {
			s.sleepOutcome = sleepRequested
		}
		return true
	}
	return false
}

// drain starts a sleep: the baseline is persisted first, then the route
// drains.
func (s *runDecider) drain() {
	if w := s.srv.Status.Wake; w == nil || *w != s.seen {
		s.moveBaseline()
		s.persistWakeFirst = true
		return
	}
	s.annotations[AnnotationDrainStarted] = s.now.UTC().Format(time.RFC3339)
	s.route = s.sleepingRoute()
	s.after(time.Second)
}

// observeActivity times the changes of the route's activity counter with
// the operator's own clock, and persists them at most every persistInterval.
// It returns when the last change was seen, and observeReports' reading.
func (r *Reconciler) observeActivity(s *runDecider) (changed time.Time, fresh, reporting bool) {
	act, uid := ptr.Deref(s.obs.route.Status.Activity, gatewayv1alpha1.RouteActivity{}), s.obs.route.UID
	cur := s.srv.Status.Activity
	known := cur != nil && types.UID(cur.RouteUID) == uid
	r.mem.with(s.srv.UID, func(m *serverMemory) {
		if m.routeUID != uid {
			m.routeUID, m.activeSeq, m.activeChange = uid, act.ActiveSequence, s.now
			if known && cur.ActiveSequence == act.ActiveSequence {
				m.activeChange = cur.ChangeTime.Time
			}
			m.reports = nil
		}
		if act.ActiveSequence != m.activeSeq {
			m.activeSeq, m.activeChange = act.ActiveSequence, s.now
		}
		changed = m.activeChange
		fresh, reporting = m.observeReports(s.obs.route, act, s.now, s.interval)
		if (!known || cur.ActiveSequence != m.activeSeq) && (cur == nil || s.now.Sub(m.activityPersisted) >= persistInterval) {
			s.activity = &v1alpha1.ActivityStatus{RouteUID: v1alpha1.UID(uid), ActiveSequence: m.activeSeq,
				ChangeTime: metav1.NewTime(m.activeChange.UTC().Truncate(time.Second))}
			m.activityPersisted = s.now
		}
	})
	return changed, fresh, reporting
}

type gatewayHeartbeat struct {
	sequence          int64
	changed           time.Time
	present, advanced bool
}

// observeReports returns whether every Gateway has advanced recently and
// whether all are still within the reporting grace period. A snapshot on
// startup or after a parent change can predate the current attachment.
func (m *serverMemory) observeReports(route *gatewayv1alpha1.MinecraftRoute, act gatewayv1alpha1.RouteActivity, now time.Time, interval time.Duration) (fresh, reporting bool) {
	if m.reports == nil || !reflect.DeepEqual(m.parents, route.Spec.ParentRefs) {
		m.parents = route.Spec.DeepCopy().ParentRefs
		m.reports = make(map[types.NamespacedName]gatewayHeartbeat)
		for i := range m.parents {
			ref := &m.parents[i]
			key := types.NamespacedName{Namespace: route.Namespace, Name: string(ref.Name)}
			if ref.Namespace != nil {
				key.Namespace = string(*ref.Namespace)
			}
			m.reports[key] = gatewayHeartbeat{changed: now}
		}
	}
	fresh, reporting = len(m.reports) > 0, true
	for key, h := range m.reports {
		seq, present := act.ReportSequence, true
		if len(m.reports) > 1 {
			present = false
			for _, report := range act.GatewayReports {
				if report.Namespace == key.Namespace && report.Name == key.Name {
					seq, present = report.ReportSequence, true
					break
				}
			}
		}
		if !present {
			h.present, h.advanced = false, false
		} else if !h.present || seq != h.sequence {
			h.advanced = h.present && seq > h.sequence
			h.sequence, h.present, h.changed = seq, true, now
		}
		m.reports[key] = h
		reporting = reporting && now.Sub(h.changed) <= 2*interval
		fresh = fresh && h.advanced && reporting
	}
	return fresh, reporting
}

// A recent agent reading can veto idle sleep for direct connections. Only
// Gateway reports establish idleness. Stored status can outlive the process.
func (r *Reconciler) playersOnline(srv *v1alpha1.MinecraftServer, pod *corev1.Pod, now time.Time) bool {
	if r.poller == nil {
		return false
	}
	a, ok := r.poller.reading(types.NamespacedName{Namespace: srv.Namespace, Name: srv.Name})
	return ok && a.current(pod, now) && a.players.Online > 0
}

// goingToSleep is why the server that d leaves awake is going to sleep, ""
// when it is not.
func goingToSleep(d runDecision) string {
	switch {
	case d.goingToSleep != "":
		return d.goingToSleep
	case d.annotations[AnnotationDrainStarted] != "":
		return "new joins are refused and the server is going to sleep"
	}
	return ""
}

// programmed reports whether every parent applied the route's current
// (drained) generation. Programmed False counts too: a parent that does not
// serve the route (its listener cannot bind, say) forwards nothing.
func programmed(route *gatewayv1alpha1.MinecraftRoute) bool {
	if route == nil || !route.Spec.Drain || len(route.Spec.ParentRefs) == 0 {
		return false
	}
	for _, ref := range route.Spec.ParentRefs {
		acknowledged := false
		for _, p := range route.Status.Parents {
			if string(p.ControllerName) != gatewayv1alpha1.ControllerName || !matchesListener(p.ParentRef, ref) {
				continue
			}
			c := meta.FindStatusCondition(p.Conditions, gatewayv1alpha1.RouteConditionProgrammed)
			if c == nil || (c.Status != metav1.ConditionTrue && c.Status != metav1.ConditionFalse) || c.ObservedGeneration != route.Generation {
				return false
			}
			acknowledged = true
		}
		if !acknowledged {
			return false
		}
	}
	return true
}

// cleanExit reports a new exit with code 0 (an in-game /stop).
func cleanExit(srv *v1alpha1.MinecraftServer, pod *corev1.Pod) bool {
	t := lastTermination(pod)
	if t == nil || t.ExitCode == nil || *t.ExitCode != 0 || t.FinishedAt == nil {
		return false
	}
	prev := srv.Status.LastTermination
	return prev == nil || prev.FinishedAt == nil || t.FinishedAt.After(prev.FinishedAt.Time)
}
