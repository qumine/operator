package proxy

import (
	"context"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/agent"
	"github.com/qumine/operator/workload"
)

// readsFor is how long reads go to a files Pod after filesPod checked it.
const readsFor = 5 * time.Second

// fileReads remembers the files Pods that filesPod checked a moment ago. A
// web map reads hundreds of files at once, and each check costs several
// uncached reads of the API server. A read needs no such check: at worst it
// comes from a volume that is about to be handed over, and handing it over
// deletes the Pod first. Writes are always checked.
type fileReads struct {
	flight singleflight.Group

	mu      sync.Mutex
	checked map[types.UID]checkedPod // by the server's UID
}

type checkedPod struct {
	pod   types.UID
	until time.Time
}

func (f *fileReads) lookup(server types.UID) (pod types.UID, ok bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.checked[server]
	return c.pod, ok && time.Now().Before(c.until)
}

func (f *fileReads) remember(server, pod types.UID) {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := time.Now()
	for uid, c := range f.checked {
		if !now.Before(c.until) {
			delete(f.checked, uid)
		}
	}
	if f.checked == nil {
		f.checked = map[types.UID]checkedPod{}
	}
	f.checked[server] = checkedPod{pod: pod, until: now.Add(readsFor)}
}

// readEndpoint is the agent of the server's files Pod for a request that
// only reads. Reads at the same time share one check, which goes on when the
// client that began it leaves.
func (s *Server) readEndpoint(ctx context.Context, srv *v1alpha1.MinecraftServer) (agent.Endpoint, error) {
	if want, ok := s.reads.lookup(srv.UID); ok {
		// The cache shows a deleted or replaced Pod, whose address another
		// tenant's Pod may get, without asking the API server.
		pod := &corev1.Pod{}
		err := s.Client.Get(ctx, types.NamespacedName{Namespace: srv.Namespace, Name: workload.FilesPodName(srv)}, pod)
		if err == nil && pod.UID == want && pod.DeletionTimestamp.IsZero() && reachable(pod) {
			return agent.EndpointFor(pod, s.Agents.Token(srv))
		}
	}
	done := s.reads.flight.DoChan(string(srv.UID), func() (any, error) {
		pod, err := s.filesPod(context.WithoutCancel(ctx), srv)
		if err != nil {
			return nil, err
		}
		s.reads.remember(srv.UID, pod.UID)
		return pod, nil
	})
	select {
	case <-ctx.Done():
		return agent.Endpoint{}, ctx.Err()
	case r := <-done:
		if r.Err != nil {
			return agent.Endpoint{}, r.Err
		}
		return agent.EndpointFor(r.Val.(*corev1.Pod), s.Agents.Token(srv))
	}
}
