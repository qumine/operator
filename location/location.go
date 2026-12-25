// Package location reconciles MinecraftBackupLocations: it reports whether
// a location is ready, keeps it while backups use it, and sweeps archives no
// backup owns.
package location

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/backup"
	"github.com/qumine/operator/kube"
	"github.com/qumine/operator/objectstore"
)

const (
	// locationFinalizer keeps a location while backups reference it.
	locationFinalizer = "qumine.io/backup-location"
	// annPrefixes on a location lists (JSON) every prefix it had and its
	// backups recorded keys under. A changed prefix leaves the earlier
	// archives in place, and the sweep must still find them once their
	// backups are gone.
	annPrefixes = "qumine.io/prefixes"

	sweepInterval = 24 * time.Hour
	// sweepGrace skips archives written recently, so a sweep never races a
	// backup that is completing.
	sweepGrace   = time.Hour
	readyRecheck = 10 * time.Minute
)

// Bucket is what the location controller uses of a backup location's
// bucket (an *objectstore.S3).
type Bucket interface {
	Check(ctx context.Context) error
	Expiry(ctx context.Context, key string) (time.Time, error)
	SetExpiry(ctx context.Context, key string, expiry time.Time) error
	Delete(ctx context.Context, key string) error
	List(ctx context.Context, prefix string, fn func(objectstore.Object) error) error
}

type Reconciler struct {
	client.Client
	Stores func(ctx context.Context, loc *v1alpha1.MinecraftBackupLocation) (Bucket, error)
}

func (r *Reconciler) Reconcile(ctx context.Context, req reconcile.Request) (ctrl.Result, error) {
	return kube.RequeueOnConflict(r.reconcile(ctx, req))
}

