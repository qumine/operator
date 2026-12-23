package server

import (
	"crypto/sha256"
	"reflect"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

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

// serverMemory is per-server state the operator keeps between passes. It is
// a cache: everything that matters for decisions is persisted at most
// persistInterval later, and losing it only delays a sleep or repeats an
// apply.
type serverMemory struct {
	routeUID          types.UID
	activeSeq         int64
	activeChange      time.Time
	parents           []gwapiv1.ParentReference
	reports           map[types.NamespacedName]gatewayHeartbeat
	activityPersisted time.Time

	session        string
	tick           time.Time
	runningSeconds int64
	starts         int64
	usageLoaded    bool
	usagePersisted time.Time

	access    accessRevision
	selection configSelection
	policies  policyRevision

	// applied is the operator's last apply of each of the server's objects.
	applied map[string]appliedObject
}

// appliedObject is the digest of what an apply sent and the resourceVersion
// the API server answered it with.
type appliedObject struct {
	digest          [sha256.Size]byte
	resourceVersion string
	// Only routes have frequent status writes by another controller.
	route   *routeRevision
	render  *renderStamp
	stopped *stoppedTemplate
}

// Remember only version identifiers, never the player lists.
type accessRevision struct {
	uid              types.UID
	resourceVersion  string
	serverGeneration int64
	stamp            int64
}

// Only the last verified ConfigMap can supply a reusable world stamp.
// The short template hash alone does not identify a ConfigMap revision.
type configRevision struct {
	uid             types.UID
	resourceVersion string
}

type configSelection struct {
	revision configRevision
	stamp    string
}

type routeRevision struct {
	uid        types.UID
	generation int64
}

type memory struct {
	mu sync.Mutex
	m  map[types.UID]*serverMemory
}

func (m *memory) with(uid types.UID, f func(*serverMemory)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.m == nil {
		m.m = map[types.UID]*serverMemory{}
	}
	s, ok := m.m[uid]
	if !ok {
		s = &serverMemory{}
		m.m[uid] = s
	}
	f(s)
}

func (m *memory) forget(uid types.UID) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.m, uid)
}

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
	now := time.Now()
	ann := map[string]string{}
	if obs.sts != nil {
		ann = obs.sts.Annotations
	}
	// A sleep request that does not act is recorded, so it is never
	// replayed later.
	d := runDecision{annotations: map[string]string{
		AnnotationSleeping: "", AnnotationDrainStarted: "", annStartRequest: srv.Spec.StartRequest, annSleepRequest: srv.Spec.SleepRequest,
	}}
	sleepNew := srv.Spec.SleepRequest != "" && srv.Spec.SleepRequest != ann[annSleepRequest]
	ignore := func(outcome, why string) {
		if sleepNew {
			d.sleepOutcome, d.sleepIgnored = outcome, why
		}
	}
	route := obs.route
	var routeUID types.UID
	var wakeRequests int64
	if route != nil {
		routeUID, wakeRequests = route.UID, route.Status.WakeRequests
	}

	switch p.Accepted.RunStrategy {
	case v1alpha1.RunStopped:
		d.replicas = 0
		d.route = RouteOptions{State: RouteStopped, Drain: true}
		ignore(sleepNotApplicable, "the server is stopped")
		return d
	case v1alpha1.RunAlways:
		d.replicas = 1
		d.route = RouteOptions{State: RouteStarting}
		ignore(sleepNotApplicable, "runStrategy is Always")
		return d
	}

	interval := p.Accepted.IdleTimeout.Duration / 3
	interval = min(max(interval, minActivityPeriod), maxActivityPeriod)
	baseline := wakeRequests // without a persisted baseline, lost status never wakes a server
	if w := srv.Status.Wake; w != nil {
		baseline = 0 // a recreated route counts from zero
		if types.UID(w.RouteUID) == routeUID {
			baseline = w.ObservedRequests
		}
	}
	// Under OnRequest the gateway neither counts joins nor holds them. A
	// count from before the policy changed must not wake the server either.
	onJoin := srv.Spec.WakePolicy != v1alpha1.WakeOnRequest
	joined := onJoin && wakeRequests > baseline
	sleepingRoute := RouteOptions{State: RouteSleeping, Drain: true, WakeOnJoin: onJoin}

	startNew := srv.Spec.StartRequest != "" && srv.Spec.StartRequest != ann[annStartRequest]
	if ann[AnnotationSleeping] == "true" {
		if route != nil && joined || startNew {
			// Wake: scale up now, move the baseline in the status written
			// afterwards, so a crash in between cannot lose the wake.
			d.replicas = 1
			d.route = RouteOptions{State: RouteStarting, WakeOnJoin: onJoin, ActivityInterval: &metav1.Duration{Duration: interval}}
			if route != nil {
				d.wake = &v1alpha1.WakeStatus{RouteUID: v1alpha1.UID(routeUID), ObservedRequests: wakeRequests}
			}
			ignore(sleepNotApplicable, "the server is waking up")
			return d
		}
		d.replicas = 0
		d.sleeping = true
		d.annotations[AnnotationSleeping] = "true"
		d.annotations[annStartRequest] = ann[annStartRequest]
		d.route = sleepingRoute
		ignore(sleepNotApplicable, "the server is already asleep")
		// Joins that came too late to count are acknowledged, so that they
		// don't wake the server once joins may again.
		if route != nil && (srv.Status.Wake == nil || !onJoin && wakeRequests > baseline) {
			d.wake = &v1alpha1.WakeStatus{RouteUID: v1alpha1.UID(routeUID), ObservedRequests: wakeRequests}
		}
		return d
	}

	// An in-game /stop restarts the container, so its Pod is not ready when
	// the exit shows.
	// Some distributions exit zero on invalid configuration. Until a
	// replacement accepts players, this is a startup failure, not /stop.
	exited := srv.Status.Upgrade == nil && len(p.Hostnames) > 0 && cleanExit(srv, obs.pod)

	awakeRoute := RouteOptions{State: RouteStarting, ActivityInterval: &metav1.Duration{Duration: interval}}
	if raw := ann[AnnotationDrainStarted]; raw != "" {
		// Only an automatic drain can be withdrawn. Older, unmarked drains
		// may be explicit sleeps. A new sleep request or /stop wins too.
		idle := ann[annIdleDrain] == "true" && !sleepNew && !exited
		if idle && route != nil && len(p.Hostnames) > 0 && (joined || startNew) &&
			obs.sts.DeletionTimestamp == nil && obs.sts.Spec.Replicas != nil && *obs.sts.Spec.Replicas == 1 &&
			workload.Ready(obs.pod) && workload.Started(obs.pod) {
			d.replicas = 1
			d.route = awakeRoute
			d.wake = &v1alpha1.WakeStatus{RouteUID: v1alpha1.UID(routeUID), ObservedRequests: wakeRequests}
			// Restart the idle timeout durably, even if the gateway has
			// not advanced activeSequence yet.
			d.annotations[annIdleWake] = now.UTC().Format(time.RFC3339Nano)
			d.after(interval)
			return d
		}

		started, _ := time.Parse(time.RFC3339, raw)
		// The timeout runs only while the route asks for the drain, so a
		// route write that failed never ends in a stop past joining players.
		published := route == nil || route.Spec.Drain
		switch {
		case capturing:
			// The backup's end reconciles the server.
			d.replicas = 1
			d.annotations[AnnotationDrainStarted] = raw
		case programmed(route) || (published && !now.Before(started.Add(stopGrace))):
			d.replicas = 0
			d.sleeping = true
			d.annotations[AnnotationSleeping] = "true"
		default:
			d.replicas = 1
			d.annotations[AnnotationDrainStarted] = raw
			d.after(time.Second)
		}
		if idle && !d.sleeping {
			d.annotations[annIdleDrain] = "true"
		}
		d.route = sleepingRoute
		if startNew {
			// As a join's, this wake must not get lost in the drain.
			d.startWaits = true
			d.annotations[annStartRequest] = ann[annStartRequest]
			if d.sleeping {
				d.after(time.Second)
			}
		}
		ignore(sleepNotApplicable, "the server is already going to sleep")
		return d
	}

	// Sleep: persist the baseline first, then drain.
	drain := func() runDecision {
		w := srv.Status.Wake
		if w == nil || types.UID(w.RouteUID) != routeUID || w.ObservedRequests != wakeRequests {
			d.wake = &v1alpha1.WakeStatus{RouteUID: v1alpha1.UID(routeUID), ObservedRequests: wakeRequests}
			d.persistWakeFirst = true
			return d
		}
		d.annotations[AnnotationDrainStarted] = now.UTC().Format(time.RFC3339)
		d.route = sleepingRoute
		d.after(time.Second)
		return d
	}

	d.replicas = 1
	d.route = awakeRoute
	d.annotations[annIdleWake] = ann[annIdleWake]
	// A requested sleep needs no idleness or gateway reports, and puts a
	// starting or failed server to sleep too. Until it acts, the request
	// stays unrecorded.
	if sleepNew {
		switch {
		case len(p.Hostnames) == 0:
			ignore(sleepNoHostnames, "the server has no hostnames, so a join could not wake it")
		case route == nil:
			// The route is applied in this pass.
			d.annotations[annSleepRequest] = ann[annSleepRequest]
			d.after(time.Second)
		case capturing && startNew:
			ignore(sleepNotApplicable, "a start request keeps the server up")
		case capturing:
			// The backup's end reconciles the server.
			d.annotations[annSleepRequest] = ann[annSleepRequest]
			d.goingToSleep = "the server goes to sleep once the running backup is done"
		default:
			if d = drain(); d.persistWakeFirst {
				d.annotations[annSleepRequest] = ann[annSleepRequest]
			} else {
				d.sleepOutcome = sleepRequested
			}
			return d
		}
	}
	if route == nil || !exited && !workload.Ready(obs.pod) {
		return d
	}
	var act gatewayv1alpha1.RouteActivity
	if route.Status.Activity != nil {
		act = *route.Status.Activity
	}
	var activeChange time.Time
	var fresh, reporting bool
	r.mem.with(srv.UID, func(m *serverMemory) {
		if m.routeUID != routeUID {
			m.routeUID, m.activeSeq, m.activeChange = routeUID, act.ActiveSequence, now
			if a := srv.Status.Activity; a != nil && types.UID(a.RouteUID) == routeUID && a.ActiveSequence == act.ActiveSequence {
				m.activeChange = a.ChangeTime.Time
			}
			m.reports = nil
		}
		if act.ActiveSequence != m.activeSeq {
			m.activeSeq, m.activeChange = act.ActiveSequence, now
		}
		activeChange = m.activeChange
		fresh, reporting = m.observeReports(route, act, now, interval)
		cur := srv.Status.Activity
		changed := cur == nil || types.UID(cur.RouteUID) != routeUID || cur.ActiveSequence != m.activeSeq
		if changed && (cur == nil || now.Sub(m.activityPersisted) >= persistInterval) {
			d.activity = &v1alpha1.ActivityStatus{RouteUID: v1alpha1.UID(routeUID), ActiveSequence: m.activeSeq,
				ChangeTime: metav1.NewTime(m.activeChange.UTC().Truncate(time.Second))}
			m.activityPersisted = now
		}
	})

	if !reporting {
		d.degraded, d.degradedMsg = v1alpha1.ServerReasonGatewayNotReporting,
			"the gateway stopped reporting activity, so the server is kept running"
	}
	idleSince := activeChange
	if wake, err := time.Parse(time.RFC3339Nano, ann[annIdleWake]); err == nil && wake.After(idleSince) {
		idleSince = wake
	}
	if c := workload.PodCondition(obs.pod, corev1.PodReady); c != nil && c.LastTransitionTime.After(idleSince) {
		idleSince = c.LastTransitionTime.Time
	}
	idleFor := p.Accepted.IdleTimeout.Duration
	idle := fresh && len(p.Hostnames) > 0 && !now.Before(idleSince.Add(idleFor))
	sleep := exited || idle && !r.playersOnline(srv, obs.pod, now)
	if !sleep || capturing {
		d.after(interval)
		d.after(idleSince.Add(idleFor).Sub(now) + time.Second)
		return d
	}
	if !exited {
		d.annotations[annIdleDrain] = "true"
	}
	return drain()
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

