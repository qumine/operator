package server

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/kube"
	"github.com/qumine/operator/optest"
)

// afterRead runs then once, right after a read of name: what another worker
// does between a pass's read and its write.
type afterRead struct {
	client.Reader
	name string
	then func()
}

func (a *afterRead) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	err := a.Reader.Get(ctx, key, obj, opts...)
	if then := a.then; key.Name == a.name && then != nil {
		a.then = nil
		then()
	}
	return err
}

// beforeWrite runs then once, right before the first write of a Service of
// that name, however it is written.
type beforeWrite struct {
	client.Client
	name string
	then func()
}

func (b *beforeWrite) before(name string) {
	if then := b.then; name == b.name && then != nil {
		b.then = nil
		then()
	}
}

func (b *beforeWrite) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if _, ok := obj.(*corev1.Service); ok {
		b.before(obj.GetName())
	}
	return b.Client.Create(ctx, obj, opts...)
}

func (b *beforeWrite) Apply(ctx context.Context, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
	if u, ok := obj.(interface {
		GetName() string
		GetKind() string
	}); ok && u.GetKind() == "Service" {
		b.before(u.GetName())
	}
	return b.Client.Apply(ctx, obj, opts...)
}

// Server fox publishes its ports on a Service with the name of server
// fox-ports. Whichever comes first keeps it, also when both found none.
func TestServersNeverTakeEachOthersService(t *testing.T) {
	c := optest.NewCluster(t, indexes)
	catalog, routed := optest.FixtureObjects("routed", false)
	routed.Spec.Exposure.Ports = &v1alpha1.ExposurePorts{}
	c.MustCreate(catalog)
	c.MustCreate(routed)
	direct := routed.DeepCopy()
	direct.ObjectMeta = metav1.ObjectMeta{Name: "direct"}
	direct.Spec.Exposure = &v1alpha1.Exposure{Service: &v1alpha1.ExposureService{}}
	c.MustCreate(direct)
	fox := optest.NewServer("fox", "routed")
	fox.Spec.Ports = []v1alpha1.ServerPort{{Name: "map", Port: 8100, Protocol: "TCP"}}
	c.MustCreate(fox)
	c.MustCreate(optest.NewServer("fox-ports", "direct"))

	r := &Reconciler{Client: c, APIReader: c, OperatorNamespace: optest.OperatorNamespace, Agents: optest.Keyring,
		Events: &events.FakeRecorder{}, Network: optest.Network}
	pass := func(name string) {
		t.Helper()
		if _, err := r.Reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key(name)}); err != nil {
			t.Fatal(err)
		}
	}
	var first corev1.Service
	r.Client = &beforeWrite{Client: c, name: "fox-ports", then: func() {
		pass("fox-ports")
		if err := c.Get(t.Context(), optest.Key("fox-ports"), &first); err != nil {
			t.Fatal(err)
		}
	}}
	pass("fox")
	var now corev1.Service
	if err := c.Get(t.Context(), optest.Key("fox-ports"), &now); err != nil {
		t.Fatal(err)
	}
	if owner := metav1.GetControllerOf(&now); owner == nil || owner.Name != metav1.GetControllerOf(&first).Name || len(now.Spec.Ports) != len(first.Spec.Ports) {
		t.Errorf("fox took the Service of %s: owner %v, ports %+v", metav1.GetControllerOf(&first).Name, owner, now.Spec.Ports)
	}
}

// Every server has all its policies, also one named like another's policy.
func TestServersNeverShareAPolicy(t *testing.T) {
	c := optest.NewCluster(t, indexes)
	c.Fixtures("policies", false)
	r := &Reconciler{Client: c, APIReader: c, OperatorNamespace: optest.OperatorNamespace, Agents: optest.Keyring,
		Events: &events.FakeRecorder{}, Network: optest.Network}
	names := []string{"fox", "fox-jobs", "fox-files"}
	for _, n := range names {
		c.MustCreate(optest.NewServer(n, "policies"))
	}
	for range 3 {
		for _, n := range names {
			if _, err := r.Reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key(n)}); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, n := range names {
		srv := c.Server(n)
		var list networkingv1.NetworkPolicyList
		if err := c.List(t.Context(), &list, client.InNamespace("games")); err != nil {
			t.Fatal(err)
		}
		components := map[string]int{}
		for i := range list.Items {
			if p := &list.Items[i]; metav1.IsControlledBy(p, srv) {
				if p.Spec.PodSelector.MatchLabels[v1alpha1.LabelServerUID] != string(srv.UID) {
					t.Errorf("policy %s of %s selects the Pods of another server: %v", p.Name, n, p.Spec.PodSelector.MatchLabels)
				}
				components[p.Labels[kube.LabelComponent]]++
			}
		}
		if len(components) != 3 {
			t.Errorf("%s has policies for %v, want server, job and files", n, components)
		}
	}
}

