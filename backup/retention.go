package backup

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/job"
	"github.com/qumine/operator/kube"
	"github.com/qumine/operator/objectstore"
)

func (r *Reconciler) retain(ctx context.Context, b *v1alpha1.MinecraftBackup) (ctrl.Result, error) {
	if _, err := r.resumeSaves(ctx, b); errors.Is(err, errSavesPending) {
		return ctrl.Result{RequeueAfter: backupPollInterval}, nil
	} else if err != nil {
		return ctrl.Result{}, err
	}
	if usesCaptureJob(b) {
		// A finished capture Job's Pod still references the volume, which
		// would keep a volume replaced by a restore from being deleted.
		if err := r.cleanupCaptureJob(ctx, b); err != nil {
			return ctrl.Result{}, err
		}
	}
	if err := r.retryPublicationCleanup(ctx, b); err != nil {
		return ctrl.Result{}, err
	}
	// Notice when the server disappears; that bounds its backups.
	if b.Annotations[AnnotationOrphanedAt] == "" && b.Spec.Trigger != v1alpha1.BackupFinal {
		srv := &v1alpha1.MinecraftServer{}
		err := r.Get(ctx, types.NamespacedName{Namespace: b.Namespace, Name: string(b.Spec.ServerName)}, srv)
		if apierrors.IsNotFound(err) || (err == nil && (string(srv.UID) != string(b.Spec.ServerUID) || !srv.DeletionTimestamp.IsZero())) {
			if err := r.setAnnotation(ctx, b, AnnotationOrphanedAt); err != nil {
				return ctrl.Result{}, err
			}
		} else if err != nil {
			return ctrl.Result{}, err
		}
	}
	exp, err := r.expiration(ctx, b)
	if err != nil {
		return ctrl.Result{}, err
	}
	held := HeldUntil(b, exp, time.Now())
	if !exp.Equal(b.Status.ExpirationTime) || !held.Equal(b.Status.HeldUntil) || b.Status.ObservedGeneration != b.Generation {
		b.Status.ExpirationTime, b.Status.HeldUntil = exp, held
		b.Status.ObservedGeneration = b.Generation
		if err := r.Status().Update(ctx, b); err != nil {
			return ctrl.Result{}, err
		}
	}
	if held != nil {
		// Then its expiry decides again.
		return ctrl.Result{RequeueAfter: max(time.Until(held.Time), time.Second)}, nil
	}
	if exp == nil {
		return ctrl.Result{}, nil
	}
	if wait := time.Until(exp.Time); wait > 0 {
		return ctrl.Result{RequeueAfter: wait}, nil
	}
	logf.FromContext(ctx).Info("deleting expired backup")
	// Only as it was read: a hold the cache doesn't show yet makes this conflict,
	// and the backup is looked at again.
	return ctrl.Result{}, client.IgnoreNotFound(r.Delete(ctx, b, client.Preconditions{UID: &b.UID, ResourceVersion: &b.ResourceVersion}))
}

// maxHold is how much longer than its expiry a hold can keep a backup.
const maxHold = 7 * 24 * time.Hour

// HeldUntil is how long b, which expires at exp, is held at now for
// spec.holdUntil, or nil if it isn't. Only spec.holdUntil shortens a hold that
// status.heldUntil confirms.
func HeldUntil(b *v1alpha1.MinecraftBackup, exp *metav1.Time, now time.Time) *metav1.Time {
	if b.Spec.HoldUntil == nil || b.Status.Phase != v1alpha1.OperationCompleted {
		return nil
	}
	until := b.Spec.HoldUntil.Time
	if exp != nil {
		most := exp.Add(maxHold)
		// A hold once confirmed isn't shortened by an expiry that moved since, as
		// after a change of the class.
		if c := b.Status.HeldUntil; c != nil && c.After(most) {
			most = c.Time
		}
		if most.Before(until) {
			until = most
		}
	}
	if !until.After(now) {
		return nil
	}
	return new(metav1.NewTime(until.UTC().Truncate(time.Second)))
}

