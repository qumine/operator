package server

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/priorityqueue"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	gatewayv1alpha1 "github.com/qumine/operator/api/gateway/v1alpha1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/kube"
	"github.com/qumine/operator/resolve"
	"github.com/qumine/operator/serverclass"
	"github.com/qumine/operator/workload"
)

func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	r.poller = newPoller(r.AgentClient, r.tickUsage)
	if err := mgr.Add(r.poller); err != nil {
		return err
	}
	if r.Workers <= 0 {
		r.Workers = DefaultWorkers
	}
	byServerName := handler.EnqueueRequestsFromMapFunc(serverOfOperation)
	byServerLabel := handler.EnqueueRequestsFromMapFunc(serverOfLabels)
	controller := ctrl.NewControllerManagedBy(mgr)
	if err := r.watchGateway(mgr, controller); err != nil {
		return err
	}
	return controller.
		For(&v1alpha1.MinecraftServer{}).
		// Beside For, which enqueues every change: this only raises the
		// priority of what someone waits for.
		Watches(&v1alpha1.MinecraftServer{}, r.urgent(serverRequested)).
		Owns(&appsv1.StatefulSet{}).
		Owns(&batchv1.Job{}).
		Owns(&corev1.ConfigMap{}).
		Owns(&corev1.Service{}).
		Owns(&networkingv1.NetworkPolicy{}).
		Watches(&corev1.Pod{}, byServerLabel, builder.WithPredicates(predicate.Funcs{UpdateFunc: podChanged})).
		Watches(&corev1.PersistentVolumeClaim{}, byServerLabel).
		Watches(&v1alpha1.MinecraftBackup{}, byServerName).
		Watches(&v1alpha1.MinecraftRestore{}, byServerName).
		Watches(&v1alpha1.MinecraftServerClass{}, handler.EnqueueRequestsFromMapFunc(r.serversOfClass),
			builder.WithPredicates(predicate.Funcs{UpdateFunc: classChanged})).
		Watches(&v1alpha1.MinecraftRuntimeCatalog{}, handler.EnqueueRequestsFromMapFunc(r.serversOfCatalog)).
		WatchesRawSource(source.Channel(r.poller.changed, &handler.EnqueueRequestForObject{})).
		Named("minecraftserver").
		WithOptions(r.options()).
		Complete(r)
}

// options: a pass mostly waits for the API server. The queue never hands one
// server to two workers. What servers share is locked (memory, poller, copies)
// or never taken from its owner (createOwned, ensurePolicy).
func (r *Reconciler) options() ctrlcontroller.Options {
	o := ctrlcontroller.Options{MaxConcurrentReconciles: r.Workers}
	if !r.oneByOne() {
		o.NewQueue = func(name string, limiter workqueue.TypedRateLimiter[reconcile.Request]) workqueue.TypedRateLimitingInterface[reconcile.Request] {
			return newFairQueue(name, limiter, cmp.Or(r.Pace, NewPace(r.Workers)))
		}
	}
	return o
}

// oneByOne is the way back to how the operator worked before it had several
// workers: servers one after the other, in the order the queue has them, and
// a pass that applies the agent's token each time and never waits for its own
// last status write.
func (r *Reconciler) oneByOne() bool { return r.Workers == 1 }

// DefaultWorkers is how many servers are reconciled at once by default. A pass
// keeps an API server with a single CPU core busy for a good part of its time.
const DefaultWorkers = 4

const (
	// urgentPriority puts a request someone waits for before the passes that
	// follow up on Pods, status or a class, which have priority 0. Without it
	// a sleeping server queues last: the queue keeps the place of a server
	// that has a later pass scheduled, which only running ones do.
	urgentPriority = 10
	// urgentRepeats is how often in a row the next pass of a request, after a
	// conflict or a step of a drain, keeps its priority.
	urgentRepeats = 3
)

