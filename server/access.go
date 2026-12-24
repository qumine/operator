package server

import (
	"context"
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/kube"
)

// publishAccess sets status.access from the agent's last access report
// when the agent asserted the access generation the operator stamps now:
// the report then describes in-game changes since the current spec.access.
// A report from an older generation (the agent has not applied the change,
// or a live apply waits for the next start) is not published, and a
// status.access of another generation is cleared, on every status write: a
// tool adopting it would apply drift from an older spec onto the new one.
// Otherwise status.access stays, also while the server is stopped or
// asleep: the next start keeps the in-game changes, so it stays true.
func (r *Reconciler) publishAccess(ctx context.Context, srv *v1alpha1.MinecraftServer, st *statusBuilder) error {
	prev := st.next.Access
	var rep *v1alpha1.AccessStatus
	if r.poller != nil {
		if a, ok := r.poller.reading(client.ObjectKeyFromObject(srv)); ok {
			rep = a.access
		}
	}
	if prev == nil && rep == nil {
		return nil
	}
	generation := st.obs.accessGeneration
	if generation == 0 {
		// Blocked and restoring servers can publish status before applying
		// the access ConfigMap. Only those paths need a separate read.
		_, revision, err := r.accessConfigMap(ctx, srv)
		if err != nil {
			return err
		}
		generation = revision.stamp
	}
	st.next.Access = nextAccess(prev, rep, generation)
	return nil
}

// Ignore the report time when deciding whether a poll changed access.
func sameAccess(prev, rep *v1alpha1.AccessStatus) bool {
	if prev == nil || rep == nil {
		return prev == rep
	}
	return prev.Generation == rep.Generation && prev.Invalid == rep.Invalid && prev.MoreAdded == rep.MoreAdded &&
		ptr.Equal(prev.AllowlistEnabled, rep.AllowlistEnabled) &&
		slices.Equal(prev.OperatorsAdded, rep.OperatorsAdded) && slices.Equal(prev.OperatorsRemoved, rep.OperatorsRemoved) &&
		slices.Equal(prev.PlayersAdded, rep.PlayersAdded) && slices.Equal(prev.PlayersRemoved, rep.PlayersRemoved)
}

// nextAccess is status.access after prev, given the agent's report rep
// (nil without one) and the access generation the operator stamps. A report
// whose content prev already shows keeps prev's observedTime, so a restarted
// poll or operator writes nothing.
func nextAccess(prev, rep *v1alpha1.AccessStatus, generation int64) *v1alpha1.AccessStatus {
	switch {
	case rep != nil && rep.Generation == generation:
		if sameAccess(prev, rep) {
			return prev
		}
		return rep.DeepCopy()
	case prev != nil && prev.Generation != generation:
		return nil
	default:
		return prev
	}
}

// accessConfigMap returns nil and the previous stamp when both the desired
// server generation and the confirmed ConfigMap are unchanged. A lagging
// informer must never resurrect an access generation that was replaced.
func (r *Reconciler) accessConfigMap(ctx context.Context, srv *v1alpha1.MinecraftServer) (*corev1.ConfigMap, accessRevision, error) {
	key := types.NamespacedName{Namespace: srv.Namespace, Name: accessName(srv)}
	live := &corev1.ConfigMap{}
	found, err := kube.GetReadOnly(ctx, r.Client, key, live)
	if err != nil {
		return nil, accessRevision{}, err
	}
	var prev accessRevision
	var applied string
	r.mem.with(srv.UID, func(m *serverMemory) {
		prev = m.access
		applied = m.applied["ConfigMap/"+key.Name].resourceVersion
	})
	if !found || applied == "" || live.ResourceVersion != applied {
		// Do not decode an API response into informer-owned maps.
		live = &corev1.ConfigMap{}
		found, err = kube.Get(ctx, r.APIReader, key, live)
		if err != nil {
			return nil, accessRevision{}, err
		}
	} else if srv.Generation > 0 && srv.Generation == prev.serverGeneration && prev.resourceVersion == applied &&
		live.UID != "" && live.UID == prev.uid && live.DeletionTimestamp.IsZero() {
		return nil, prev, nil
	}
	rev := accessRevision{serverGeneration: srv.Generation}
	if found {
		rev.uid = live.UID
	} else {
		live = nil
	}
	cm, stamp, err := AccessConfigMap(srv, live)
	rev.stamp = stamp
	return cm, rev, err
}
