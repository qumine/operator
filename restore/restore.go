// Package restore reconciles MinecraftRestores: it holds the server, takes
// the safety backup, fills a new volume, checks the world it holds, and
// commits by switching the server to it or rolls back.
package restore

import (
	"context"
	"errors"
	"fmt"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/job"
	"github.com/qumine/operator/kube"
	"github.com/qumine/operator/queue"
	"github.com/qumine/operator/resolve"
	"github.com/qumine/operator/server"
	"github.com/qumine/operator/serverclass"
	"github.com/qumine/operator/workload"
)

const (
	// restoreFinalizer keeps a running restore until it committed or
	// rolled back.
	restoreFinalizer = "qumine.io/restore"
	downloadURLTTL   = 6 * time.Hour
)

// Presigner signs download URLs of a backup location's bucket (an
// *objectstore.S3).
type Presigner interface {
	PresignGet(ctx context.Context, key string, ttl time.Duration) (string, error)
}

type Reconciler struct {
	client.Client
	// APIReader reads the commit point of a restore uncached, so a stale
	// cache never decides which volume is deleted, and Jobs the cache does
	// not hold.
	APIReader client.Reader
	Stores    func(ctx context.Context, loc *v1alpha1.MinecraftBackupLocation) (Presigner, error)
	CABundle  string
}

func (r *Reconciler) Reconcile(ctx context.Context, req reconcile.Request) (ctrl.Result, error) {
	return kube.RequeueOnConflict(r.reconcile(ctx, req))
}

