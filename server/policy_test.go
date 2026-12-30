package server

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/optest"
	"github.com/qumine/operator/queue"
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
		// The garbage collector is done with what the server owned.
		optest.Edit(c, c.Server("last"), func(s *v1alpha1.MinecraftServer) { s.Finalizers = []string{Finalizer} })
		if err := pass(); err != nil {
			t.Fatal(err)
		}
		if c.Exists(client.ObjectKeyFromObject(np), np) {
			t.Error("the policy without an owner was left behind")
		}
	}
}

// A policy that can't be applied keeps a server from starting, not from
// stopping. The pass still reports it.
func TestStopNeedsNoPolicy(t *testing.T) {
	c := optest.NewCluster(t, indexes)
	c.Fixtures("stops", false)
	c.MustCreate(optest.NewServer("stops", "stops"))
	n := &noPolicies{Client: c}
	r := &Reconciler{Client: n, APIReader: c, OperatorNamespace: optest.OperatorNamespace, Agents: optest.Keyring, Events: &events.FakeRecorder{}, Network: optest.Network}
	passes := func(fail bool) {
		t.Helper()
		for range 4 {
			if _, err := r.Reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key("stops")}); (err != nil) != fail {
				t.Fatalf("the pass ended with %v", err)
			}
		}
	}
	replicas := func(want int32) {
		t.Helper()
		if got := *c.StatefulSet("stops").Spec.Replicas; got != want {
			t.Errorf("%d replicas, want %d", got, want)
		}
	}
	passes(false)
	replicas(1)
	c.MustDelete(&networkingv1.NetworkPolicy{Namespace: "games", Name: PolicyName(c.Server("stops"), "files")})
	n.broken = true
	optest.Edit(c, c.Server("stops"), func(s *v1alpha1.MinecraftServer) { s.Spec.RunStrategy = v1alpha1.RunStopped })
	passes(true)
	replicas(0)
	optest.Edit(c, c.Server("stops"), func(s *v1alpha1.MinecraftServer) { s.Spec.RunStrategy = v1alpha1.RunAlways })
	passes(true)
	replicas(0)
	n.broken = false
	passes(false)
	replicas(1)

	// A sleep drains first. It does not restart the server on the way.
	c.MustDelete(&networkingv1.NetworkPolicy{Namespace: "games", Name: PolicyName(c.Server("stops"), "files")})
	n.broken = true
	template := c.StatefulSet("stops").Spec.Template
	// A Pod of an earlier template that never became ready: replacing it is a
	// start too.
	stuck := &corev1.Pod{Name: workload.PodName(c.Server("stops")), Namespace: "games", Labels: template.Labels,
		Annotations: map[string]string{AnnotationConfigHash: "earlier"}}
	c.MustCreate(stuck)
	optest.Edit(c, c.Server("stops"), func(s *v1alpha1.MinecraftServer) {
		s.Spec.RunStrategy, s.Spec.SleepRequest, s.Spec.RestartRequest = v1alpha1.RunOnDemand, "now", "now"
	})
	passes(true)
	if !c.Exists(client.ObjectKeyFromObject(stuck), stuck) {
		t.Error("the drain replaced the Pod")
	}
	c.MustDelete(stuck)
	sts := c.StatefulSet("stops")
	if !equality.Semantic.DeepEqual(sts.Spec.Template, template) {
		t.Error("the drain changed the Pod template")
	}
	if sts.Annotations[AnnotationDrainStarted] == "" && sts.Annotations[AnnotationSleeping] == "" {
		t.Errorf("the server does not go to sleep: %v", sts.Annotations)
	}

	// Nor does the drain of a stopped server start it.
	optest.Edit(c, c.Server("stops"), func(s *v1alpha1.MinecraftServer) { s.Spec.RunStrategy = v1alpha1.RunStopped })
	passes(true)
	replicas(0)
	optest.Edit(c, c.Server("stops"), func(s *v1alpha1.MinecraftServer) {
		s.Spec.RunStrategy, s.Spec.SleepRequest = v1alpha1.RunOnDemand, "again"
	})
	passes(true)
	replicas(0)
}

// A backup or the file manager can wait for its policy whatever the server
// itself waits for, so both policies come back in every such pass.
func TestPoliciesComeBackWhateverTheServerWaitsFor(t *testing.T) {
	for what, happens := range map[string]func(*testing.T, *optest.Cluster){
		"no class": func(_ *testing.T, c *optest.Cluster) { c.MustDelete(&v1alpha1.MinecraftServerClass{Name: "blocked"}) },
		"no catalog and no StatefulSet": func(_ *testing.T, c *optest.Cluster) {
			c.MustDelete(&v1alpha1.MinecraftRuntimeCatalog{Name: "blocked"})
			c.MustDelete(c.StatefulSet("blocked"))
		},
		"a recovery whose restore waits for a backup": func(t *testing.T, c *optest.Cluster) {
			srv := c.Server("blocked")
			b := queue.Backup(srv, "before", v1alpha1.BackupManual)
			c.MustCreate(b)
			b.Status.Phase, b.Status.CapturedBy = v1alpha1.OperationRunning, v1alpha1.BackupCapturedByOperator
			if err := c.Status().Update(t.Context(), b); err != nil {
				t.Fatal(err)
			}
			optest.Edit(c, srv, func(s *v1alpha1.MinecraftServer) {
				s.Spec.Recovery = &v1alpha1.RecoveryRequest{Name: "back", NewWorld: true}
			})
		},
	} {
		t.Run(what, func(t *testing.T) { policiesComeBack(t, happens) })
	}
}

func policiesComeBack(t *testing.T, happens func(*testing.T, *optest.Cluster)) {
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
	happens(t, c)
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
