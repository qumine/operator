package restore

import (
	"context"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/kube"
	"github.com/qumine/operator/queue"
)

const uidIndex = "metadata.uid"

var Indexes = []kube.Index{
	{Object: &v1alpha1.MinecraftRestore{}, Field: uidIndex, Extract: func(o client.Object) []string { return []string{string(o.GetUID())} }},
}

func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.MinecraftRestore{}).
		Owns(&batchv1.Job{}).
		Watches(&v1alpha1.MinecraftBackup{}, enqueueRestoreOfSafetyBackup(mgr.GetClient())).
		Watches(&corev1.Pod{}, enqueueRestoresOfServerPod(mgr.GetClient())).
		Named("minecraftrestore").
		Complete(r)
}

func enqueueRestoreOfSafetyBackup(c client.Client) handler.EventHandler {
	return handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, o client.Object) []reconcile.Request {
		uid := o.GetAnnotations()[queue.AnnotationSafetyBackupOf]
		if uid == "" {
			return nil
		}
		var list v1alpha1.MinecraftRestoreList
		if c.List(ctx, &list, client.InNamespace(o.GetNamespace()), client.MatchingFields{uidIndex: uid}, client.UnsafeDisableDeepCopy) != nil {
			return nil
		}
		reqs := make([]reconcile.Request, 0, len(list.Items))
		for i := range list.Items {
			rs := &list.Items[i]
			reqs = append(reqs, reconcile.Request{Namespace: rs.Namespace, Name: rs.Name})
		}
		return reqs
	})
}

func enqueueRestoresOfServerPod(c client.Client) handler.EventHandler {
	return handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, o client.Object) []reconcile.Request {
		uid := o.GetLabels()[v1alpha1.LabelServerUID]
		if uid == "" || o.GetLabels()[kube.LabelComponent] != "server" {
			return nil
		}
		var list v1alpha1.MinecraftRestoreList
		if c.List(ctx, &list, client.InNamespace(o.GetNamespace()), client.MatchingFields{queue.ServerUIDIndex: uid}, client.UnsafeDisableDeepCopy) != nil {
			return nil
		}
		var reqs []reconcile.Request
		for i := range list.Items {
			rs := &list.Items[i]
			if !queue.Done(rs.Status.Phase) {
				reqs = append(reqs, reconcile.Request{Namespace: rs.Namespace, Name: rs.Name})
			}
		}
		return reqs
	})
}