func (r *Reconciler) reconcile(ctx context.Context, req reconcile.Request) (ctrl.Result, error) {
	var rs v1alpha1.MinecraftRestore
	if err := r.Get(ctx, req.NamespacedName, &rs); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !rs.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, &rs)
	}
	if rs.Status.Phase == v1alpha1.OperationFailed {
		return ctrl.Result{}, r.cancelSafetyBackup(ctx, &rs)
	}
	if queue.Done(rs.Status.Phase) {
		return ctrl.Result{}, nil
	}
	if err := kube.SetFinalizer(ctx, r.Client, &rs, restoreFinalizer, true); err != nil {
		return ctrl.Result{}, err
	}
	// A failure decided by an earlier pass, whose rollback or Failed write
	// is retried: its rollback may have deleted the volume already.
	if c := meta.FindStatusCondition(rs.Status.Conditions, v1alpha1.RestoreConditionSucceeded); rs.Status.Phase == v1alpha1.OperationRunning &&
		c != nil && c.Status == metav1.ConditionFalse {
		return ctrl.Result{}, r.fail(ctx, &rs, c.Reason, c.Message)
	}
	srv := &v1alpha1.MinecraftServer{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: rs.Namespace, Name: string(rs.Spec.ServerName)}, srv); apierrors.IsNotFound(err) {
		return ctrl.Result{}, r.fail(ctx, &rs, v1alpha1.RestoreReasonServerNotFound, fmt.Sprintf("MinecraftServer %q does not exist", rs.Spec.ServerName))
	} else if err != nil {
		return ctrl.Result{}, err
	}
	if rs.Spec.ServerUID == "" {
		// Pin the server, so a server recreated under the same name never
		// picks this restore up.
		patch := client.MergeFromWithOptions(rs.DeepCopy(), client.MergeFromWithOptimisticLock{})
		rs.Spec.ServerUID = v1alpha1.UID(srv.UID)
		return ctrl.Result{}, r.Patch(ctx, &rs, patch)
	}
	if string(srv.UID) != string(rs.Spec.ServerUID) {
		return ctrl.Result{}, r.fail(ctx, &rs, v1alpha1.RestoreReasonServerUIDMismatch, "the server was deleted and recreated")
	}
	if rs.Status.Phase == v1alpha1.OperationRunning {
		// Only the commit point, read uncached, tells a commit: users can
		// write the restore's metadata. Cleanup after it needs neither the
		// class nor the source, which can be gone since.
		if committed, err := r.committed(ctx, &rs, srv); err != nil {
			return ctrl.Result{}, err
		} else if committed {
			return r.complete(ctx, &rs)
		}
	}
	if !srv.DeletionTimestamp.IsZero() {
		// A deleting server is never held, and its final backup waits for
		// this restore: rolling back lets it capture the volume the server
		// ran on.
		return ctrl.Result{}, r.fail(ctx, &rs, v1alpha1.RestoreReasonServerNotFound, "the server is being deleted")
	}
	class, problem, err := serverclass.ResolveCached(ctx, r.Client, srv)
	if err != nil {
		return ctrl.Result{}, err
	}
	if class == nil {
		return ctrl.Result{RequeueAfter: 10 * time.Second}, r.progress(ctx, &rs, "Pending", "waiting for the server's class: "+problem)
	}

	backup, reason, msg, err := r.sourceBackup(ctx, &rs)
	if err != nil {
		return ctrl.Result{}, err
	}
	if reason != "" {
		return ctrl.Result{}, r.fail(ctx, &rs, reason, msg)
	}
	if rs.Spec.ResetDimension != "" && !canResetDimension(&rs, srv, backup) {
		return ctrl.Result{}, r.fail(ctx, &rs, v1alpha1.RestoreReasonIncompatibleSoftware, "Terrain resets require a Java world archive and a safety backup.")
	}
	if rs.Status.Phase == "" || rs.Status.Phase == v1alpha1.OperationPending {
		return r.start(ctx, &rs, srv, class, backup)
	}

	// The server controller stops the server while this restore holds it.
	if held, err := r.held(ctx, &rs, srv); err != nil {
		return ctrl.Result{}, err
	} else if !held {
		return ctrl.Result{RequeueAfter: 2 * time.Second}, r.progress(ctx, &rs, "Stopping", "stopping the server")
	}
	vol, err := workload.CachedVolumes(ctx, r.Client, srv)
	if err != nil {
		return ctrl.Result{}, err
	}
	if queue.WantsSafetyBackup(&rs) && vol.Initialized() {
		if res, done, err := r.awaitSafetyBackup(ctx, &rs, srv); done || err != nil {
			return res, err
		}
	}
	if rs.Spec.ResetDimension != "" && rs.Status.SafetyBackup == nil {
		return ctrl.Result{}, r.fail(ctx, &rs, v1alpha1.RestoreReasonSafetyBackupFailed, "A terrain reset needs a safety backup of the initialized world.")
	}
	// The old volume stays untouched until the commit.
	claim, world, err := r.fill(ctx, &rs, srv, vol, class, backup)
	if err != nil || claim == nil {
		return ctrl.Result{RequeueAfter: 5 * time.Second}, err
	}

	return r.commit(ctx, &rs, srv, class, backup, claim, world)
}

// sourceBackup reads the backup rs restores, nil for another source. reason
// says why it cannot be restored.
func (r *Reconciler) sourceBackup(ctx context.Context, rs *v1alpha1.MinecraftRestore) (backup *v1alpha1.MinecraftBackup, reason, msg string, err error) {
	src := rs.Spec.Source.Backup
	if src == nil {
		return nil, "", "", nil
	}
	backup = &v1alpha1.MinecraftBackup{}
	err = r.Get(ctx, types.NamespacedName{Namespace: rs.Namespace, Name: string(src.Name)}, backup)
	switch {
	case apierrors.IsNotFound(err):
		return nil, v1alpha1.RestoreReasonBackupNotFound, fmt.Sprintf("MinecraftBackup %q does not exist", src.Name), nil
	case err != nil:
		return nil, "", "", err
	case string(backup.UID) != string(src.UID):
		return nil, v1alpha1.RestoreReasonBackupUIDMismatch, "the backup was deleted and recreated", nil
	case backup.Status.Phase != v1alpha1.OperationCompleted:
		return nil, v1alpha1.RestoreReasonBackupNotComplete, "the backup did not complete", nil
	}
	return backup, "", "", nil
}

