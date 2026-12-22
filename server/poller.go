package server

import (
	"context"
	"regexp"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/event"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	agentv1 "github.com/qumine/operator/api/agent/v1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/agent"
	"github.com/qumine/operator/workload"
)

// poller reads the agent of each server whose Pod is ready, in a goroutine
// of its own, enqueues the server when the reading changed or the read
// failed, and ticks its running time each time the agent answered. Start
// owns those goroutines: a server's stops when a pass finds its Pod not
// ready or the server gone, and all of them stop before Start returns.
type poller struct {
	agents agentClient
	// translator and webMap check Geyser and BlueMap at an address.
	translator, webMap func(ctx context.Context, address string) error
	tick               func(uid types.UID, session string)
	targets            chan pollTarget
	changed            chan event.GenericEvent

	mu     sync.Mutex
	latest map[types.NamespacedName]agentReading
	polled map[types.NamespacedName]pollTimes
	fences map[types.NamespacedName]fence
}

// fence is where a server stands in its restores. A restore replaces the
// world, and the agent's access files with it, so a reading from an agent
// that ran before or while one held the server describes a world that is
// gone. epoch moves when a restore takes the server and when it lets go; a
// poll publishes only while the server is not held, under the epoch it
// started in: polls started after the restore read the restored server's
// agent, since the restore works only once the server's Pod is gone.
type fence struct {
	epoch uint64
	held  bool
}

// pollTarget is a server's agent and the session (Pod and container start)
// it serves; the zero endpoint stops its poll, and gone also drops its poll
// times.
type pollTarget struct {
	server   types.NamespacedName
	uid      types.UID
	session  string
	endpoint agent.Endpoint
	// geyser and blueMap are the addresses of the Pod's sidecars, empty
	// without one.
	geyser, blueMap string
	gone            bool
}

// pollTimes are a server's last agent read and used-bytes refresh. They
// outlive its polls, so one restarted by flapping readiness keeps the
// cadences; a restore drops them.
type pollTimes struct{ read, used time.Time }

// agentReading is the latest successful status from a server's agent. usedBytes
// is refreshed every usedBytesPollEvery.
type agentReading struct {
	voice     voiceHealth
	geyser    sidecarHealth
	blueMap   sidecarHealth
	session   string
	readAt    time.Time
	players   v1alpha1.PlayersStatus
	usedBytes int64
	used      bool
	// access is the agent's access report as status.access would carry it,
	// nil without a report or for one that could not read the files. It
	// keeps its pointer and timestamp until the filtered contents change.
	access *v1alpha1.AccessStatus
}

// current reports a recent reading of the process that runs in pod.
func (r agentReading) current(pod *corev1.Pod, now time.Time) bool {
	return workload.Started(pod) && r.session == workload.Session(pod) && now.Sub(r.readAt) < 2*playersPollPeriod
}

// Limits of status.access from the API.
const (
	maxAccessAdded            = 32
	maxAccessOperatorsRemoved = 64
	maxAccessPlayersRemoved   = 256
)

// The API's patterns of a player's UUID and name; a name has at most 16
// characters.
var (
	playerUUIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	playerNamePattern = regexp.MustCompile(`^\.?[A-Za-z0-9_]+$`)
)

// withAccess is r with the agent's access report rep read at now. The agent
// is untrusted: entries the API would refuse (a UUID, name or level it does
// not accept) are left out and counted in invalid, as one would fail the
// whole status write; additions beyond the API's limit are counted in
// moreAdded. A correct agent never reports more removals than spec.access
// lists, so those beyond the limits are cut without a count.
func (r agentReading) withAccess(rep *agentv1.AccessReport, now time.Time) agentReading {
	a := accessStatus(rep, now)
	if !sameAccess(r.access, a) {
		r.access = a
	}
	return r
}