// tickUsage counts the running time of uid's session up to now, as a pass
// does, while it is the open one, so a stop loses at most the time since the
// last tick. A pass that ticked past now meanwhile wins: time never runs back.
func (r *Reconciler) tickUsage(uid types.UID, session string) {
	now := time.Now()
	r.mem.mu.Lock()
	defer r.mem.mu.Unlock()
	if m := r.mem.m[uid]; m != nil && session != "" && m.session == session && !m.tick.IsZero() && now.After(m.tick) {
		m.count(now)
	}
}

// count adds the whole seconds from the last tick to now, and keeps the
// fraction left over for the next.
func (m *serverMemory) count(now time.Time) {
	d := now.Sub(m.tick).Truncate(time.Second)
	m.runningSeconds += int64(d / time.Second)
	m.tick = m.tick.Add(d)
}

// accountUsage records starts on the StatefulSet per container session;
// running time is ticked in memory and persisted at most every
// persistInterval, which persistAfter says when it is next due.
func (r *Reconciler) accountUsage(srv *v1alpha1.MinecraftServer, pod *corev1.Pod, lastSession string) (
	usage *v1alpha1.UsageStatus, session string, persistAfter time.Duration) {
	now := time.Now()
	session = lastSession
	running := workload.Started(pod)
	var key string
	if running {
		key = workload.Session(pod)
	}
	persist := false
	r.mem.with(srv.UID, func(m *serverMemory) {
		if !m.usageLoaded {
			if u := srv.Status.Usage; u != nil {
				m.starts, m.runningSeconds = u.Starts, u.RunningSeconds
			}
			m.usageLoaded, m.usagePersisted = true, now
		}
		if running {
			// The session marker on the StatefulSet may lag a failed write;
			// memory knows the session was already counted.
			if key != lastSession {
				if key != m.session {
					m.starts++
				}
				session, persist = key, true
			}
			// A tick that read a later clock meanwhile wins: time never
			// runs back.
			switch {
			case m.session != key || m.tick.IsZero():
				m.session, m.tick = key, now
			case now.After(m.tick):
				m.count(now)
			}
		} else if m.session != "" {
			m.session, m.tick = "", time.Time{}
			persist = true
		}
		// A start is persisted at once, also when the status write that
		// should have carried it failed after the session marker was written.
		cur := srv.Status.Usage
		changed := cur == nil || cur.Starts != m.starts || cur.RunningSeconds != m.runningSeconds
		if changed && (persist || cur == nil || cur.Starts != m.starts || now.Sub(m.usagePersisted) >= persistInterval) {
			m.usagePersisted = now
			usage = &v1alpha1.UsageStatus{Starts: m.starts, RunningSeconds: m.runningSeconds}
		}
		if running {
			persistAfter = max(persistInterval-now.Sub(m.usagePersisted), time.Second)
		}
	})
	return usage, session, persistAfter
}