// canResetDimension reports whether rs may reset its dimension's terrain: it
// restores a Java world's archive and takes a safety backup first.
func canResetDimension(rs *v1alpha1.MinecraftRestore, srv *v1alpha1.MinecraftServer, backup *v1alpha1.MinecraftBackup) bool {
	dim, sw := rs.Spec.ResetDimension, srv.Spec.Software.Type
	return (dim == "nether" || dim == "end") &&
		backup != nil && backup.Status.ObjectStore != nil && backup.Status.VolumeSnapshot == nil &&
		rs.Spec.ExpectedSelection == "" && queue.WantsSafetyBackup(rs) &&
		sw != v1alpha1.SoftwareBedrock && sw != v1alpha1.SoftwarePumpkin
}

// start moves rs to Running once it is its turn and it can succeed.
func (r *Reconciler) start(ctx context.Context, rs *v1alpha1.MinecraftRestore, srv *v1alpha1.MinecraftServer,
	class *v1alpha1.MinecraftServerClass, backup *v1alpha1.MinecraftBackup) (ctrl.Result, error) {
	turn, waitingFor, err := queue.Admit(ctx, r.Client, r.APIReader, srv, rs)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !turn {
		return ctrl.Result{RequeueAfter: 10 * time.Second}, r.progress(ctx, rs, "Pending", "waiting for "+waitingFor)
	}
	reason, msg, err := startProblem(ctx, r.Client, rs, srv, class, backup)
	if err != nil {
		return ctrl.Result{}, err
	}
	if reason != "" {
		return ctrl.Result{}, r.fail(ctx, rs, reason, msg)
	}
	rs.Status.Phase = v1alpha1.OperationRunning
	rs.Status.StartTime = new(metav1.Now())
	kube.SetCondition(&rs.Status.Conditions, rs.Generation, v1alpha1.RestoreConditionSucceeded, metav1.ConditionUnknown, "Stopping", "stopping the server")
	rs.Status.ObservedGeneration = rs.Generation
	return ctrl.Result{RequeueAfter: time.Second}, r.Status().Update(ctx, rs)
}