func accessStatus(rep *agentv1.AccessReport, now time.Time) *v1alpha1.AccessStatus {
	if rep == nil || rep.Error != "" || rep.Generation < 0 {
		return nil
	}
	a := &v1alpha1.AccessStatus{Generation: rep.Generation,
		MoreAdded: max(rep.MoreAdded, 0), Invalid: max(rep.Invalid, 0),
		ObservedTime: metav1.Time{Time: now.UTC().Truncate(time.Second)}}
	if rep.AllowlistEnabled != nil {
		a.AllowlistEnabled = new(*rep.AllowlistEnabled)
	}
	invalid := 0
	for _, o := range rep.OperatorsAdded {
		switch {
		case !validPlayer(o.UUID, o.Name) || o.Level < 1 || o.Level > 4:
			invalid++
		case len(a.OperatorsAdded) == maxAccessAdded:
			a.MoreAdded = addCount(a.MoreAdded, 1)
		default:
			if a.OperatorsAdded == nil {
				a.OperatorsAdded = make([]v1alpha1.ServerOperator, 0, min(len(rep.OperatorsAdded), maxAccessAdded))
			}
			a.OperatorsAdded = append(a.OperatorsAdded, v1alpha1.ServerOperator{UUID: o.UUID, Name: v1alpha1.PlayerName(o.Name),
				Level: o.Level, BypassesPlayerLimit: o.BypassesPlayerLimit})
		}
	}
	a.OperatorsRemoved, invalid = accessPlayers(rep.OperatorsRemoved, maxAccessOperatorsRemoved, nil, invalid)
	a.PlayersAdded, invalid = accessPlayers(rep.PlayersAdded, maxAccessAdded, &a.MoreAdded, invalid)
	a.PlayersRemoved, invalid = accessPlayers(rep.PlayersRemoved, maxAccessPlayersRemoved, nil, invalid)
	a.Invalid = addCount(a.Invalid, invalid)
	return a
}

// accessPlayers are the valid players of ps, at most limit of them; more
// counts those beyond it when it is set. invalid is returned with the
// invalid ones added.
func accessPlayers(ps []agentv1.AccessPlayer, limit int, more *int32, invalid int) ([]v1alpha1.Player, int) {
	var out []v1alpha1.Player
	for _, p := range ps {
		switch {
		case !validPlayer(p.UUID, p.Name):
			invalid++
		case len(out) == limit:
			if more != nil {
				*more = addCount(*more, 1)
			}
		default:
			if out == nil {
				out = make([]v1alpha1.Player, 0, min(len(ps), limit))
			}
			out = append(out, v1alpha1.Player{UUID: p.UUID, Name: v1alpha1.PlayerName(p.Name)})
		}
	}
	return out, invalid
}

func validPlayer(uuid, name string) bool {
	return playerUUIDPattern.MatchString(uuid) && len(name) <= 16 && playerNamePattern.MatchString(name)
}

// addCount adds n to c without overflowing.
func addCount(c int32, n int) int32 { return int32(min(int64(c)+int64(n), int64(1<<31-1))) }

func newPoller(agents agentClient, tick func(uid types.UID, session string)) *poller {
	return &poller{agents: agents, translator: checkGeyser, webMap: checkBlueMap, tick: tick, targets: make(chan pollTarget), changed: make(chan event.GenericEvent),
		latest: map[types.NamespacedName]agentReading{}, polled: map[types.NamespacedName]pollTimes{},
		fences: map[types.NamespacedName]fence{}}
}

// NeedLeaderElection ties the poller to the controller it feeds.
func (p *poller) NeedLeaderElection() bool { return true }

func (p *poller) Start(ctx context.Context) error {
	type poll struct {
		geyser, blueMap string
		endpoint        agent.Endpoint
		session         string
		stop            context.CancelFunc
	}
	polls := map[types.NamespacedName]poll{}
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		select {
		case <-ctx.Done():
			for _, pl := range polls {
				pl.stop()
			}
			return nil
		case t := <-p.targets:
			cur, ok := polls[t.server]
			if ok && cur.endpoint == t.endpoint && cur.session == t.session && cur.geyser == t.geyser && cur.blueMap == t.blueMap {
				continue
			}
			if ok {
				p.mu.Lock()
				cur.stop()
				delete(p.latest, t.server)
				p.mu.Unlock()
				delete(polls, t.server)
			}
			if t.gone {
				p.mu.Lock()
				delete(p.polled, t.server)
				delete(p.fences, t.server)
				p.mu.Unlock()
			}
			if t.endpoint == (agent.Endpoint{}) {
				continue
			}
			pctx, stop := context.WithCancel(ctx)
			polls[t.server] = poll{geyser: t.geyser, blueMap: t.blueMap, endpoint: t.endpoint, session: t.session, stop: stop}
			p.mu.Lock()
			epoch := p.fences[t.server].epoch
			p.mu.Unlock()
			wg.Go(func() { p.poll(pctx, t, epoch) })
		}
	}
}

