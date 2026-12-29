package server

import (
	"context"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/workqueue"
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

// However much urgent work arrives, other work gets its turn.
func TestUrgentWorkLeavesAShare(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const workers, urgents = 4, 64
		q := newFairQueue("fair", workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](time.Millisecond, time.Second), &Pace{max: workers, limit: workers})
		var working sync.WaitGroup
		defer working.Wait()
		defer q.ShutDown()
		request := func(i int) reconcile.Request { return reconcile.Request{Namespace: "urgent", Name: strconv.Itoa(i)} }
		for i := range urgents {
			q.AddWithOpts(priorityqueue.AddOpts{Priority: new(urgentPriority)}, request(i))
		}
		const others = 8
		for i := range others {
			q.Add(reconcile.Request{Name: strconv.Itoa(i)})
		}
		q.AddAfter(reconcile.Request{Name: "scheduled"}, 2*time.Second)
		q.AddRateLimited(reconcile.Request{Name: "retried"})
		start := time.Now()
		served := make(chan string)
		for range workers {
			working.Go(func() {
				for {
					item, _, shutdown := q.GetWithPriority()
					if shutdown {
						return
					}
					time.Sleep(150 * time.Millisecond)
					if item.Namespace == "urgent" { // asked for again and again
						q.AddWithOpts(priorityqueue.AddOpts{Priority: new(urgentPriority)}, item)
					} else {
						served <- item.Name
					}
					q.Done(item)
				}
			})
		}
		for range others + 2 {
			select {
			case <-served:
			case <-time.After(time.Minute):
				t.Fatal("other work waits for good")
			}
		}
		// 64 urgent servers at 4 workers take 2.4 seconds a round.
		if took := time.Since(start); took > 45*time.Second {
			t.Errorf("other work took %s", took)
		}
	})
}

// Also with one server at a time and 20 that are asked for again and again, 40
// others wait a minute or so, not many.
func TestOtherWorkGetsEveryThirdTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newFairQueue("turns", workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](time.Millisecond, time.Second), &Pace{max: 1, limit: 1})
		defer q.ShutDown()
		ask := func(i int) {
			q.AddWithOpts(priorityqueue.AddOpts{Priority: new(urgentPriority)}, reconcile.Request{Namespace: "urgent", Name: strconv.Itoa(i)})
		}
		for i := range 40 {
			q.Add(reconcile.Request{Name: strconv.Itoa(i)})
		}
		for i := range 20 {
			ask(i)
		}
		start, others, inARow := time.Now(), 0, 0
		for others < 40 {
			item, _, _ := q.GetWithPriority()
			time.Sleep(500 * time.Millisecond)
			q.Done(item)
			if item.Namespace != "urgent" {
				others++
				if inARow++; inARow > 1 {
					t.Fatal("an urgent request waited for two others in a row")
				}
				continue
			}
			inARow = 0
			i, _ := strconv.Atoi(item.Name)
			ask(i)
			if waited := time.Since(start); waited > 90*time.Second {
				t.Fatalf("only %d of 40 others had a turn after %s", others, waited)
			}
		}
	})
}

// Events that follow each other cost one pass, and a request none of the wait.
func TestFollowUpsGather(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newFairQueue("gather", workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](time.Millisecond, time.Second), &Pace{max: 2, limit: 2})
		defer q.ShutDown()
		start, server := time.Now(), reconcile.Request{Name: "server"}
		go func() {
			for range 5 {
				q.Add(server)
				time.Sleep(50 * time.Millisecond)
			}
		}()
		got, _, _ := q.GetWithPriority()
		if waited := time.Since(start); got != server || waited != gather {
			t.Errorf("got %v after %s, want it after %s", got, waited, gather)
		}
		q.Done(got)
		if n := q.Len(); n != 0 {
			t.Errorf("%d passes left of 5 events", n)
		}
		q.Add(server)
		at := time.Now()
		q.AddWithOpts(priorityqueue.AddOpts{Priority: new(urgentPriority)}, server)
		if _, _, _ = q.GetWithPriority(); time.Since(at) != 0 {
			t.Errorf("a request waited %s", time.Since(at))
		}
	})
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

// A pass that keeps scheduling another is urgent only for the first few.
func TestUrgencyEndsWithRepeats(t *testing.T) {
	c := optest.NewCluster(t, indexes)
	c.Fixtures("repeats", false)
	srv := optest.NewServer("repeats", "repeats")
	c.MustCreate(srv)
	stale := &staleReader{Client: c}
	r := &Reconciler{Client: stale, APIReader: c, OperatorNamespace: optest.OperatorNamespace, Agents: optest.Keyring,
		Events: &events.FakeRecorder{}, Network: optest.Network}
	before := c.Server("repeats")
	keeps := 0
	for i := range 10 {
		res, err := r.Reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key("repeats")})
		if err != nil {
			t.Fatal(err)
		}
		if res.RequeueAfter > 0 && res.Priority == nil {
			keeps++
		}
		if i == 0 {
			stale.srv = before // from here every pass waits for the last write
		}
	}
	if keeps > urgentRepeats {
		t.Errorf("%d passes in a row kept their priority, want at most %d", keeps, urgentRepeats)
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
