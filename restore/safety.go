package restore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/kube"
	"github.com/qumine/operator/queue"
	"github.com/qumine/operator/workload"
)

var errNotSafetyBackup = errors.New("not the safety backup of this restore")

// awaitSafetyBackup takes the restore's safety backup and records it. done
// ends the pass until it completed.
func (r *Reconciler) awaitSafetyBackup(ctx context.Context, rs *v1alpha1.MinecraftRestore, srv *v1alpha1.MinecraftServer) (res ctrl.Result, done bool, err error) {
	sb, err := r.safetyBackup(ctx, rs, srv)
	switch {
	case errors.Is(err, errNotSafetyBackup):
		return ctrl.Result{}, true, r.fail(ctx, rs, v1alpha1.RestoreReasonSafetyBackupFailed, err.Error())
	case kube.Refused(err):
		return ctrl.Result{}, true, r.fail(ctx, rs, v1alpha1.RestoreReasonSafetyBackupFailed, "the safety backup could not be created: "+err.Error())
	case err != nil:
		return ctrl.Result{}, true, err
	case sb.Status.Phase == v1alpha1.OperationFailed:
		return ctrl.Result{}, true, r.fail(ctx, rs, v1alpha1.RestoreReasonSafetyBackupFailed, "the safety backup failed")
	case sb.Status.Phase != v1alpha1.OperationCompleted:
		return ctrl.Result{RequeueAfter: 5 * time.Second}, true, r.progress(ctx, rs, "SafetyBackup", "taking the safety backup")
	case rs.Status.SafetyBackup == nil:
		rs.Status.SafetyBackup = &v1alpha1.BackupReferenceStatus{Name: v1alpha1.ObjectName(sb.Name), UID: v1alpha1.UID(sb.UID), CompletionTime: sb.Status.CompletionTime}
		return ctrl.Result{RequeueAfter: time.Second}, true, r.Status().Update(ctx, rs)
	}
	return ctrl.Result{}, false, nil
}

// safetyBackup returns the restore's safety backup, creating it. It has no
// owner reference: it must survive the deletion of its restore, which the
// garbage collector would not allow.
func (r *Reconciler) safetyBackup(ctx context.Context, rs *v1alpha1.MinecraftRestore, srv *v1alpha1.MinecraftServer) (*v1alpha1.MinecraftBackup, error) {
	b := &v1alpha1.MinecraftBackup{}
	key := types.NamespacedName{Namespace: rs.Namespace, Name: queue.SafetyBackupName(rs)}
	found, err := kube.Get(ctx, r.Client, key, b)
	if err != nil {
		return nil, err
	}
	if found {
		if !queue.IsSafetyBackup(b, rs) {
			return nil, fmt.Errorf("%w: MinecraftBackup %s belongs to something else", errNotSafetyBackup, key.Name)
		}
		return b, nil
	}
	b = &v1alpha1.MinecraftBackup{
		Name: key.Name, Namespace: key.Namespace,
		Labels:      workload.Selector(srv),
		Annotations: map[string]string{queue.AnnotationSafetyBackupOf: string(rs.UID)},
		Spec:        v1alpha1.MinecraftBackupSpec{ServerName: v1alpha1.ServerName(srv.Name), ServerUID: v1alpha1.UID(srv.UID), Trigger: v1alpha1.BackupBeforeRestore},
	}
	return b, r.Create(ctx, b)
}

// cancelSafetyBackup deletes the safety backup of a restore that ended
// without it, unless it started: as a BeforeRestore backup it would wait at
// the head of the server's queue for a stop that no longer comes. A running
// one finishes (its capture holds the server stopped); a finished one stays.
func (r *Reconciler) cancelSafetyBackup(ctx context.Context, rs *v1alpha1.MinecraftRestore) error {
	b := &v1alpha1.MinecraftBackup{}
	found, err := kube.Get(ctx, r.Client, types.NamespacedName{Namespace: rs.Namespace, Name: queue.SafetyBackupName(rs)}, b)
	if err != nil || !found || !queue.IsSafetyBackup(b, rs) || !b.DeletionTimestamp.IsZero() ||
		b.Status.Phase == v1alpha1.OperationRunning || queue.Done(b.Status.Phase) {
		return err
	}
	// The resourceVersion keeps a backup that started meanwhile.
	return client.IgnoreNotFound(r.Delete(ctx, b, client.Preconditions{UID: &b.UID, ResourceVersion: &b.ResourceVersion}))
}
