package server

import (
	"testing"
	"testing/synctest"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/optest"
)

// A Service deleted right after it was created comes back without an event
// from anything else: a start can wait for its address.
func TestDeletedServiceComesBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := optest.NewCluster(t, indexes)
		catalog, class := optest.FixtureObjects("again", false)
		class.Spec.Exposure = &v1alpha1.Exposure{Service: &v1alpha1.ExposureService{}}
		c.MustCreate(catalog)
		c.MustCreate(class)
		srv := optest.NewServer("again", "again")
		srv.Spec.Bedrock = &v1alpha1.Bedrock{} // it waits for the address
		c.MustCreate(srv)
		r := &Reconciler{Client: c, APIReader: c, OperatorNamespace: optest.OperatorNamespace, Agents: optest.Keyring,
			Events: &events.FakeRecorder{}, Network: optest.Network}
		pass := func() reconcile.Result {
			t.Helper()
			res, err := r.Reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key("again")})
			if err != nil {
				t.Fatal(err)
			}
			return res
		}
		pass()
		if err := c.Delete(t.Context(), &corev1.Service{Namespace: "games", Name: "again"}); err != nil {
			t.Fatal(err)
		}
		for start := time.Now(); ; {
			res := pass()
			if c.Exists(optest.Key("again"), &corev1.Service{}) {
				return
			}
			if res.RequeueAfter == 0 || time.Since(start) > 20*time.Second {
				t.Fatalf("no Service, and the next pass after %s", res.RequeueAfter)
			}
			time.Sleep(res.RequeueAfter)
		}
	})
}

// Clearing up after an older operator deletes only the server's own policy.
func TestClearingLeavesOthersPolicies(t *testing.T) {
	for _, own := range []bool{true, false} {
		c := optest.NewCluster(t, indexes)
		c.Fixtures("older", false)
		c.MustCreate(optest.NewServer("fox", "older"))
		c.MustCreate(optest.NewServer("other", "older"))
		fox, owner := c.Server("fox"), c.Server("other")
		if own {
			owner = fox
		}
		policy := func(srv *v1alpha1.MinecraftServer, name string) {
			c.MustCreate(networkPolicy(srv, name, "job", map[string]string{v1alpha1.LabelServerUID: string(srv.UID)}, nil, nil))
		}
		policy(fox, olderPolicyName(fox, "job"))
		policy(owner, PolicyName(fox, "job"))
		r := &Reconciler{Client: c, APIReader: c, OperatorNamespace: optest.OperatorNamespace, Agents: optest.Keyring,
			Events: &events.FakeRecorder{}, Network: optest.Network}
		if _, err := r.Reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key("fox")}); err != nil {
			t.Fatal(err)
		}
		if left := c.Exists(optest.Key(PolicyName(fox, "job")), &networkingv1.NetworkPolicy{}); left == own {
			t.Errorf("own policy %t: it is left %t", own, left)
		}
	}
}

// A policy that someone else made keeps what it says, whatever its name has in
// common with the server's, and the server gets its own three beside it.
func TestAnothersPolicyIsNotTakenOver(t *testing.T) {
	c := optest.NewCluster(t, indexes)
	c.Fixtures("strict", false)
	names := []string{"fox", "fox-jobs", "fox-files", "fox.server", "fox.job", "fox.files"}
	for _, n := range names {
		c.MustCreate(&networkingv1.NetworkPolicy{Namespace: "games", Name: n})
	}
	c.MustCreate(optest.NewServer("fox", "strict"))
	r := &Reconciler{Client: c, APIReader: c, OperatorNamespace: optest.OperatorNamespace, Agents: optest.Keyring,
		Events: &events.FakeRecorder{}, Network: optest.Network}
	for range 3 {
		if _, err := r.Reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key("fox")}); err != nil {
			t.Fatal(err)
		}
	}
	var list networkingv1.NetworkPolicyList
	if err := c.List(t.Context(), &list, client.InNamespace("games")); err != nil {
		t.Fatal(err)
	}
	own := 0
	for _, p := range list.Items {
		if metav1.IsControlledBy(&p, c.Server("fox")) {
			own++
		} else if len(p.Spec.PodSelector.MatchLabels) != 0 {
			t.Errorf("%s now selects %v", p.Name, p.Spec.PodSelector.MatchLabels)
		}
	}
	if own != 3 || len(list.Items) != len(names)+3 {
		t.Errorf("the server has %d policies of %d, want 3 of its own beside the others", own, len(list.Items))
	}
}

// The catalog's reference changes while a worker holds the old catalog, or the
// catalog is deleted after that. The copy stays the one it named last.
func TestChangedPullSecretReferenceIsNotReverted(t *testing.T) {
	c := optest.NewCluster(t, indexes)
	for _, v := range []string{"old", "new"} {
		c.MustCreate(&corev1.Secret{Namespace: optest.OperatorNamespace, Name: v, Type: corev1.SecretTypeDockerConfigJson,
			Data: map[string][]byte{corev1.DockerConfigJsonKey: []byte(v)}})
	}
	catalog, _ := optest.FixtureObjects("cat", false)
	catalog.Spec.ImagePullSecretRef = &v1alpha1.OperatorSecretReference{Name: "old"}
	c.MustCreate(catalog)
	stale := catalog.DeepCopy()
	r := &Reconciler{Client: c, APIReader: c, OperatorNamespace: optest.OperatorNamespace}
	a, b := optest.NewServer("a", "x"), optest.NewServer("b", "x")
	a.UID, b.UID = "a", "b"
	optest.Edit(c, catalog, func(o *v1alpha1.MinecraftRuntimeCatalog) { o.Spec.ImagePullSecretRef.Name = "new" })
	name, err := r.ensurePullSecret(t.Context(), b, catalog)
	if err != nil {
		t.Fatal(err)
	}
	check := func(when string) {
		t.Helper()
		var s corev1.Secret
		if err := c.Get(t.Context(), client.ObjectKey{Namespace: "games", Name: name}, &s); err != nil {
			t.Fatal(err)
		}
		if got := string(s.Data[corev1.DockerConfigJsonKey]); got != "new" {
			t.Errorf("%s, the copy has the %s credentials", when, got)
		}
	}
	if _, err := r.ensurePullSecret(t.Context(), a, stale); err != nil {
		t.Fatal(err)
	}
	check("after a change")
	if err := c.Delete(t.Context(), catalog); err != nil {
		t.Fatal(err)
	}
	if _, err := r.ensurePullSecret(t.Context(), a, stale); !apierrors.IsConflict(err) {
		t.Errorf("the pass goes on with a deleted catalog: %v", err)
	}
	check("after a deletion")
}
