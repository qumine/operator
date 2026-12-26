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
	prev, prevBedrock := st.next.Access, st.next.BedrockAccess
	var rep *v1alpha1.AccessStatus
	var repBedrock *v1alpha1.BedrockAccessStatus
	if r.poller != nil {
		if a, ok := r.poller.reading(client.ObjectKeyFromObject(srv)); ok {
			rep, repBedrock = a.access, a.bedrockAccess
		}
	}
	if !nativeBedrock(srv) {
		prevBedrock, repBedrock, st.next.BedrockAccess = nil, nil, nil
	}
	if prev == nil && rep == nil && prevBedrock == nil && repBedrock == nil {
		return nil
	}
	generation := st.obs.accessGeneration
	if generation == 0 {
		// Blocked and restoring servers can publish status before applying
		// the access ConfigMap. Only those paths need a separate read.
		var err error
		if _, generation, err = r.accessConfigMap(ctx, srv); err != nil {
			return err
		}
	}
	st.next.Access = nextAccess(prev, rep, generation)
	st.next.BedrockAccess = nextBedrockAccess(prevBedrock, repBedrock, generation, srv.Spec.BedrockAccess != nil)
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
		return rep
	case prev != nil && prev.Generation != generation:
		return nil
	default:
		return prev
	}
}

// accessConfigMap renders the access ConfigMap and returns the generation it
// stamps. A lagging informer must never resurrect an access generation that
// was replaced, so the cached copy only counts while it is the one the last
// apply answered.
func (r *Reconciler) accessConfigMap(ctx context.Context, srv *v1alpha1.MinecraftServer) (*corev1.ConfigMap, int64, error) {
	key := types.NamespacedName{Namespace: srv.Namespace, Name: accessName(srv)}
	live := &corev1.ConfigMap{}
	found, err := kube.Get(ctx, r.Client, key, live)
	if err != nil {
		return nil, 0, err
	}
	var applied string
	r.mem.with(srv.UID, func(m *serverMemory) { applied = m.applied["ConfigMap/"+key.Name].resourceVersion })
	if !found || live.ResourceVersion != applied {
		live = &corev1.ConfigMap{} // decoding would keep the cached copy's keys
		if found, err = kube.Get(ctx, r.APIReader, key, live); err != nil {
			return nil, 0, err
		}
	}
	if !found {
		live = nil
	}
	return AccessConfigMap(srv, live)
}