func (r *Reconciler) reconcile(ctx context.Context, req reconcile.Request) (ctrl.Result, error) {
	var loc v1alpha1.MinecraftBackupLocation
	if err := r.Get(ctx, req.NamespacedName, &loc); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	var backups v1alpha1.MinecraftBackupList
	// Deletion needs only existence. Otherwise only object-store locations
	// read backup keys, and neither path mutates the shared cache entries.
	if !loc.DeletionTimestamp.IsZero() || loc.Spec.ObjectStore != nil {
		opts := []client.ListOption{client.MatchingFields{locationIndex: loc.Name}, client.UnsafeDisableDeepCopy}
		if !loc.DeletionTimestamp.IsZero() {
			opts = append(opts, client.Limit(1))
		}
		if err := r.List(ctx, &backups, opts...); err != nil {
			return ctrl.Result{}, err
		}
	}
	if !loc.DeletionTimestamp.IsZero() {
		if len(backups.Items) > 0 {
			return ctrl.Result{}, nil // a backup's deletion brings the next pass
		}
		return ctrl.Result{}, kube.SetFinalizer(ctx, r.Client, &loc, locationFinalizer, false)
	}
	if err := kube.SetFinalizer(ctx, r.Client, &loc, locationFinalizer, true); err != nil {
		return ctrl.Result{}, err
	}
	if loc.Spec.ObjectStore != nil {
		if err := r.recordPrefixes(ctx, &loc, backups.Items); err != nil {
			return ctrl.Result{}, err
		}
	}

	before := loc.Status.DeepCopy()
	loc.Status.ObservedGeneration = loc.Generation
	next := readyRecheck
	switch loc.Spec.Method {
	case v1alpha1.BackupObjectStore:
		if store := r.reachableBucket(ctx, &loc); store != nil {
			next = r.sweepWhenDue(ctx, &loc, store)
		}
	case v1alpha1.BackupVolumeSnapshot:
		if err := r.checkSnapshotClass(ctx, &loc); err != nil {
			return ctrl.Result{}, err
		}
	}
	if !equality.Semantic.DeepEqual(before, &loc.Status) {
		if err := r.Status().Update(ctx, &loc); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{RequeueAfter: next}, nil
}

// reachableBucket reports whether the location's bucket is ready, and
// returns nil when it is not.
func (r *Reconciler) reachableBucket(ctx context.Context, loc *v1alpha1.MinecraftBackupLocation) Bucket {
	store, err := r.Stores(ctx, loc)
	if err != nil {
		setReady(loc, metav1.ConditionFalse, v1alpha1.BackupLocationReasonCredentialsMissing, err.Error())
		return nil
	}
	if err := store.Check(ctx); err != nil {
		setReady(loc, metav1.ConditionFalse, v1alpha1.BackupLocationReasonBucketUnreachable, err.Error())
		return nil
	}
	setReady(loc, metav1.ConditionTrue, "Ready", "the bucket is reachable")
	return store
}

// checkSnapshotClass reports whether a VolumeSnapshot location is ready: the
// API is installed, and so is the class the location names, if any.
func (r *Reconciler) checkSnapshotClass(ctx context.Context, loc *v1alpha1.MinecraftBackupLocation) error {
	const missing = v1alpha1.BackupLocationReasonSnapshotClassNotFound
	if _, err := r.RESTMapper().RESTMapping(kube.VolumeSnapshotGVK.GroupKind(), kube.VolumeSnapshotGVK.Version); meta.IsNoMatchError(err) {
		setReady(loc, metav1.ConditionFalse, missing, "the VolumeSnapshot API (snapshot.storage.k8s.io/v1) is not installed")
		return nil
	} else if err != nil {
		return err
	}
	name := loc.Spec.VolumeSnapshotClassName
	if name == nil {
		setReady(loc, metav1.ConditionTrue, "Ready", "volume snapshots use the driver's default class")
		return nil
	}
	vsc := &unstructured.Unstructured{}
	vsc.SetGroupVersionKind(kube.VolumeSnapshotClassGVK)
	found, err := kube.Get(ctx, r.Client, types.NamespacedName{Name: string(*name)}, vsc)
	if err != nil && !meta.IsNoMatchError(err) {
		return err
	}
	if !found {
		setReady(loc, metav1.ConditionFalse, missing, fmt.Sprintf("VolumeSnapshotClass %q does not exist", *name))
		return nil
	}
	setReady(loc, metav1.ConditionTrue, "Ready", fmt.Sprintf("VolumeSnapshotClass %q exists", *name))
	return nil
}

// sweepWhenDue sweeps store once per sweepInterval, and returns when to
// reconcile the location next.
func (r *Reconciler) sweepWhenDue(ctx context.Context, loc *v1alpha1.MinecraftBackupLocation, store Bucket) time.Duration {
	if last := loc.Status.LastSweepTime; last == nil || time.Since(last.Time) >= sweepInterval {
		orphans, err := r.sweep(ctx, loc, store)
		if err != nil {
			kube.SetCondition(&loc.Status.Conditions, loc.Generation, v1alpha1.BackupLocationConditionSwept, metav1.ConditionFalse,
				v1alpha1.BackupLocationReasonSweepFailed, err.Error())
		} else {
			loc.Status.LastSweepTime = new(metav1.Now())
			loc.Status.OrphanedArchives = int64(orphans)
			kube.SetCondition(&loc.Status.Conditions, loc.Generation, v1alpha1.BackupLocationConditionSwept, metav1.ConditionTrue,
				"Swept", fmt.Sprintf("%d archives without a backup are kept until they expire", orphans))
		}
	}
	if last := loc.Status.LastSweepTime; last != nil {
		if wait := sweepInterval - time.Since(last.Time); wait > 0 {
			return min(wait, readyRecheck)
		}
	}
	return readyRecheck
}

func setReady(loc *v1alpha1.MinecraftBackupLocation, status metav1.ConditionStatus, reason, msg string) {
	kube.SetCondition(&loc.Status.Conditions, loc.Generation, v1alpha1.BackupLocationConditionReady, status, reason, msg)
}

// recordPrefixes adds the location's prefix and the prefixes of its
// backups' keys to annPrefixes, patching the annotation alone.
func (r *Reconciler) recordPrefixes(ctx context.Context, loc *v1alpha1.MinecraftBackupLocation, backups []v1alpha1.MinecraftBackup) error {
	prefixes := sweptPrefixes(loc)
	for i := range backups {
		if p, ok := objectstore.KeyPrefix(&backups[i]); ok && !slices.Contains(prefixes, p) {
			prefixes = append(prefixes, p)
		}
	}
	slices.Sort(prefixes)
	raw, err := json.Marshal(prefixes)
	if err != nil || string(raw) == loc.Annotations[annPrefixes] {
		return err
	}
	if err := kube.PatchAnnotations(ctx, r.Client, loc, func(a map[string]string) { a[annPrefixes] = string(raw) }); err != nil {
		return fmt.Errorf("recording the location's prefixes: %w", err)
	}
	return nil
}

// sweptPrefixes are the location's prefix and those annPrefixes recorded.
func sweptPrefixes(loc *v1alpha1.MinecraftBackupLocation) []string {
	var prefixes []string
	if err := json.Unmarshal([]byte(loc.Annotations[annPrefixes]), &prefixes); err != nil {
		prefixes = nil // rebuilt by recordPrefixes
	}
	if !slices.Contains(prefixes, loc.Spec.ObjectStore.Prefix) {
		prefixes = append(prefixes, loc.Spec.ObjectStore.Prefix)
	}
	return prefixes
}

// sweep deletes expired archives no backup references under every prefix
// the location had, records backup.OrphanRetention for those without an expiry and
// returns how many it kept.
func (r *Reconciler) sweep(ctx context.Context, loc *v1alpha1.MinecraftBackupLocation, store Bucket) (int, error) {
	kept := 0
	for _, prefix := range sweptPrefixes(loc) {
		n, err := r.sweepPrefix(ctx, loc, store, prefix)
		kept += n
		if err != nil {
			return kept, err
		}
	}
	return kept, nil
}

func (r *Reconciler) sweepPrefix(ctx context.Context, loc *v1alpha1.MinecraftBackupLocation, store Bucket, prefix string) (int, error) {
	log := logf.FromContext(ctx)
	kept := 0
	err := store.List(ctx, prefix, func(o objectstore.Object) error {
		rest := strings.TrimPrefix(strings.TrimPrefix(o.Key, prefix), "/")
		parts := strings.Split(rest, "/")
		if !objectstore.ArchiveKey(parts) {
			return nil // staging keys and foreign objects are left to lifecycle rules and humans
		}
		ns, backupUID := parts[0], parts[2]
		if time.Since(o.LastModified) < sweepGrace {
			return nil
		}
		var list v1alpha1.MinecraftBackupList
		if err := r.List(ctx, &list, client.InNamespace(ns), client.MatchingFields{backup.UIDIndex: backupUID}, client.Limit(1), client.UnsafeDisableDeepCopy); err != nil {
			return err
		}
		if len(list.Items) > 0 {
			return nil
		}
		expiry, err := store.Expiry(ctx, o.Key)
		if errors.Is(err, objectstore.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if !expiry.IsZero() {
			if time.Now().Before(expiry) {
				kept++
				return nil
			}
			log.Info("deleting expired orphaned archive", "key", o.Key, "expired", expiry)
			return store.Delete(ctx, o.Key)
		}
		err = store.SetExpiry(ctx, o.Key, time.Now().Add(backup.OrphanRetention(loc)))
		if errors.Is(err, objectstore.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		kept++
		return nil
	})
	return kept, err
}

// The location tracks membership and archive prefixes. Rechecking the
// bucket on each progress update also lists every backup at the location.
// Create, delete, replacement and periodic resync still trigger a check.
func backupChanged(e event.UpdateEvent) bool {
	old := e.ObjectOld.(*v1alpha1.MinecraftBackup)
	next := e.ObjectNew.(*v1alpha1.MinecraftBackup)
	if old.ResourceVersion == next.ResourceVersion || old.UID != next.UID ||
		old.Status.LocationName != next.Status.LocationName || old.Spec.ServerUID != next.Spec.ServerUID {
		return true
	}
	a, b := old.Status.ObjectStore, next.Status.ObjectStore
	if a == nil || b == nil {
		return a != b
	}
	return a.Key != b.Key
}

// locationChanged leaves out status writes. The error of a failed check can
// differ on each attempt (it may name a port or the time), so the write that
// reports it would start the next check at once. readyRecheck retries it.
func locationChanged(e event.UpdateEvent) bool {
	old, next := e.ObjectOld, e.ObjectNew
	return old.GetUID() != next.GetUID() || old.GetGeneration() != next.GetGeneration() ||
		!old.GetDeletionTimestamp().Equal(next.GetDeletionTimestamp()) ||
		!slices.Equal(old.GetFinalizers(), next.GetFinalizers()) ||
		old.GetAnnotations()[annPrefixes] != next.GetAnnotations()[annPrefixes]
}

func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.MinecraftBackupLocation{}, builder.WithPredicates(predicate.Funcs{UpdateFunc: locationChanged})).
		Watches(&v1alpha1.MinecraftBackup{}, handler.EnqueueRequestsFromMapFunc(func(_ context.Context, o client.Object) []reconcile.Request {
			if l := o.(*v1alpha1.MinecraftBackup).Status.LocationName; l != "" {
				return []reconcile.Request{{Name: string(l)}}
			}
			return nil
		}), builder.WithPredicates(predicate.Funcs{UpdateFunc: backupChanged})).
		Named("minecraftbackuplocation").
		Complete(r)
}

const locationIndex = "status.locationName"

var Indexes = []kube.Index{
	{Object: &v1alpha1.MinecraftBackup{}, Field: locationIndex, Extract: func(o client.Object) []string {
		if l := o.(*v1alpha1.MinecraftBackup).Status.LocationName; l != "" {
			return []string{string(l)}
		}
		return nil
	}},
}