// urgent enqueues the server of the same name first when requested reports
// that the update asks something of it.
func (r *Reconciler) urgent(requested func(old, next client.Object) bool) handler.EventHandler {
	return handler.Funcs{CreateFunc: func(_ context.Context, e event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
		// A new server has nothing to gather (fairQueue).
		if pq, ok := q.(priorityqueue.PriorityQueue[reconcile.Request]); ok && !r.oneByOne() && !e.IsInInitialList {
			if _, server := e.Object.(*v1alpha1.MinecraftServer); server {
				pq.AddWithOpts(priorityqueue.AddOpts{Priority: new(0)}, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(e.Object)})
			}
		}
	}, UpdateFunc: func(_ context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
		if r.oneByOne() || !requested(e.ObjectOld, e.ObjectNew) {
			return
		}
		name := e.ObjectNew.GetName()
		if _, route := e.ObjectNew.(*gatewayv1alpha1.MinecraftRoute); route {
			name = e.ObjectNew.GetLabels()[v1alpha1.LabelServerName]
		}
		req := reconcile.Request{Namespace: e.ObjectNew.GetNamespace(), Name: name}
		if pq, ok := q.(priorityqueue.PriorityQueue[reconcile.Request]); ok {
			pq.AddWithOpts(priorityqueue.AddOpts{Priority: new(urgentPriority)}, req)
		} else {
			q.Add(req)
		}
	}}
}

// serverRequested reports a changed spec (a start, stop, sleep or restart
// among others) or a deletion.
func serverRequested(old, next client.Object) bool {
	return old.GetGeneration() != next.GetGeneration() || old.GetDeletionTimestamp().IsZero() && !next.GetDeletionTimestamp().IsZero()
}

// joinCounted reports a join that may wake the route's server.
func joinCounted(old, next client.Object) bool {
	return next.(*gatewayv1alpha1.MinecraftRoute).Status.WakeRequests > old.(*gatewayv1alpha1.MinecraftRoute).Status.WakeRequests
}

// watchGateway watches routes and Gateways where their APIs are installed,
// and otherwise records why routes are unavailable.
func (r *Reconciler) watchGateway(mgr ctrl.Manager, controller *builder.Builder) error {
	if r.DisableGateway {
		r.gatewayProblem = "gateway integration is disabled. Enable it on the operator or choose a class with Service exposure"
		return nil
	}
	route := gatewayv1alpha1.SchemeGroupVersion.WithKind("MinecraftRoute")
	if _, err := mgr.GetRESTMapper().RESTMapping(route.GroupKind(), route.Version); meta.IsNoMatchError(err) {
		r.gatewayProblem = "MinecraftRoute is missing. Install QuMine Gateway and restart the operator"
		ctrl.Log.Info("MinecraftRoute not installed, running without gateway integration")
		return nil
	} else if err != nil {
		return fmt.Errorf("discovering MinecraftRoute: %w", err)
	}
	controller.Owns(&gatewayv1alpha1.MinecraftRoute{}).
		Watches(&gatewayv1alpha1.MinecraftRoute{}, r.urgent(joinCounted))
	gateway := schema.GroupVersion(gwapiv1.GroupVersion).WithKind("Gateway")
	if _, err := mgr.GetRESTMapper().RESTMapping(gateway.GroupKind(), gateway.Version); meta.IsNoMatchError(err) {
		return nil
	} else if err != nil {
		return fmt.Errorf("discovering Gateway: %w", err)
	}
	controller.Watches(&gwapiv1.Gateway{}, handler.EnqueueRequestsFromMapFunc(r.serversOfGateway), builder.WithPredicates(predicate.GenerationChangedPredicate{}))
	return nil
}

// serverOfOperation maps a backup or restore to the server its spec names;
// whoever creates one need not set labels.
func serverOfOperation(_ context.Context, o client.Object) []reconcile.Request {
	var name string
	switch op := o.(type) {
	case *v1alpha1.MinecraftBackup:
		name = string(op.Spec.ServerName)
	case *v1alpha1.MinecraftRestore:
		name = string(op.Spec.ServerName)
	}
	if name == "" {
		return nil
	}
	return []reconcile.Request{{Namespace: o.GetNamespace(), Name: name}}
}

func serverOfLabels(_ context.Context, o client.Object) []reconcile.Request {
	labels := o.GetLabels()
	// Job and operation watches already report progress. Only game
	// and file manager Pods contribute directly to server state.
	if _, pod := o.(*corev1.Pod); pod && labels[kube.LabelComponent] == "job" {
		return nil
	}
	name := cmp.Or(labels[v1alpha1.LabelServerName], labels[kube.LabelJobServer])
	if name == "" {
		return nil
	}
	return []reconcile.Request{{Namespace: o.GetNamespace(), Name: name}}
}

