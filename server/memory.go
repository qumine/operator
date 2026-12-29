package server

import (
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
