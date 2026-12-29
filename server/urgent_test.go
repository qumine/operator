package server

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/priorityqueue"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	gatewayv1alpha1 "github.com/qumine/operator/api/gateway/v1alpha1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/kube"
	"github.com/qumine/operator/optest"
	"github.com/qumine/operator/workload"
)

// A sleeping server has no later pass scheduled, so without a priority its
// wake would wait behind every server that changes at the moment.
func TestRequestsGoFirst(t *testing.T) {
	now := metav1.Now()
	srv := func(change func(*v1alpha1.MinecraftServer)) client.Object {
		s := optest.Server()
		s.Generation = 1
		change(s)
		return s
	}
	route := func(wakes, reports int64) client.Object {
		r := &gatewayv1alpha1.MinecraftRoute{ObjectMeta: workload.ObjectMeta(optest.Server(), "srv", "route", true)}
		r.Status.WakeRequests, r.Status.Activity = wakes, &gatewayv1alpha1.RouteActivity{ReportSequence: reports}
		return r
	}
	same := srv(func(*v1alpha1.MinecraftServer) {})
	for _, tt := range []struct {
		name      string
		old, next client.Object
		first     bool
	}{
		{"a changed spec", same, srv(func(s *v1alpha1.MinecraftServer) { s.Generation = 2 }), true},
		{"a deletion", same, srv(func(s *v1alpha1.MinecraftServer) { s.DeletionTimestamp = &now }), true},
		{"the operator's own status", same, srv(func(s *v1alpha1.MinecraftServer) { s.Status.Phase = v1alpha1.ServerRunning }), false},
		{"a join that wakes", route(1, 1), route(2, 1), true},
		{"an activity report", route(1, 1), route(1, 2), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			q := priorityqueue.New[reconcile.Request]("test")
			defer q.ShutDown()
			q.Add(reconcile.Request{Name: "other"})
			requested := serverRequested
			if _, ok := tt.old.(*gatewayv1alpha1.MinecraftRoute); ok {
				requested = joinCounted
			}
			q.Add(reconcile.Request{Namespace: "games", Name: "srv"}) // as For and Owns do
			urgent(requested).Update(t.Context(), event.UpdateEvent{ObjectOld: tt.old, ObjectNew: tt.next}, q)
			got, priority, _ := q.GetWithPriority()
			if (got.Name == "srv") != tt.first || (priority == urgentPriority) != tt.first {
				t.Errorf("first is %s with priority %d", got, priority)
			}
		})
	}
}

// writes counts the applies of Secrets and the status writes.
type writes struct {
	client.Client
	secrets int
}

func (w *writes) Apply(ctx context.Context, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
	if k, ok := obj.(interface{ GetKind() string }); ok && k.GetKind() == "Secret" {
		w.secrets++
	}
	return w.Client.Apply(ctx, obj, opts...)
}

// Nothing tells the operator that the agent's token was deleted, so passes
// repair it, but not each of the many passes of one start.
func TestTokenIsRepairedWithoutAWritePerPass(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := optest.NewCluster(t, indexes)
		w := &writes{Client: c}
		r := &Reconciler{Client: w, APIReader: c, Agents: optest.Keyring, Events: &events.FakeRecorder{}, Network: optest.Network}
		srv := optest.Server()
		secret := func() bool {
			found, err := kube.Get(t.Context(), c, optest.Key("srv-agent"), &corev1.Secret{})
			if err != nil {
				t.Fatal(err)
			}
			return found
		}
		ready := &corev1.Pod{Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}}
		for _, step := range []struct {
			after   time.Duration
			pod     *corev1.Pod
			applies int
		}{{0, nil, 1}, {time.Second, nil, 1}, {tokenRepair, nil, 2}, {time.Minute, ready, 2}, {tokenRepairReady, ready, 3}} {
			time.Sleep(step.after)
			if err := r.ensureToken(t.Context(), srv, step.pod); err != nil {
				t.Fatal(err)
			}
			if w.secrets != step.applies {
				t.Fatalf("%s later: %d applies, want %d", step.after, w.secrets, step.applies)
			}
		}
		if err := c.Delete(t.Context(), &corev1.Secret{Namespace: "games", Name: "srv-agent"}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(tokenRepair)
		if err := r.ensureToken(t.Context(), srv, nil); err != nil || !secret() {
			t.Fatalf("the deleted token was not repaired: %v", err)
		}
	})
}

// staleReader answers with the server as it was before the last write.
type staleReader struct {
	client.Client
	srv *v1alpha1.MinecraftServer
}

func (s *staleReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if srv, ok := obj.(*v1alpha1.MinecraftServer); ok && s.srv != nil {
		s.srv.DeepCopyInto(srv)
		return nil
	}
	return s.Client.Get(ctx, key, obj, opts...)
}

// A pass that reads the server from before the operator's own status write
// sends nothing and looks again.
func TestPassWaitsForItsOwnStatusWrite(t *testing.T) {
	c := optest.NewCluster(t, indexes)
	c.Fixtures("own", false)
	c.MustCreate(optest.NewServer("own", "own"))
	stale := &staleReader{Client: c}
	r := &Reconciler{Client: stale, APIReader: c, OperatorNamespace: optest.OperatorNamespace, Agents: optest.Keyring,
		Events: &events.FakeRecorder{}, Network: optest.Network}
	before := c.Server("own")
	pass := func() reconcile.Result {
		res, err := r.Reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key("own")})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	pass()
	written := c.Server("own")
	if written.ResourceVersion == before.ResourceVersion {
		t.Fatal("the first pass wrote no status")
	}
	stale.srv = before
	if res := pass(); res.RequeueAfter != time.Second {
		t.Errorf("result %+v, want another look in a second", res)
	}
	if got := c.Server("own"); got.ResourceVersion != written.ResourceVersion {
		t.Error("the pass on the stale server wrote")
	}
}