// poll reads t's agent once a read is due and then every playersPollPeriod;
// it publishes under epoch, the server's when it started.
func (p *poller) poll(ctx context.Context, t pollTarget, epoch uint64) {
	var wait time.Duration
	if !p.times(ctx, t.server, func(pt *pollTimes) { wait = time.Until(pt.read.Add(playersPollPeriod)) }) {
		return
	}
	if wait > 0 {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
	tick := time.NewTicker(playersPollPeriod)
	defer tick.Stop()
	// Start dropped the reading of the poll before this one, so the first is
	// published even when it equals the zero reading.
	last := agentReading{session: t.session}
	first := true
	for {
		if !p.times(ctx, t.server, func(pt *pollTimes) { pt.read = time.Now() }) {
			return
		}
		rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		s, err := p.agents.Status(rctx, t.endpoint)
		cancel()
		if err != nil {
			logf.FromContext(ctx).V(1).Info("polling the agent", "server", t.server, "err", err.Error())
			// Keep occupancy and access at their last successful reading.
			p.mu.Lock()
			if a, ok := p.latest[t.server]; ok && ctx.Err() == nil && a.session == t.session {
				a.voice, a.geyser, a.blueMap = voiceHealth{}, sidecarHealth{}, sidecarHealth{}
				p.latest[t.server] = a
			}
			p.mu.Unlock()
			last.voice, last.geyser, last.blueMap = voiceHealth{}, sidecarHealth{}, sidecarHealth{}
			// A pass ticks running time from the Pod's container state, so a
			// stop still loses at most a minute.
			p.enqueue(ctx, t.server)
		} else {
			// The answer shows the session still runs.
			p.tick(t.uid, t.session)
			next := last
			next.voice = voiceReport(s.Voice)
			next.geyser = p.sidecarHealth(ctx, t, t.geyser, p.translator)
			next.blueMap = p.sidecarHealth(ctx, t, t.blueMap, p.webMap)
			next.players = v1alpha1.PlayersStatus{Online: max(s.Players.Online, 0), Max: max(s.Players.Max, 0)}
			next = next.withAccess(s.Access, time.Now())
			p.times(ctx, t.server, func(pt *pollTimes) {
				if now := time.Now(); now.Sub(pt.used) >= usedBytesPollEvery {
					pt.used, next.usedBytes, next.used = now, max(s.DataUsedBytes, 0), true
				}
			})
			if p.publish(ctx, t.server, epoch, next) && (first || next != last) {
				last, first = next, false
				p.enqueue(ctx, t.server)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (p *poller) enqueue(ctx context.Context, server types.NamespacedName) {
	srv := &v1alpha1.MinecraftServer{Namespace: server.Namespace, Name: server.Name}
	select {
	case p.changed <- event.GenericEvent{Object: srv}:
	case <-ctx.Done():
	}
}

// publish records r, read by a poll started in epoch, unless the server's
// poll was stopped meanwhile (Start stops it and drops its reading under
// the same lock) or a restore holds the server or held it since.
func (p *poller) publish(ctx context.Context, server types.NamespacedName, epoch uint64, r agentReading) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if f := p.fences[server]; ctx.Err() != nil || f.held || f.epoch != epoch {
		return false
	}
	// Stamp only the cached copy so unchanged polls refresh occupancy
	// without enqueueing another reconciliation.
	r.readAt = time.Now()
	p.latest[server] = r
	return true
}

// hold drops server's reading when a restore takes it, and publishes none
// until release. It drops the poll times too: the restored server's agent
// is read as soon as its Pod is ready, its used bytes with it.
func (p *poller) hold(server types.NamespacedName) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if f := p.fences[server]; !f.held {
		p.fences[server] = fence{epoch: f.epoch + 1, held: true}
	}
	delete(p.latest, server)
	delete(p.polled, server)
}

// release lets go of server once no restore holds it. The polls that ran
// until then never publish again.
func (p *poller) release(server types.NamespacedName) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if f, ok := p.fences[server]; ok && f.held {
		p.fences[server] = fence{epoch: f.epoch + 1}
	}
}

// times runs f on server's poll times unless its poll was stopped: Start
// stops it under the same lock, so a stopped poll never moves them.
func (p *poller) times(ctx context.Context, server types.NamespacedName, f func(*pollTimes)) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if ctx.Err() != nil {
		return false
	}
	pt := p.polled[server]
	f(&pt)
	p.polled[server] = pt
	return true
}

func (p *poller) reading(server types.NamespacedName) (agentReading, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	r, ok := p.latest[server]
	return r, ok
}

// watch starts, moves or stops (the zero endpoint) a server's poll.
func (p *poller) watch(ctx context.Context, t pollTarget) {
	select {
	case p.targets <- t:
	case <-ctx.Done():
	}
}
