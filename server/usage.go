package server

import (
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/workload"
)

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
