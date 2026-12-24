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