// commit switches the server to claim, the filled volume, which holds world.
// It works from uncached reads and only while the volume is the filled claim
// (by UID): it records the world on it, then switches the StatefulSet. With
// no StatefulSet the record commits a first volume, one the server selects
// while no other holds a world (a cascade may have deleted it).
func (r *Reconciler) commit(ctx context.Context, rs *v1alpha1.MinecraftRestore, srv *v1alpha1.MinecraftServer,
	class *v1alpha1.MinecraftServerClass, backup *v1alpha1.MinecraftBackup, claim *corev1.PersistentVolumeClaim, world v1alpha1.WorldStatus) (ctrl.Result, error) {
	key, filled := client.ObjectKeyFromObject(claim), claim.UID
	claim, err := r.filledClaim(ctx, rs, key, filled)
	if err != nil {
		return ctrl.Result{}, err
	}
	if claim == nil {
		return ctrl.Result{}, r.fail(ctx, rs, v1alpha1.RestoreReasonDownloadFailed, msgVolumeReplaced)
	}
	// The switch below patches this read of the StatefulSet under its
	// resourceVersion: a scale-up in between makes it conflict.
	sts := &appsv1.StatefulSet{}
	found, err := kube.Get(ctx, r.APIReader, types.NamespacedName{Namespace: srv.Namespace, Name: workload.StatefulSetName(srv)}, sts)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !found {
		sts = nil
	} else if !metav1.IsControlledBy(sts, srv) || !sts.DeletionTimestamp.IsZero() {
		// A previous server's, or one a foreground cascade deletes.
		return ctrl.Result{RequeueAfter: 5 * time.Second}, r.progress(ctx, rs, "Restoring", "waiting for the server's old StatefulSet to be deleted")
	}
	if rs.Spec.ExpectedSelection != "" {
		if ok, err := r.matchesRecovery(ctx, rs, srv, backup); err != nil {
			return ctrl.Result{}, err
		} else if !ok {
			return ctrl.Result{}, r.fail(ctx, rs, v1alpha1.RestoreReasonIncompatibleSoftware, "The backup, selection or approved runtime changed during recovery. The original volume was kept.")
		}
	}
	if reason, msg, err := r.checkSoftware(ctx, srv, class, sts, world); err != nil {
		return ctrl.Result{}, err
	} else if reason != "" {
		return ctrl.Result{}, r.fail(ctx, rs, reason, msg)
	}
	if idle, err := workload.Idle(ctx, r.APIReader, srv, sts); err != nil {
		return ctrl.Result{}, err
	} else if !idle {
		return ctrl.Result{RequeueAfter: 2 * time.Second}, r.progress(ctx, rs, "Stopping", "stopping the server")
	}
	if sts == nil {
		if msg, err := r.firstVolumeProblem(ctx, srv, claim.Name); err != nil {
			return ctrl.Result{}, err
		} else if msg != "" {
			return ctrl.Result{}, r.fail(ctx, rs, v1alpha1.RestoreReasonServerNotFound, msg)
		}
	}
	receipt := resolve.PreparedSelection(rs.Spec.ExpectedSelection, string(rs.Spec.ExpectedPackImportClaim))
	if err := r.recordWorld(ctx, claim, world, backup, receipt); err != nil {
		return ctrl.Result{}, err
	}
	if sts == nil || onClaim(sts, srv, claim.Name) {
		return r.complete(ctx, rs)
	}
	if cur, err := r.filledClaim(ctx, rs, key, filled); err != nil {
		return ctrl.Result{}, err
	} else if cur == nil {
		return ctrl.Result{}, r.fail(ctx, rs, v1alpha1.RestoreReasonDownloadFailed, msgVolumeReplaced)
	}
	if rs.Spec.ExpectedPackImportClaim != "" {
		if ok, err := r.matchesRecovery(ctx, rs, srv, backup); err != nil {
			return ctrl.Result{}, err
		} else if !ok {
			return ctrl.Result{}, r.fail(ctx, rs, v1alpha1.RestoreReasonIncompatibleSoftware, "The server ZIP source changed before the volume switch. The original volume was kept.")
		}
	}
	if err := kube.PatchAnnotations(ctx, r.Client, sts, func(annotations map[string]string) {
		annotations[workload.AnnotationVolume] = claim.Name
	}); err != nil {
		return ctrl.Result{}, fmt.Errorf("switching the server to the restored volume: %w", err)
	}
	return r.complete(ctx, rs)
}

// onClaim reports whether sts already selects claim, by name or, without an
// annotation, as the server's first volume.
func onClaim(sts *appsv1.StatefulSet, srv *v1alpha1.MinecraftServer, claim string) bool {
	current := sts.Annotations[workload.AnnotationVolume]
	return current == claim || current == "" && claim == workload.PVCName(srv)
}

const msgVolumeReplaced = "the restore's volume was deleted or replaced during the restore"