func (r *Reconciler) retryPublicationCleanup(ctx context.Context, b *v1alpha1.MinecraftBackup) error {
	if b.Status.Phase != v1alpha1.OperationCompleted || b.Status.ObjectStore == nil {
		return nil
	}
	if found, err := kube.Get(ctx, r.Client, types.NamespacedName{Namespace: r.OperatorNamespace, Name: verifyJobName(b)}, &batchv1.Job{}); err != nil || !found {
		return err
	}
	loc := &v1alpha1.MinecraftBackupLocation{}
	if found, err := kube.Get(ctx, r.Client, types.NamespacedName{Name: string(b.Status.LocationName)}, loc); err != nil || !found {
		return err
	}
	store, err := r.Stores(ctx, loc)
	if err != nil {
		return err
	}
	return r.cleanupPublication(ctx, b, store, objectstore.StagingKey(loc, b))
}

func (r *Reconciler) expiration(ctx context.Context, b *v1alpha1.MinecraftBackup) (*metav1.Time, error) {
	automatic, final := defaultAutomaticRetention, defaultFinalRetention
	class := &v1alpha1.MinecraftServerClass{}
	found := false
	if name := b.Annotations[annClass]; name != "" {
		var err error
		if found, err = kube.Get(ctx, r.Client, types.NamespacedName{Name: name}, class); err != nil {
			return nil, err
		}
	}
	if found && class.Spec.Backups != nil {
		if d := class.Spec.Backups.AutomaticBackupRetention; d != nil {
			automatic = d.Duration
		}
		if d := class.Spec.Backups.FinalBackupRetention; d != nil {
			final = d.Duration
		}
	}
	var candidates []time.Time
	if b.Spec.RetainUntil != nil {
		candidates = append(candidates, b.Spec.RetainUntil.Time)
	}
	completed := time.Now()
	if b.Status.CompletionTime != nil {
		completed = b.Status.CompletionTime.Time
	}
	switch {
	case b.Status.Phase == v1alpha1.OperationFailed:
		candidates = append(candidates, completed.Add(failedRetention))
	case b.Spec.Trigger == v1alpha1.BackupBeforeUpdate || b.Spec.Trigger == v1alpha1.BackupBeforeRestore:
		candidates = append(candidates, completed.Add(automatic))
	case b.Spec.Trigger == v1alpha1.BackupFinal:
		candidates = append(candidates, completed.Add(final))
	}
	if raw := b.Annotations[AnnotationOrphanedAt]; raw != "" {
		if t, err := time.Parse(time.RFC3339, raw); err == nil {
			candidates = append(candidates, t.Add(final))
		}
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	earliest := slices.MinFunc(candidates, time.Time.Compare)
	return new(metav1.NewTime(earliest.UTC().Truncate(time.Second))), nil
}

// finalize leaves the archive of a terminating namespace to the location's
// sweep, with its expiry recorded.
func (r *Reconciler) finalize(ctx context.Context, b *v1alpha1.MinecraftBackup) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(b, Finalizer) {
		return ctrl.Result{}, nil
	}
	terminating, err := kube.NamespaceTerminating(ctx, r.Client, b.Namespace)
	if err != nil {
		return ctrl.Result{}, err
	}
	// The server would keep running without saving.
	if !terminating {
		if _, err := r.resumeSaves(ctx, b); errors.Is(err, errSavesPending) {
			return ctrl.Result{RequeueAfter: backupPollInterval}, nil
		} else if err != nil {
			return ctrl.Result{}, err
		}
	}
	if usesCaptureJob(b) {
		if err := r.cleanupCaptureJob(ctx, b); err != nil {
			return ctrl.Result{}, err
		}
	}
	if b.Status.Phase == v1alpha1.OperationRunning {
		// Ending the run releases the server's queue, and a server a Job
		// capture keeps stopped; the storage cleanup below retries alone.
		if live, err := r.captureLive(ctx, b); err != nil {
			return ctrl.Result{}, err
		} else if live {
			return ctrl.Result{RequeueAfter: backupPollInterval}, nil
		}
		b.Status.Phase, b.Status.UploadedBytes = v1alpha1.OperationFailed, 0
		b.Status.CompletionTime = new(metav1.Now())
		b.Status.ObservedGeneration = b.Generation
		kube.SetCondition(&b.Status.Conditions, b.Generation, v1alpha1.BackupConditionSucceeded, metav1.ConditionFalse,
			v1alpha1.BackupReasonUploadFailed, "the backup was deleted while it ran")
		if err := r.Status().Update(ctx, b); err != nil {
			return ctrl.Result{}, err
		}
	}
	loc := &v1alpha1.MinecraftBackupLocation{}
	hasLoc := false
	if b.Status.LocationName != "" {
		if hasLoc, err = kube.Get(ctx, r.Client, types.NamespacedName{Name: string(b.Status.LocationName)}, loc); err != nil {
			return ctrl.Result{}, err
		}
	}

	if hasLoc && loc.Spec.Method == v1alpha1.BackupObjectStore {
		if err := r.deleteStored(ctx, b, loc, terminating); err != nil {
			return ctrl.Result{}, err
		}
	}
	if !terminating && b.Status.Method == v1alpha1.BackupVolumeSnapshot {
		if err := r.deleteSnapshot(ctx, b); err != nil {
			return ctrl.Result{}, err
		}
	}
	if b.Status.Method != v1alpha1.BackupVolumeSnapshot {
		verify := &batchv1.Job{Namespace: r.OperatorNamespace, Name: verifyJobName(b)}
		// Best effort: the Job's own deadline and TTL end and delete it.
		_ = r.Delete(ctx, verify, client.PropagationPolicy(metav1.DeletePropagationBackground))
	}

	return ctrl.Result{}, kube.SetFinalizer(ctx, r.Client, b, Finalizer, false)
}

