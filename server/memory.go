package server

import (
	"context"
	"crypto/sha256"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"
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

	// statusVersion is the server's resourceVersion after the operator's last
	// status write, made at statusWritten.
	statusVersion string
	statusWritten time.Time

	// applied is the operator's last apply of each of the server's objects.
	applied map[string]appliedObject
}

// appliedObject is the digest of what an apply sent and the revision the API
// server answered it with.
type appliedObject struct {
	digest          [sha256.Size]byte
	resourceVersion string
	uid             types.UID
	generation      int64
	// at is when it was applied, recorded only for what no cache confirms.
	at time.Time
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

// repeats counts the passes in a row, per server, that schedule another.
type repeats struct {
	mu sync.Mutex
	m  map[types.NamespacedName]int
}

func (r *repeats) count(server types.NamespacedName, again bool) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !again {
		delete(r.m, server)
		return 0
	}
	if r.m == nil {
		r.m = map[types.NamespacedName]int{}
	}
	r.m[server]++
	return r.m[server]
}

// copies makes the copies of an object of the operator's namespace into a
// server's, one after the other per copy. A worker that read the source before
// a rotation then never writes after one that read it since. Workers that wait
// for a copy share the next one: it reads the source after they asked for it.
type copies struct {
	mu   sync.Mutex
	m    map[types.NamespacedName]*copying
	tick uint64
}

type copying struct {
	turn chan struct{}
	// started is when the last copy that succeeded began, in ticks, and name
	// its result.
	started uint64
	name    string
}

func (c *copies) now() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.tick++
	return c.tick
}

func (c *copies) of(key types.NamespacedName) *copying {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[types.NamespacedName]*copying{}
	}
	if c.m[key] == nil {
		c.m[key] = &copying{turn: make(chan struct{}, 1)}
	}
	return c.m[key]
}

// make runs run for key in its turn and returns the name of what it made.
func (c *copies) make(ctx context.Context, key types.NamespacedName, run func() (string, error)) (string, error) {
	asked, k := c.now(), c.of(key)
	select {
	case k.turn <- struct{}{}:
		defer func() { <-k.turn }()
	case <-ctx.Done():
		return "", ctx.Err()
	}
	if k.started > asked {
		return k.name, nil
	}
	started := c.now()
	name, err := run()
	if err == nil {
		k.started, k.name = started, name
	}
	return name, err
}