// startProblem reports why rs cannot start on srv: its safety backup has
// no location, or its backup needs a larger volume than the server's.
func startProblem(ctx context.Context, c client.Reader, rs *v1alpha1.MinecraftRestore, srv *v1alpha1.MinecraftServer,
	class *v1alpha1.MinecraftServerClass, backup *v1alpha1.MinecraftBackup) (reason, msg string, err error) {
	noLocation := queue.WantsSafetyBackup(rs) && class.Spec.Backups == nil
	if !noLocation && backup == nil {
		return "", "", nil
	}
	vol, err := workload.CachedVolumes(ctx, c, srv)
	if err != nil {
		return "", "", err
	}
	if noLocation && vol.Initialized() {
		return v1alpha1.RestoreReasonNoBackupLocation,
			"the class has no backup location for the safety backup; set safetyBackup to false to restore anyway", nil
	}
	if backup == nil {
		return "", "", nil
	}
	need, what := snapshotRestoreSize(backup), "the backup's VolumeSnapshot needs"
	if backup.Status.VolumeSnapshot == nil {
		// The agent downloads the archive into the volume and extracts it
		// beside it; compressed data extracts to at least the archive's size.
		what = fmt.Sprintf("the backup's %s archive is downloaded into the restored volume and extracted beside it, which needs", need.String())
		need = *resource.NewQuantity(2*backup.Status.SizeBytes, resource.BinarySI)
	}
	if size := workload.Limit(srv, vol); need.Cmp(size) > 0 {
		return v1alpha1.RestoreReasonDownloadFailed,
			fmt.Sprintf("%s a volume of at least %s, larger than the server's %s; set spec.storage.size to at least %s",
				what, need.String(), size.String(), need.String()), nil
	}
	return "", "", nil
}

// held reports, from uncached reads, whether the server controller
// completed its hold for rs: it records rs's UID on the Jobs'
// NetworkPolicy once it stopped the server and applied the policy.
func (r *Reconciler) held(ctx context.Context, rs *v1alpha1.MinecraftRestore, srv *v1alpha1.MinecraftServer) (bool, error) {
	np := &networkingv1.NetworkPolicy{}
	found, err := kube.Get(ctx, r.APIReader, types.NamespacedName{Namespace: srv.Namespace, Name: server.JobNetworkPolicyName(srv)}, np)
	if err != nil || !found || !metav1.IsControlledBy(np, srv) || np.Annotations[queue.AnnotationRestoreHold] != string(rs.UID) {
		return false, err
	}
	pod, err := workload.ServerPod(ctx, r.APIReader, srv)
	return pod == nil, err
}

func (r *Reconciler) complete(ctx context.Context, rs *v1alpha1.MinecraftRestore) (ctrl.Result, error) {
	if err := r.deleteReplaced(ctx, rs); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.cleanupJob(ctx, rs); err != nil {
		return ctrl.Result{}, err
	}
	rs.Status.Phase = v1alpha1.OperationCompleted
	rs.Status.CompletionTime = new(metav1.Now())
	kube.SetCondition(&rs.Status.Conditions, rs.Generation, v1alpha1.RestoreConditionSucceeded, metav1.ConditionTrue, "Completed",
		"the server runs on the restored data")
	return ctrl.Result{}, r.Status().Update(ctx, rs)
}

// rollback undoes a restore that ends before its commit: it deletes the
// restore's Job and request Secret, its unstarted safety backup, and its
// volume, unless an uncached read shows the server runs on it after all.
func (r *Reconciler) rollback(ctx context.Context, rs *v1alpha1.MinecraftRestore) error {
	if err := r.cancelSafetyBackup(ctx, rs); err != nil {
		return err
	}
	if err := r.cleanupJob(ctx, rs); err != nil {
		return err
	}
	claim, err := ownClaim(ctx, r.APIReader, rs)
	if err != nil || claim == nil {
		return err
	}
	srv := &v1alpha1.MinecraftServer{}
	found, err := kube.Get(ctx, r.Client, types.NamespacedName{Namespace: rs.Namespace, Name: string(rs.Spec.ServerName)}, srv)
	if err != nil {
		return err
	}
	if found && srv.UID == types.UID(rs.Spec.ServerUID) {
		vol, err := workload.Volumes(ctx, r.APIReader, srv)
		switch {
		case errors.Is(err, workload.ErrAmbiguousClaim):
			return nil
		case err != nil:
			return err
		}
		// Without a StatefulSet the volume's name proves nothing: a first
		// volume is committed once its world is recorded.
		if claim.Name == vol.Claim && (vol.StatefulSet != nil || vol.Initialized()) {
			return nil
		}
	}
	return client.IgnoreNotFound(r.Delete(ctx, claim, client.Preconditions{UID: &claim.UID}))
}

