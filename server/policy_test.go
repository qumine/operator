package server

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/optest"
	"github.com/qumine/operator/workload"
)

// noPolicies refuses to apply NetworkPolicies while broken is set.
type noPolicies struct {
	client.Client
	broken bool
}

func (n *noPolicies) Apply(ctx context.Context, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
	if k, ok := obj.(interface{ GetKind() string }); ok && n.broken && k.GetKind() == "NetworkPolicy" {
		return errors.New("policies are refused")
	}
	return n.Client.Apply(ctx, obj, opts...)
}

// A deletion applies the policy that the final backup's Job waits for. What
// keeps that away is an event, and the volume stays. In a foreground deletion, the
// policy must not be the server's, or it is collected before the Job ends.
func TestFinalBackupHasItsPolicy(t *testing.T) {
	for _, foreground := range []bool{false, true} {
		c := optest.NewCluster(t, indexes)
		c.Fixtures("last", true)
		n := &noPolicies{Client: c}
		recorder := events.NewFakeRecorder(50)
		r := &Reconciler{Client: n, APIReader: c, OperatorNamespace: optest.OperatorNamespace, Agents: optest.Keyring, Events: recorder, Network: optest.Network}
		pass := func() error {
			_, err := r.Reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key("last")})
			return err
		}
		c.MustCreate(optest.NewServer("last", "last"))
		for range 4 {
			if err := pass(); err != nil {
				t.Fatal(err)
			}
		}
		srv := c.Server("last")
		vol, err := workload.CachedVolumes(t.Context(), c, srv)
		if err != nil || vol.PVC == nil {
			t.Fatalf("no volume: %v", err)
		}
		optest.Edit(c, vol.PVC, func(p *corev1.PersistentVolumeClaim) {
			p.Annotations = map[string]string{workload.AnnotationDataInitializedTime: "2026-12-01T10:00:00Z"}
		})
		c.MustDelete(&networkingv1.NetworkPolicy{Namespace: "games", Name: PolicyName(srv, "job")})
		if foreground {
			optest.Edit(c, srv, func(s *v1alpha1.MinecraftServer) {
				s.Finalizers = append(s.Finalizers, metav1.FinalizerDeleteDependents)
			})
		}
		c.MustDelete(srv)

		n.broken = true
		if err := pass(); err == nil {
			t.Error("the pass reports no problem")
		}
		final := &v1alpha1.MinecraftBackup{Namespace: "games", Name: FinalBackupName(srv)}
		var said []string
		for len(recorder.Events) > 0 {
			said = append(said, <-recorder.Events)
		}
		if !slices.ContainsFunc(said, func(e string) bool {
			return strings.Contains(e, "FinalBackupBlocked") && strings.Contains(e, "policies are refused")
		}) {
			t.Errorf("no event says why: %q", said)
		}

		n.broken = false
		if err := pass(); err != nil {
			t.Fatal(err)
		}
		if has, err := HasPolicy(t.Context(), c, srv, "job"); err != nil || !has || !c.Exists(client.ObjectKeyFromObject(final), final) {
			t.Fatalf("policy %t (%v), and the final backup is asked for: %t", has, err, c.Exists(client.ObjectKeyFromObject(final), final))
		}
		np := &networkingv1.NetworkPolicy{Namespace: "games", Name: PolicyName(srv, "job")}
		c.Read(np)
		if owned := len(np.OwnerReferences) > 0; owned == foreground {
			t.Errorf("foreground %t: the policy has the owners %v", foreground, np.OwnerReferences)
		}
		if !foreground {
			continue
		}
		c.Read(final)
		final.Status.Phase = v1alpha1.OperationCompleted
		if err := c.Status().Update(t.Context(), final); err != nil {
			t.Fatal(err)
		}
		if err := pass(); err != nil {
			t.Fatal(err)
		}
		if c.Exists(client.ObjectKeyFromObject(np), np) {
			t.Error("the policy without an owner was left behind")
		}
	}
}

// A blocked server's volume can still be backed up and its files opened, so
// both policies come back there too.
func TestBlockedServerKeepsItsPolicies(t *testing.T) {
	c := optest.NewCluster(t, indexes)
	c.Fixtures("blocked", false)
	c.MustCreate(optest.NewServer("blocked", "blocked"))
	r := &Reconciler{Client: c, APIReader: c, OperatorNamespace: optest.OperatorNamespace, Agents: optest.Keyring, Events: &events.FakeRecorder{}, Network: optest.Network}
	passes := func() {
		t.Helper()
		for range 4 {
			if _, err := r.Reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key("blocked")}); err != nil {
				t.Fatal(err)
			}
		}
	}
	passes()
	srv := c.Server("blocked")
	c.MustDelete(&v1alpha1.MinecraftServerClass{Name: "blocked"})
	for _, component := range []string{"job", "files"} {
		c.MustDelete(&networkingv1.NetworkPolicy{Namespace: "games", Name: PolicyName(srv, component)})
	}
	passes()
	for _, component := range []string{"job", "files"} {
		if has, err := HasPolicy(t.Context(), c, srv, component); err != nil || !has {
			t.Errorf("no policy for %s: %v", component, err)
		}
	}
}