// A files Pod's idle timer is armed on creation. Extending its deadline
// needs no reconcile: the reaper reads the latest timestamp when it fires.
func podChanged(e event.UpdateEvent) bool {
	old, next := e.ObjectOld, e.ObjectNew
	if next.GetLabels()[kube.LabelComponent] != "files" || old.GetUID() != next.GetUID() ||
		old.GetResourceVersion() == next.GetResourceVersion() || !old.GetDeletionTimestamp().Equal(next.GetDeletionTimestamp()) ||
		!maps.Equal(old.GetLabels(), next.GetLabels()) {
		return true
	}
	before, err := time.Parse(time.RFC3339, old.GetAnnotations()[workload.AnnotationLastUsed])
	if err != nil {
		before = old.GetCreationTimestamp().Time
	}
	after, err := time.Parse(time.RFC3339, next.GetAnnotations()[workload.AnnotationLastUsed])
	return err != nil || !after.After(before)
}

// Class readiness is informational. Only the spec and the default-class
// annotation affect servers. Keep resyncs and replacements.
func classChanged(e event.UpdateEvent) bool {
	prev, next := e.ObjectOld, e.ObjectNew
	return prev.GetResourceVersion() == next.GetResourceVersion() ||
		prev.GetUID() != next.GetUID() || prev.GetGeneration() != next.GetGeneration() ||
		prev.GetAnnotations()[v1alpha1.AnnotationDefaultClass] != next.GetAnnotations()[v1alpha1.AnnotationDefaultClass]
}

// The mapper receives both old and new classes. Removing the default
// annotation must wake servers that depended on the old default.
func (r *Reconciler) serversOfClass(ctx context.Context, o client.Object) []reconcile.Request {
	class := o.(*v1alpha1.MinecraftServerClass)
	return r.serversByClass(ctx, []v1alpha1.MinecraftServerClass{*class})
}

func (r *Reconciler) serversOfGateway(ctx context.Context, o client.Object) []reconcile.Request {
	var classes v1alpha1.MinecraftServerClassList
	if err := r.List(ctx, &classes); err != nil {
		logf.FromContext(ctx).Error(err, "listing classes for Gateway")
		return nil
	}
	key := client.ObjectKeyFromObject(o)
	matches := slices.DeleteFunc(classes.Items, func(c v1alpha1.MinecraftServerClass) bool {
		gw := resolve.Gateway(&c)
		return gw == nil || gatewayKey(&gw.ParentRef) != key && gatewayKey(gw.BedrockParentRef) != key
	})
	return r.serversByClass(ctx, matches)
}

func (r *Reconciler) serversOfCatalog(ctx context.Context, o client.Object) []reconcile.Request {
	var classes v1alpha1.MinecraftServerClassList
	if err := r.List(ctx, &classes, client.MatchingFields{serverclass.CatalogIndex: o.GetName()}, client.UnsafeDisableDeepCopy); err != nil {
		logf.FromContext(ctx).Error(err, "listing classes of catalog", "catalog", o.GetName())
		return nil
	}
	return r.serversByClass(ctx, classes.Items)
}

func (r *Reconciler) serversByClass(ctx context.Context, classes []v1alpha1.MinecraftServerClass) []reconcile.Request {
	var reqs []reconcile.Request
	enqueue := func(name string) {
		var list v1alpha1.MinecraftServerList
		// The watch mappings read names only. Never mutate informer objects.
		if err := r.List(ctx, &list, client.MatchingFields{classNameIndex: name}, client.UnsafeDisableDeepCopy); err != nil {
			logf.FromContext(ctx).Error(err, "listing servers of class", "class", name)
			return
		}
		for i := range list.Items {
			s := &list.Items[i]
			reqs = append(reqs, reconcile.Request{Namespace: s.Namespace, Name: s.Name})
		}
	}
	includeDefault := false
	for i := range classes {
		enqueue(classes[i].Name)
		includeDefault = includeDefault || serverclass.IsDefault(&classes[i])
	}
	if includeDefault {
		enqueue("")
	}
	return reqs
}

const classNameIndex = "spec.className"

var Indexes = []kube.Index{
	workload.ComponentIndex(&corev1.PersistentVolumeClaim{}, "data"),
	workload.ComponentIndex(&corev1.ConfigMap{}, "config"),
	{Object: &batchv1.Job{}, Field: workload.ServerUIDIndex, Extract: checkServerUID},
	{Object: &v1alpha1.MinecraftServer{}, Field: classNameIndex, Extract: func(o client.Object) []string {
		return []string{string(o.(*v1alpha1.MinecraftServer).Spec.ClassName)}
	}},
}
