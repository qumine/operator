package server

import (
	"fmt"
	"strings"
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

// A policy that someone else made keeps what it says. The server, which would
// run without its own, does not start, but it can always be stopped.
func TestAnothersPolicyIsNotTakenOver(t *testing.T) {
	c := optest.NewCluster(t, indexes)
	c.Fixtures("strict", false)
	r := &Reconciler{Client: c, APIReader: c, OperatorNamespace: optest.OperatorNamespace, Agents: optest.Keyring,
		Events: &events.FakeRecorder{}, Network: optest.Network}
	passes := func(name string) {
		t.Helper()
		for range 5 {
			if _, err := r.Reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key(name)}); err != nil {
				t.Error(err)
			}
		}
	}
	untouched := func(name string) {
		t.Helper()
		now := &networkingv1.NetworkPolicy{}
		if err := c.Get(t.Context(), optest.Key(name), now); err != nil {
			t.Fatal(err)
		}
		if len(now.OwnerReferences) != 0 || len(now.Spec.PodSelector.MatchLabels) != 0 {
			t.Errorf("%s was taken over: owners %v, selects %v", name, now.OwnerReferences, now.Spec.PodSelector.MatchLabels)
		}
	}

	c.MustCreate(&networkingv1.NetworkPolicy{Namespace: "games", Name: "fox.job"})
	c.MustCreate(optest.NewServer("fox", "strict"))
	passes("fox")
	untouched("fox.job")
	if n := *c.StatefulSet("fox").Spec.Replicas; n != 0 {
		t.Errorf("the server started with %d replicas and without a policy of its own", n)
	}
	if msg := fmt.Sprint(c.Server("fox").Status.Conditions); !strings.Contains(msg, "fox.job") {
		t.Errorf("the status does not name the policy: %s", msg)
	}

	for name, stop := range map[string]func(*v1alpha1.MinecraftServer){
		"plain": func(*v1alpha1.MinecraftServer) {},
		// Its check needs the policy as well.
		"updating": func(s *v1alpha1.MinecraftServer) { s.Spec.Software.Type = v1alpha1.SoftwareFolia },
	} {
		c.MustCreate(optest.NewServer(name, "strict"))
		passes(name)
		if n := *c.StatefulSet(name).Spec.Replicas; n != 1 {
			t.Fatalf("%s has %d replicas before", name, n)
		}
		policy := &networkingv1.NetworkPolicy{}
		if err := c.Get(t.Context(), optest.Key(name+".job"), policy); err != nil {
			t.Fatal(err)
		}
		optest.Edit(c, policy, func(p *networkingv1.NetworkPolicy) {
			p.OwnerReferences, p.Spec.PodSelector = nil, metav1.LabelSelector{}
		})
		optest.Edit(c, c.Server(name), func(s *v1alpha1.MinecraftServer) { s.Spec.RunStrategy = v1alpha1.RunStopped; stop(s) })
		passes(name)
		untouched(name + ".job")
		if n := *c.StatefulSet(name).Spec.Replicas; n != 0 {
			t.Errorf("%s did not stop: %d replicas", name, n)
		}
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
