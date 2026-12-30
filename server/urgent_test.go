package server

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	appsv1 "k8s.io/api/apps/v1"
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
			(&Reconciler{Workers: 2}).urgent(requested).Update(t.Context(), event.UpdateEvent{ObjectOld: tt.old, ObjectNew: tt.next}, q)
			got, priority, _ := q.GetWithPriority()
			if (got.Name == "srv") != tt.first || (priority == urgentPriority) != tt.first {
				t.Errorf("first is %s with priority %d", got, priority)
			}
		})
	}
}

// Kubernetes reports a Pod's progress in the StatefulSet's status. That is no
// reason to apply the StatefulSet again, but an edit of it is.
func TestStatefulSetStatusCausesNoApply(t *testing.T) {
	c := optest.NewCluster(t, indexes)
	c.Fixtures("progress", false)
	w := &writes{Client: c}
	r := &Reconciler{Client: w, APIReader: c, OperatorNamespace: optest.OperatorNamespace, Agents: optest.Keyring,
		Events: &events.FakeRecorder{}, Network: optest.Network}
	c.MustCreate(optest.NewServer("progress", "progress"))
	passes := func(n int) {
		t.Helper()
		for range n {
			if _, err := r.Reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key("progress")}); err != nil {
				t.Fatal(err)
			}
		}
	}
	passes(4)
	w.statefulSets = 0
	sts := c.StatefulSet("progress")
	sts.Status.UpdateRevision = "progress-1"
	if err := c.Status().Update(t.Context(), sts); err != nil {
		t.Fatal(err)
	}
	passes(1)
	if w.statefulSets != 0 {
		t.Errorf("%d applies after a change of the status", w.statefulSets)
	}
	for what, edit := range map[string]func(*appsv1.StatefulSet){
		"a run annotation": func(s *appsv1.StatefulSet) { delete(s.Annotations, AnnotationAppliedGeneration) },
		"the replicas":     func(s *appsv1.StatefulSet) { s.Spec.Replicas = new(int32) },
		"a label":          func(s *appsv1.StatefulSet) { s.Labels[v1alpha1.LabelServerName] = "other" },
	} {
		optest.Edit(c, c.StatefulSet("progress"), edit)
		passes(2)
		got := c.StatefulSet("progress")
		if got.Annotations[AnnotationAppliedGeneration] == "" || *got.Spec.Replicas != 1 || got.Labels[v1alpha1.LabelServerName] != "progress" {
			t.Errorf("an edit of %s was not repaired: %v, %d replicas, %v", what, got.Annotations, *got.Spec.Replicas, got.Labels)
		}
	}
}

// A request keeps its priority until a pass took it, also when that lost a race
// for the server. What such a pass schedules is ordinary work.
func TestPriorityEndsWithTheRequest(t *testing.T) {
	c := optest.NewCluster(t, indexes)
	c.Fixtures("priority", false)
	c.MustCreate(optest.NewServer("priority", "priority"))
	before := c.Server("priority")
	pass := func(read client.Client, workers int) reconcile.Result {
		t.Helper()
		r := &Reconciler{Client: read, APIReader: c, OperatorNamespace: optest.OperatorNamespace, Agents: optest.Keyring,
			Events: &events.FakeRecorder{}, Network: optest.Network, Workers: workers}
		res, err := r.Reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key("priority")})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	if res := pass(c, 2); res.Priority == nil || *res.Priority != 0 {
		t.Errorf("the pass after a request has priority %v, want 0", res.Priority)
	}
	if res := pass(&staleReader{Client: c, srv: before}, 2); res.RequeueAfter == 0 || res.Priority != nil {
		t.Errorf("a conflict led to %+v, want another pass of the same priority", res)
	}
	if res := pass(c, 1); res.Priority != nil {
		t.Errorf("one server at a time, a pass set the priority to %d", *res.Priority)
	}
}

// writes counts the applies of Secrets and StatefulSets.
type writes struct {
	client.Client
	secrets, statefulSets int
}

func (w *writes) Apply(ctx context.Context, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
	if k, ok := obj.(interface{ GetKind() string }); ok {
		switch k.GetKind() {
		case "Secret":
			w.secrets++
		case "StatefulSet":
			w.statefulSets++
		}
	}
	return w.Client.Apply(ctx, obj, opts...)
}

// The many passes of one start do not each apply the token. See
// TestStartRepairsADeletedToken for what must not get lost with that.
func TestTokenIsRepairedWithoutAWritePerPass(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := optest.NewCluster(t, indexes)
		w := &writes{Client: c}
		r := &Reconciler{Client: w, APIReader: c, Agents: optest.Keyring, Events: &events.FakeRecorder{}, Network: optest.Network}
		srv := optest.Server()
		sts := &appsv1.StatefulSet{Spec: appsv1.StatefulSetSpec{Replicas: new(int32(1))}}
		running := &corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{Name: "server",
			State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}}}
		for _, step := range []struct {
			after   time.Duration
			pod     *corev1.Pod
			applies int
			next    time.Duration
		}{{0, nil, 1, tokenRepair}, {time.Second, nil, 1, tokenRepair - time.Second}, {tokenRepair, nil, 2, tokenRepair},
			{time.Minute, running, 2, 0}, {tokenRepairRunning, running, 3, 0}} {
			time.Sleep(step.after)
			p := &pass{srv: srv, obs: &observed{sts: sts, pod: step.pod}, run: runDecision{replicas: 1}}
			if err := r.ensureToken(t.Context(), p); err != nil {
				t.Fatal(err)
			}
			if w.secrets != step.applies || p.run.requeue != step.next {
				t.Fatalf("%s later: %d applies and the next pass after %s, want %d and %s", step.after, w.secrets, p.run.requeue, step.applies, step.next)
			}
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
// sends nothing and looks again. A wake by a join can cause that pass, so it
// keeps its priority.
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
	if res := pass(); res.RequeueAfter != time.Second || res.Priority != nil {
		t.Errorf("result %+v, want another look in a second, as urgent as this one", res)
	}
	if got := c.Server("own"); got.ResourceVersion != written.ResourceVersion {
		t.Error("the pass on the stale server wrote")
	}
}
