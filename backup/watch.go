package backup

import (
	"context"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/kube"
	"github.com/qumine/operator/queue"
)

func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	c := mgr.GetClient()
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.MinecraftBackup{}).
		Owns(&batchv1.Job{}).
		Watches(&batchv1.Job{}, enqueueBackupOfJob(c)).
		// A Pod change can unblock a backup waiting for startup or shutdown.
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, o client.Object) []reconcile.Request {
			uid := o.GetLabels()[v1alpha1.LabelServerUID]
			if uid == "" || o.GetLabels()[kube.LabelComponent] != "server" {
				return nil
			}
			return backupsByUID(ctx, c, o.GetNamespace(), unfinishedServerIndex, uid)
		})).
		// A server's deletion bounds the retention of its finished backups,
		// which otherwise wait for no deadline.
		Watches(&v1alpha1.MinecraftServer{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, o client.Object) []reconcile.Request {
			return backupsByUID(ctx, c, o.GetNamespace(), queue.ServerUIDIndex, string(o.GetUID()))
		}), builder.WithPredicates(predicate.Funcs{
			CreateFunc: func(event.CreateEvent) bool { return false },
			UpdateFunc: func(e event.UpdateEvent) bool {
				return e.ObjectOld.GetDeletionTimestamp().IsZero() && !e.ObjectNew.GetDeletionTimestamp().IsZero()
			},
			GenericFunc: func(event.GenericEvent) bool { return false },
		})).
		Named("minecraftbackup").
		// Workers wait on agents and stores; each backup is reconciled by
		// one at a time, and each server serves one operation (queue.Admit).
		WithOptions(ctrlcontroller.Options{MaxConcurrentReconciles: 4}).
		Complete(r)
}

// backupsByUID are requests for the backups index lists under uid, in every
// namespace when namespace is empty.
func backupsByUID(ctx context.Context, c client.Reader, namespace, index, uid string) []reconcile.Request {
	var list v1alpha1.MinecraftBackupList
	if c.List(ctx, &list, client.InNamespace(namespace), client.MatchingFields{index: uid}, client.UnsafeDisableDeepCopy) != nil {
		return nil
	}
	reqs := make([]reconcile.Request, 0, len(list.Items))
	for i := range list.Items {
		b := &list.Items[i]
		reqs = append(reqs, reconcile.Request{Namespace: b.Namespace, Name: b.Name})
	}
	return reqs
}

// UIDIndex lets verification Jobs in the operator namespace find their
// backup without a cross-namespace owner reference.
const UIDIndex = "metadata.uid"

// Pod events can unblock pending work but cannot change retained history.
// Server deletion still needs the full queue.ServerUIDIndex for expiration.
const unfinishedServerIndex = "unfinished.serverUID"

var Indexes = []kube.Index{
	{Object: &v1alpha1.MinecraftBackup{}, Field: unfinishedServerIndex, Extract: func(o client.Object) []string {
		b := o.(*v1alpha1.MinecraftBackup)
		if b.Spec.ServerUID == "" || queue.Done(b.Status.Phase) {
			return nil
		}
		return []string{string(b.Spec.ServerUID)}
	}},
	{Object: &v1alpha1.MinecraftBackup{}, Field: UIDIndex, Extract: func(o client.Object) []string { return []string{string(o.GetUID())} }},
}

// enqueueBackupOfJob maps a Job to its backup by label: verification Jobs
// live in another namespace and have no owner reference.
func enqueueBackupOfJob(c client.Client) handler.EventHandler {
	return handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, o client.Object) []reconcile.Request {
		uid := o.GetLabels()[kube.LabelOperation]
		if uid == "" || o.GetLabels()[kube.LabelComponent] != "verify" {
			return nil
		}
		return backupsByUID(ctx, c, "", UIDIndex, uid)
	})
}