// deleteStored deletes what b stored at loc. While its namespace terminates
// the archive stays, with its expiry recorded for the location's sweep.
func (r *Reconciler) deleteStored(ctx context.Context, b *v1alpha1.MinecraftBackup, loc *v1alpha1.MinecraftBackupLocation, terminating bool) error {
	store, err := r.Stores(ctx, loc)
	if err != nil {
		return err
	}
	staging := objectstore.StagingKey(loc, b)
	abortUploads(ctx, store, staging)
	_ = store.Delete(ctx, staging)
	archive := b.Status.ObjectStore
	if archive == nil || b.Status.Phase != v1alpha1.OperationCompleted {
		return nil
	}
	if !objectstore.KeyBelongsTo(archive.Key, b) {
		logf.FromContext(ctx).Info("refusing to delete an archive outside the backup's own key space", "key", archive.Key)
		return nil
	}
	if terminating {
		exp := cmp.Or(b.Status.ExpirationTime, new(metav1.NewTime(time.Now().Add(OrphanRetention(loc)))))
		if err := store.SetExpiry(ctx, archive.Key, exp.Time); err != nil && !errors.Is(err, objectstore.ErrNotFound) {
			return fmt.Errorf("recording the archive's expiry: %w", err)
		}
		return nil
	}
	return store.Delete(ctx, archive.Key)
}

// Offline snapshots also say CapturedByOperator, but CSI never starts a
// capture Job.
func usesCaptureJob(b *v1alpha1.MinecraftBackup) bool {
	return b.Status.CapturedBy == v1alpha1.BackupCapturedByOperator && b.Status.Method == v1alpha1.BackupObjectStore
}

func (r *Reconciler) cleanupCaptureJob(ctx context.Context, b *v1alpha1.MinecraftBackup) error {
	return job.Delete(ctx, r.Client, r.APIReader, b.Namespace, CaptureJobName(b), string(b.UID))
}

// captureLive reports a Pod of the backup's capture Job that has not
// terminated, read uncached: a Job deleted in the background can be gone
// while its Pod still runs on the volume.
func (r *Reconciler) captureLive(ctx context.Context, b *v1alpha1.MinecraftBackup) (bool, error) {
	if !usesCaptureJob(b) {
		return false, nil
	}
	var pods corev1.PodList
	if err := r.APIReader.List(ctx, &pods, client.InNamespace(b.Namespace),
		client.MatchingLabels{kube.LabelOperation: string(b.UID), batchv1.JobNameLabel: CaptureJobName(b)}); err != nil {
		return false, fmt.Errorf("listing the Pods of the capture Job: %w", err)
	}
	for _, p := range pods.Items {
		if p.Status.Phase != corev1.PodSucceeded && p.Status.Phase != corev1.PodFailed {
			return true, nil
		}
	}
	return false, nil
}

func OrphanRetention(loc *v1alpha1.MinecraftBackupLocation) time.Duration {
	if loc.Spec.OrphanRetention != nil {
		return loc.Spec.OrphanRetention.Duration
	}
	return defaultFinalRetention
}