func (r *Reconciler) cleanupJob(ctx context.Context, rs *v1alpha1.MinecraftRestore) error {
	return job.Delete(ctx, r.Client, r.APIReader, rs.Namespace, JobName(rs), string(rs.UID))
}

// finalize rolls back a restore that was deleted before its commit, and
// cleans up after one deleted after it.
func (r *Reconciler) finalize(ctx context.Context, rs *v1alpha1.MinecraftRestore) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(rs, restoreFinalizer) {
		return ctrl.Result{}, nil
	}
	if err := r.cancelSafetyBackup(ctx, rs); err != nil {
		return ctrl.Result{}, err
	}
	if rs.Status.Phase == v1alpha1.OperationRunning {
		// Without its server nothing runs on the restore's volume, and the
		// server's finalizer deleted its volumes after its final backup.
		committed := false
		srv := &v1alpha1.MinecraftServer{}
		found, err := kube.Get(ctx, r.Client, types.NamespacedName{Namespace: rs.Namespace, Name: string(rs.Spec.ServerName)}, srv)
		if err != nil {
			return ctrl.Result{}, err
		}
		if found && srv.UID == types.UID(rs.Spec.ServerUID) {
			if committed, err = r.committed(ctx, rs, srv); err != nil {
				return ctrl.Result{}, err
			}
		}
		if committed {
			if err := r.deleteReplaced(ctx, rs); err != nil {
				return ctrl.Result{}, err
			}
			if err := r.cleanupJob(ctx, rs); err != nil {
				return ctrl.Result{}, err
			}
		} else if err := r.rollback(ctx, rs); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{}, kube.SetFinalizer(ctx, r.Client, rs, restoreFinalizer, false)
}

func (r *Reconciler) progress(ctx context.Context, rs *v1alpha1.MinecraftRestore, reason, msg string) error {
	before := rs.Status.DeepCopy()
	if rs.Status.Phase == "" {
		rs.Status.Phase = v1alpha1.OperationPending
	}
	rs.Status.ObservedGeneration = rs.Generation
	kube.SetCondition(&rs.Status.Conditions, rs.Generation, v1alpha1.RestoreConditionSucceeded, metav1.ConditionUnknown, reason, msg)
	if equality.Semantic.DeepEqual(before, &rs.Status) {
		return nil
	}
	return r.Status().Update(ctx, rs)
}

// fail ends a restore before its commit, after its rollback. A running rs
// records the failure in its condition first, so passes that retry the
// rollback or the Failed write keep its reason.
func (r *Reconciler) fail(ctx context.Context, rs *v1alpha1.MinecraftRestore, reason, msg string) error {
	if rs.Status.Phase == v1alpha1.OperationRunning {
		before := rs.Status.DeepCopy()
		kube.SetCondition(&rs.Status.Conditions, rs.Generation, v1alpha1.RestoreConditionSucceeded, metav1.ConditionFalse, reason, msg)
		if !equality.Semantic.DeepEqual(before, &rs.Status) {
			if err := r.Status().Update(ctx, rs); err != nil {
				return err
			}
		}
	}
	if err := r.rollback(ctx, rs); err != nil {
		return err
	}
	rs.Status.Phase = v1alpha1.OperationFailed
	rs.Status.CompletionTime = new(metav1.Now())
	rs.Status.ObservedGeneration = rs.Generation
	kube.SetCondition(&rs.Status.Conditions, rs.Generation, v1alpha1.RestoreConditionSucceeded, metav1.ConditionFalse, reason, msg)
	return r.Status().Update(ctx, rs)
}

var restoreGVK = v1alpha1.SchemeGroupVersion.WithKind("MinecraftRestore")

func JobName(rs *v1alpha1.MinecraftRestore) string {
	return "qumine-restore-" + string(rs.UID)[:13]
}