// A start whose token Secret was deleted just before gets it again without
// waiting for an event, which a failed mount need not bring.
func TestStartRepairsADeletedToken(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := optest.NewCluster(t, indexes)
		c.Fixtures("token", false)
		srv := optest.NewServer("token", "token")
		srv.Spec.RunStrategy = v1alpha1.RunStopped
		c.MustCreate(srv)
		r := &Reconciler{Client: c, APIReader: c, OperatorNamespace: optest.OperatorNamespace, Agents: optest.Keyring,
			Events: &events.FakeRecorder{}, Network: optest.Network}
		pass := func() reconcile.Result {
			t.Helper()
			res, err := r.Reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key("token")})
			if err != nil {
				t.Fatal(err)
			}
			return res
		}
		remove := func() {
			t.Helper()
			if err := c.Delete(t.Context(), &corev1.Secret{Namespace: "games", Name: "token-agent"}); err != nil {
				t.Fatal(err)
			}
		}
		exists := func() bool { return c.Exists(optest.Key("token-agent"), &corev1.Secret{}) }
		for range 3 {
			pass()
		}
		remove()
		optest.Edit(c, c.Server("token"), func(s *v1alpha1.MinecraftServer) { s.Spec.RunStrategy = v1alpha1.RunAlways })
		res := pass()
		if !exists() {
			t.Error("the start did not apply the token")
		}
		// Deleted again while the Pod waits for its volumes: only the
		// scheduled pass can notice.
		for range 3 {
			res = pass()
		}
		c.MustCreate(&corev1.Pod{Name: "token-0", Namespace: "games", Labels: c.StatefulSet("token").Spec.Template.Labels,
			Annotations: c.StatefulSet("token").Spec.Template.Annotations, Spec: c.StatefulSet("token").Spec.Template.Spec})
		res = pass()
		if exists() {
			remove()
		}
		for waited := time.Duration(0); !exists(); waited += res.RequeueAfter {
			if res.RequeueAfter == 0 || waited > time.Minute {
				t.Fatalf("the Pod waits for a token nobody applies: next pass %s, waited %s", res.RequeueAfter, waited)
			}
			time.Sleep(res.RequeueAfter)
			res = pass()
		}
	})
}

// Two workers copy the CA bundle into one namespace while it is rotated. The
// copy ends as the newer one.
func TestRotatedCopyIsNeverReverted(t *testing.T) {
	for _, tt := range []struct {
		name   string
		source client.Object
		rotate func(client.Object)
		copy   func(ctx context.Context, r *Reconciler, srv *v1alpha1.MinecraftServer, cat *v1alpha1.MinecraftRuntimeCatalog) (string, error)
		got    func(t *testing.T, c client.Reader, name string) string
	}{
		{"the CA bundle", &corev1.ConfigMap{Namespace: optest.OperatorNamespace, Name: "source", Data: map[string]string{"ca.crt": "old"}},
			func(o client.Object) { o.(*corev1.ConfigMap).Data["ca.crt"] = "new" },
			func(ctx context.Context, r *Reconciler, srv *v1alpha1.MinecraftServer, _ *v1alpha1.MinecraftRuntimeCatalog) (string, error) {
				return r.ensureCABundle(ctx, srv)
			},
			func(t *testing.T, c client.Reader, name string) string {
				var cm corev1.ConfigMap
				if err := c.Get(t.Context(), optest.Key(name), &cm); err != nil {
					t.Fatal(err)
				}
				return cm.Data["ca.crt"]
			}},
		{"the pull secret", &corev1.Secret{Namespace: optest.OperatorNamespace, Name: "source", Type: corev1.SecretTypeDockerConfigJson,
			Data: map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{"v":"old"}`)}},
			func(o client.Object) { o.(*corev1.Secret).Data[corev1.DockerConfigJsonKey] = []byte("new") },
			func(ctx context.Context, r *Reconciler, srv *v1alpha1.MinecraftServer, cat *v1alpha1.MinecraftRuntimeCatalog) (string, error) {
				return r.ensurePullSecret(ctx, srv, cat)
			},
			func(t *testing.T, c client.Reader, name string) string {
				var s corev1.Secret
				if err := c.Get(t.Context(), optest.Key(name), &s); err != nil {
					t.Fatal(err)
				}
				return string(s.Data[corev1.DockerConfigJsonKey])
			}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := optest.NewCluster(t, indexes)
				c.MustCreate(tt.source)
				cat := &v1alpha1.MinecraftRuntimeCatalog{Name: "cat", Spec: v1alpha1.MinecraftRuntimeCatalogSpec{
					ImagePullSecretRef: &v1alpha1.OperatorSecretReference{Name: "source"}}}
				c.MustCreate(cat)
				a, b := optest.NewServer("a", "x"), optest.NewServer("b", "x")
				a.UID, b.UID = "a", "b"
				done := make(chan error, 1)
				r := &Reconciler{Client: c, OperatorNamespace: optest.OperatorNamespace, CABundle: "source"}
				r.APIReader = &afterRead{Reader: c, name: "source", then: func() {
					src := tt.source.DeepCopyObject().(client.Object)
					if err := c.Get(t.Context(), client.ObjectKeyFromObject(src), src); err != nil {
						t.Error(err)
					}
					tt.rotate(src)
					if err := c.Update(t.Context(), src); err != nil {
						t.Error(err)
					}
					go func() { _, err := tt.copy(t.Context(), r, b, cat); done <- err }()
					synctest.Wait() // the other worker copied, or waits its turn
				}}
				name, err := tt.copy(t.Context(), r, a, cat)
				if err != nil {
					t.Fatal(err)
				}
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				if got := tt.got(t, c, name); got != "new" {
					t.Errorf("the copy is %q after the rotation", got)
				}
			})
		})
	}
}
