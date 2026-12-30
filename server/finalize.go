package server

import (
	"context"
	"errors"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/kube"
	"github.com/qumine/operator/queue"
	"github.com/qumine/operator/serverclass"
	"github.com/qumine/operator/workload"
)

func (r *Reconciler) finalize(ctx context.Context, srv *v1alpha1.MinecraftServer) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(srv, Finalizer) {
		return ctrl.Result{}, nil
	}
	class, classProblem, err := serverclass.ResolveCached(ctx, r.Client, srv)
	if err != nil {
		return ctrl.Result{}, err
	}
	// Deletion needs only the server's volumes, not which one is active.
	vol, err := workload.CachedVolumes(ctx, r.Client, srv)
	if err != nil && !errors.Is(err, workload.ErrAmbiguousClaim) {
		return ctrl.Result{}, err
	}

	// Stop the server first: the final backup is captured from the stopped
	// volume.
	if vol.StatefulSet != nil && ptr.Deref(vol.StatefulSet.Spec.Replicas, 0) != 0 {
		if err := r.scaleToZero(ctx, vol.StatefulSet); err != nil {
			return ctrl.Result{}, err
		}
	}
	if _, _, err := r.reapFilesPod(ctx, srv, true); err != nil {
		return ctrl.Result{}, err
	}

	wantsFinal := srv.Spec.Backups == nil || srv.Spec.Backups.FinalBackup == nil || *srv.Spec.Backups.FinalBackup
	// Any initialized volume counts: a StatefulSet lost to a foreground
	// cascade no longer names the restored one.
	if wantsFinal && vol.AnyInitialized() {
		terminating, err := kube.NamespaceTerminating(ctx, r.Client, srv.Namespace)
		if err != nil {
			return ctrl.Result{}, err
		}
		switch {
		case class == nil && !terminating:
			// Whether the class backs up is unknown: it may come back.
			r.Events.Eventf(srv, nil, corev1.EventTypeWarning, "FinalBackupBlocked", "Delete",
				"%s, so the final backup cannot be taken; the server keeps its volume until the class exists or spec.backups.finalBackup is false", classProblem)
			return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
		case class != nil && class.Spec.Backups != nil:
			// The backup waits for the policy itself, if it needs a Job.
			unprotected := r.keepJobPolicy(ctx, srv)
			done, err := r.finalBackup(ctx, srv)
			if err != nil {
				return ctrl.Result{}, err
			}
			if !done && unprotected != nil {
				if !apierrors.IsConflict(unprotected) {
					r.Events.Eventf(srv, nil, corev1.EventTypeWarning, "FinalBackupBlocked", "Delete",
						"the NetworkPolicy for the final backup's Job can't be applied: %v; the server keeps its volume until it can be, or until spec.backups.finalBackup is false", unprotected)
				}
				return ctrl.Result{}, unprotected
			}
			if !done {
				return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
			}
		}
	}

	// A restore may have left the active volume under another name.
	for i := range vol.PVCs {
		p := &vol.PVCs[i]
		if err := r.Delete(ctx, p, client.Preconditions{UID: &p.UID}); client.IgnoreNotFound(err) != nil {
			return ctrl.Result{}, err
		}
	}
	if err := r.dropJobPolicy(ctx, srv); err != nil {
		return ctrl.Result{}, err
	}
	r.mem.forget(srv.UID)
	return ctrl.Result{}, kube.SetFinalizer(ctx, r.Client, srv, Finalizer, false)
}

// foreground reports a deletion that waits for what the server owns, which the
// garbage collector deletes first.
func foreground(srv *v1alpha1.MinecraftServer) bool {
	return controllerutil.ContainsFinalizer(srv, metav1.FinalizerDeleteDependents)
}

// dropJobPolicy deletes the policy that keepJobPolicy left without an owner.
func (r *Reconciler) dropJobPolicy(ctx context.Context, srv *v1alpha1.MinecraftServer) error {
	np := &networkingv1.NetworkPolicy{}
	found, err := kube.Get(ctx, r.APIReader, types.NamespacedName{Namespace: srv.Namespace, Name: PolicyName(srv, "job")}, np)
	if err != nil || !found || len(np.OwnerReferences) > 0 {
		return err
	}
	return client.IgnoreNotFound(r.Delete(ctx, np, client.Preconditions{UID: &np.UID}))
}

// keepJobPolicy sees to it that the Job of the final backup has its policy. In
// a foreground deletion, one the server owns would be collected before that
// Job ends, so finalize deletes it itself (dropJobPolicy).
func (r *Reconciler) keepJobPolicy(ctx context.Context, srv *v1alpha1.MinecraftServer) error {
	np := JobNetworkPolicy(srv, r.Network)
	if foreground(srv) {
		np.OwnerReferences = nil
	} else if has, err := HasPolicy(ctx, r.APIReader, srv, "job"); err != nil || has {
		return err
	}
	return r.apply(ctx, np)
}

// finalBackup reports done once the server's own final backup completed,
// or when the namespace terminates: no backup can be created there any
// more. Users can create a backup under its name, which never counts.
func (r *Reconciler) finalBackup(ctx context.Context, srv *v1alpha1.MinecraftServer) (bool, error) {
	key := types.NamespacedName{Namespace: srv.Namespace, Name: FinalBackupName(srv)}
	var b v1alpha1.MinecraftBackup
	err := r.Get(ctx, key, &b)
	if apierrors.IsNotFound(err) {
		b = *queue.Backup(srv, key.Name, v1alpha1.BackupFinal)
		err = r.Create(ctx, &b)
		if apierrors.HasStatusCause(err, corev1.NamespaceTerminatingCause) {
			logf.FromContext(ctx).Info("namespace is terminating; no final backup is taken")
			return true, nil
		}
		if kube.Refused(err) {
			r.Events.Eventf(srv, nil, corev1.EventTypeWarning, "FinalBackupBlocked", "Delete",
				"the final backup could not be created: %v; the server keeps its volume until it can be", err)
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("creating the final backup: %w", err)
		}
	} else if err != nil {
		return false, err
	}
	if string(b.Spec.ServerUID) != string(srv.UID) || b.Spec.Trigger != v1alpha1.BackupFinal {
		r.Events.Eventf(srv, &b, corev1.EventTypeWarning, "FinalBackupConflict", "Delete",
			"MinecraftBackup %s is not the server's final backup; the server keeps its volume until that backup is deleted", b.Name)
		return false, nil
	}
	if b.Status.Phase == v1alpha1.OperationFailed && b.DeletionTimestamp.IsZero() {
		r.Events.Eventf(srv, &b, corev1.EventTypeWarning, "FinalBackupBlocked", "Delete",
			"the final backup %s failed, so the server keeps its volume; delete that backup to retry, or set spec.backups.finalBackup to false to delete the world without one", b.Name)
	}
	return b.Status.Phase == v1alpha1.OperationCompleted, nil
}
