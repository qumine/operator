// Package restore reconciles MinecraftRestores: it holds the server, takes
// the safety backup, fills a new volume, checks the world it holds, and
// commits by switching the server to it or rolls back.
package restore

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	agentv1 "github.com/qumine/operator/api/agent/v1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/job"
	"github.com/qumine/operator/kube"
	"github.com/qumine/operator/queue"
	"github.com/qumine/operator/resolve"
	"github.com/qumine/operator/sandbox"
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

const uidIndex = "metadata.uid"

// Indexes are the restore indexes Reconciler reads.
var Indexes = []kube.Index{
	{Object: &v1alpha1.MinecraftRestore{}, Field: uidIndex, Extract: func(o client.Object) []string { return []string{string(o.GetUID())} }},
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

	var backup *v1alpha1.MinecraftBackup
	if src := rs.Spec.Source.Backup; src != nil {
		backup = &v1alpha1.MinecraftBackup{}
		if err := r.Get(ctx, types.NamespacedName{Namespace: rs.Namespace, Name: string(src.Name)}, backup); apierrors.IsNotFound(err) {
			return ctrl.Result{}, r.fail(ctx, &rs, v1alpha1.RestoreReasonBackupNotFound, fmt.Sprintf("MinecraftBackup %q does not exist", src.Name))
		} else if err != nil {
			return ctrl.Result{}, err
		}
		if string(backup.UID) != string(src.UID) {
			return ctrl.Result{}, r.fail(ctx, &rs, v1alpha1.RestoreReasonBackupUIDMismatch, "the backup was deleted and recreated")
		}
		if backup.Status.Phase != v1alpha1.OperationCompleted {
			return ctrl.Result{}, r.fail(ctx, &rs, v1alpha1.RestoreReasonBackupNotComplete, "the backup did not complete")
		}
	}

	if dim := rs.Spec.ResetDimension; dim != "" {
		if (dim != "nether" && dim != "end") || backup == nil || backup.Status.ObjectStore == nil || backup.Status.VolumeSnapshot != nil ||
			rs.Spec.ExpectedSelection != "" || !queue.WantsSafetyBackup(&rs) || srv.Spec.Software.Type == v1alpha1.SoftwareBedrock || srv.Spec.Software.Type == v1alpha1.SoftwarePumpkin {
			return ctrl.Result{}, r.fail(ctx, &rs, v1alpha1.RestoreReasonIncompatibleSoftware, "Terrain resets require a Java world archive and a safety backup.")
		}
	}
	if rs.Status.Phase == "" || rs.Status.Phase == v1alpha1.OperationPending {
		turn, waitingFor, err := queue.Admit(ctx, r.Client, r.APIReader, srv, &rs)
		if err != nil {
			return ctrl.Result{}, err
		}
		if !turn {
			return ctrl.Result{RequeueAfter: 10 * time.Second}, r.progress(ctx, &rs, "Pending", "waiting for "+waitingFor)
		}
		if reason, msg, err := startProblem(ctx, r.Client, &rs, srv, class, backup); err != nil {
			return ctrl.Result{}, err
		} else if reason != "" {
			return ctrl.Result{}, r.fail(ctx, &rs, reason, msg)
		}
		rs.Status.Phase = v1alpha1.OperationRunning
		rs.Status.StartTime = new(metav1.Now())
		kube.SetCondition(&rs.Status.Conditions, rs.Generation, v1alpha1.RestoreConditionSucceeded, metav1.ConditionUnknown, "Stopping", "stopping the server")
		rs.Status.ObservedGeneration = rs.Generation
		return ctrl.Result{RequeueAfter: time.Second}, r.Status().Update(ctx, &rs)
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
		sb, err := r.safetyBackup(ctx, &rs, srv)
		if errors.Is(err, errNotSafetyBackup) {
			return ctrl.Result{}, r.fail(ctx, &rs, v1alpha1.RestoreReasonSafetyBackupFailed, err.Error())
		}
		if kube.Refused(err) {
			return ctrl.Result{}, r.fail(ctx, &rs, v1alpha1.RestoreReasonSafetyBackupFailed, "the safety backup could not be created: "+err.Error())
		}
		if err != nil {
			return ctrl.Result{}, err
		}
		switch sb.Status.Phase {
		case v1alpha1.OperationFailed:
			return ctrl.Result{}, r.fail(ctx, &rs, v1alpha1.RestoreReasonSafetyBackupFailed, "the safety backup failed")
		case v1alpha1.OperationCompleted:
			if rs.Status.SafetyBackup == nil {
				rs.Status.SafetyBackup = &v1alpha1.BackupReferenceStatus{Name: v1alpha1.ObjectName(sb.Name), UID: v1alpha1.UID(sb.UID), CompletionTime: sb.Status.CompletionTime}
				return ctrl.Result{RequeueAfter: time.Second}, r.Status().Update(ctx, &rs)
			}
		default:
			return ctrl.Result{RequeueAfter: 5 * time.Second}, r.progress(ctx, &rs, "SafetyBackup", "taking the safety backup")
		}
	}

	if rs.Spec.ResetDimension != "" && rs.Status.SafetyBackup == nil {
		return ctrl.Result{}, r.fail(ctx, &rs, v1alpha1.RestoreReasonSafetyBackupFailed, "A terrain reset needs a safety backup of the initialized world.")
	}
	// The old volume stays untouched until the commit.
	claim, world, finished, err := r.fill(ctx, &rs, srv, vol, class, backup)
	if err != nil || !finished {
		return ctrl.Result{RequeueAfter: 5 * time.Second}, err
	}

	// Commit, from uncached reads and only while the volume is the filled
	// claim (by UID): record the world on it, then switch the StatefulSet.
	// With no StatefulSet the record commits a first volume, one the server
	// selects while no other holds a world (a cascade may have deleted it).
	key, filled := client.ObjectKeyFromObject(claim), claim.UID
	if claim, err = r.filledClaim(ctx, &rs, key, filled); err != nil {
		return ctrl.Result{}, err
	} else if claim == nil {
		return ctrl.Result{}, r.fail(ctx, &rs, v1alpha1.RestoreReasonDownloadFailed, msgVolumeReplaced)
	}
	sts := &appsv1.StatefulSet{}
	found, err := kube.Get(ctx, r.APIReader, types.NamespacedName{Namespace: srv.Namespace, Name: workload.StatefulSetName(srv)}, sts)
	if err != nil {
		return ctrl.Result{}, err
	}
	if found && (!metav1.IsControlledBy(sts, srv) || !sts.DeletionTimestamp.IsZero()) {
		// A previous server's, or one a foreground cascade deletes.
		return ctrl.Result{RequeueAfter: 5 * time.Second}, r.progress(ctx, &rs, "Restoring", "waiting for the server's old StatefulSet to be deleted")
	}
	// The switch below patches this read of the StatefulSet under its
	// resourceVersion: a scale-up in between makes it conflict.
	cur := sts
	if !found {
		cur = nil
	}
	if rs.Spec.ExpectedSelection != "" {
		ok, err := r.matchesRecovery(ctx, &rs, srv, backup)
		if err != nil {
			return ctrl.Result{}, err
		}
		if !ok {
			return ctrl.Result{}, r.fail(ctx, &rs, v1alpha1.RestoreReasonIncompatibleSoftware, "The backup, selection or approved runtime changed during recovery. The original volume was kept.")
		}
	}
	if reason, msg, err := r.checkSoftware(ctx, srv, class, cur, world); err != nil {
		return ctrl.Result{}, err
	} else if reason != "" {
		return ctrl.Result{}, r.fail(ctx, &rs, reason, msg)
	}
	if idle, err := workload.Idle(ctx, r.APIReader, srv, cur); err != nil {
		return ctrl.Result{}, err
	} else if !idle {
		return ctrl.Result{RequeueAfter: 2 * time.Second}, r.progress(ctx, &rs, "Stopping", "stopping the server")
	}
	if !found {
		if msg, err := r.firstVolumeProblem(ctx, srv, claim.Name); err != nil {
			return ctrl.Result{}, err
		} else if msg != "" {
			return ctrl.Result{}, r.fail(ctx, &rs, v1alpha1.RestoreReasonServerNotFound, msg)
		}
	}
	receipt := resolve.PreparedSelection(rs.Spec.ExpectedSelection, string(rs.Spec.ExpectedPackImportClaim))
	if err := r.recordWorld(ctx, claim, world, backup, receipt); err != nil {
		return ctrl.Result{}, err
	}
	if current := sts.Annotations[workload.AnnotationVolume]; found && current != claim.Name && (claim.Name != workload.PVCName(srv) || current != "") {
		if cur, err := r.filledClaim(ctx, &rs, key, filled); err != nil {
			return ctrl.Result{}, err
		} else if cur == nil {
			return ctrl.Result{}, r.fail(ctx, &rs, v1alpha1.RestoreReasonDownloadFailed, msgVolumeReplaced)
		}
		if rs.Spec.ExpectedPackImportClaim != "" {
			ok, err := r.matchesRecovery(ctx, &rs, srv, backup)
			if err != nil {
				return ctrl.Result{}, err
			}
			if !ok {
				return ctrl.Result{}, r.fail(ctx, &rs, v1alpha1.RestoreReasonIncompatibleSoftware, "The server ZIP source changed before the volume switch. The original volume was kept.")
			}
		}
		if err := kube.PatchAnnotations(ctx, r.Client, sts, func(annotations map[string]string) {
			annotations[workload.AnnotationVolume] = claim.Name
		}); err != nil {
			return ctrl.Result{}, fmt.Errorf("switching the server to the restored volume: %w", err)
		}
	}
	return r.complete(ctx, &rs)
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

// snapshotRestoreSize is the smallest volume a snapshot backup fills (the
// snapshot's restoreSize): CSI binds no smaller claim.
func snapshotRestoreSize(backup *v1alpha1.MinecraftBackup) resource.Quantity {
	return *resource.NewQuantity(backup.Status.SizeBytes, resource.BinarySI)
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

// filledClaim reads the restore's volume uncached: the claim of UID filled,
// nil when it was deleted or another took its name.
func (r *Reconciler) filledClaim(ctx context.Context, rs *v1alpha1.MinecraftRestore, key types.NamespacedName, filled types.UID) (*corev1.PersistentVolumeClaim, error) {
	claim := &corev1.PersistentVolumeClaim{}
	found, err := kube.Get(ctx, r.APIReader, key, claim)
	if err != nil || !found || claim.UID != filled || !createdFor(claim, rs) || !claim.DeletionTimestamp.IsZero() {
		return nil, err
	}
	return claim, nil
}

// committed reads the commit point uncached: the server's active volume is
// the restore's, with its world recorded. An ambiguous one is not.
func (r *Reconciler) committed(ctx context.Context, rs *v1alpha1.MinecraftRestore, srv *v1alpha1.MinecraftServer) (bool, error) {
	vol, err := workload.Volumes(ctx, r.APIReader, srv)
	if errors.Is(err, workload.ErrAmbiguousClaim) {
		return false, nil
	}
	return vol.PVC != nil && createdFor(vol.PVC, rs) && vol.Initialized(), err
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

// deleteReplaced deletes the server's other data volumes once an uncached
// read shows it runs on the restored one. A server that is gone deletes its
// volumes itself.
func (r *Reconciler) deleteReplaced(ctx context.Context, rs *v1alpha1.MinecraftRestore) error {
	srv := &v1alpha1.MinecraftServer{}
	found, err := kube.Get(ctx, r.Client, types.NamespacedName{Namespace: rs.Namespace, Name: string(rs.Spec.ServerName)}, srv)
	if err != nil || !found || srv.UID != types.UID(rs.Spec.ServerUID) {
		return err
	}
	vol, err := workload.Volumes(ctx, r.APIReader, srv)
	if err != nil {
		return err
	}
	if vol.PVC == nil || !createdFor(vol.PVC, rs) {
		logf.FromContext(ctx).Info("keeping the replaced volumes: the server does not run on the restored one", "active", vol.Claim)
		return nil
	}
	// Class and StatefulSet updates cannot share a Kubernetes transaction.
	// If revocation raced the switch, keep the previous PVC for recovery.
	if pin := rs.Spec.ExpectedPackImportClaim; pin != "" {
		var live v1alpha1.MinecraftServer
		if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(srv), &live); err != nil {
			return client.IgnoreNotFound(err)
		}
		if live.UID != srv.UID {
			return nil
		}
		class, _, err := serverclass.Resolve(ctx, r.APIReader, &live)
		if err != nil {
			return err
		}
		if class == nil || class.Spec.PackImportClaim != pin {
			logf.FromContext(ctx).Info("keeping the previous volumes after a ZIP import grant changed", "server", srv.Name)
			return nil
		}
	}
	for i := range vol.PVCs {
		if p := &vol.PVCs[i]; p.Name != vol.Claim && p.DeletionTimestamp.IsZero() {
			if err := r.Delete(ctx, p, client.Preconditions{UID: &p.UID}); client.IgnoreNotFound(err) != nil {
				return err
			}
		}
	}
	return nil
}

var errNotSafetyBackup = errors.New("not the safety backup of this restore")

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

func (r *Reconciler) fill(ctx context.Context, rs *v1alpha1.MinecraftRestore, srv *v1alpha1.MinecraftServer, vol workload.Volume,
	class *v1alpha1.MinecraftServerClass, backup *v1alpha1.MinecraftBackup) (*corev1.PersistentVolumeClaim, v1alpha1.WorldStatus, bool, error) {
	var world v1alpha1.WorldStatus
	claim, err := ownClaim(ctx, r.Client, rs)
	if err != nil {
		return nil, world, false, err
	}
	jobName := JobName(rs)
	started, err := kube.Get(ctx, r.Client, types.NamespacedName{Namespace: rs.Namespace, Name: jobName}, &batchv1.Job{})
	if err != nil {
		return nil, world, false, err
	}
	// The Job is created only once the cache shows the claim, so a claim
	// missing after that is the filled volume, deleted.
	if claim == nil && started || claim != nil && !claim.DeletionTimestamp.IsZero() {
		return nil, world, false, r.fail(ctx, rs, v1alpha1.RestoreReasonDownloadFailed, "the restore's volume was deleted during the restore")
	}

	fromSnapshot := backup != nil && backup.Status.VolumeSnapshot != nil
	// CSI fills the volume from the snapshot's name when it provisions it,
	// at any time until the claim shows Bound: only reads through that pass
	// prove the snapshot was the backup's.
	if fromSnapshot {
		if reason, msg, err := r.snapshotProblem(ctx, backup); err != nil {
			return nil, world, false, err
		} else if reason != "" {
			return nil, world, false, r.fail(ctx, rs, reason, msg)
		}
	}
	if claim == nil {
		return nil, world, false, r.createClaim(ctx, rs, srv, vol, class, backup)
	}
	// A snapshot fills only a claim provisioned from it; a claim's data
	// source cannot change.
	if ds := claim.Spec.DataSource; fromSnapshot && (ds == nil || ptr.Deref(ds.APIGroup, "") != kube.VolumeSnapshotGVK.Group ||
		ds.Kind != kube.VolumeSnapshotGVK.Kind || ds.Name != string(backup.Status.VolumeSnapshot.Name)) {
		return nil, world, false, r.fail(ctx, rs, v1alpha1.RestoreReasonDownloadFailed, msgVolumeReplaced)
	}
	if !started {
		// A restore writes only into a volume the server does not run on.
		active, err := workload.Volumes(ctx, r.APIReader, srv)
		if err != nil {
			return nil, world, false, err
		}
		if active.StatefulSet != nil && active.Claim == claim.Name {
			return nil, world, false, r.fail(ctx, rs, v1alpha1.RestoreReasonDownloadFailed,
				fmt.Sprintf("PersistentVolumeClaim %q is the server's active volume", claim.Name))
		}
	}

	if rs.Spec.Source.NewWorld != nil || fromSnapshot {
		// A restore Job's success proves its volume was provisioned. These
		// volumes have none, and the old volume stays until they are bound.
		if claim.Status.Phase != corev1.ClaimBound {
			return nil, world, false, r.provision(ctx, rs, srv, class, vol, claim)
		}
		// A reset's world is empty, which any software may open.
		if fromSnapshot && backup.Status.Runtime != nil {
			world = v1alpha1.WorldStatus{SoftwareType: backup.Status.Runtime.Type, DataVersion: backup.Status.Runtime.DataVersion}
		}
		return claim, world, true, nil
	}

	if !started {
		if failed, err := r.createRestoreRequest(ctx, rs, srv, claim, backup, jobName); err != nil || failed {
			return nil, world, false, err
		}
	}
	image, err := job.Image(ctx, r.Client, srv, class)
	if err != nil {
		return nil, world, false, err
	}
	settings, err := job.PodSettingsFor(ctx, r.Client, class, vol)
	if err != nil {
		return nil, world, false, err
	}
	restoreJob := job.Agent(job.Input{
		Name: jobName, Namespace: rs.Namespace, Owner: rs, OwnerKind: restoreGVK,
		ServerUID: string(srv.UID), Server: srv.Name, Operation: string(rs.UID),
		Image: image, ClaimName: claim.Name, ClaimUID: string(claim.UID), RequestSecret: jobName,
		CABundle: sandbox.NamespaceCABundle(r.CABundle), PodSettings: settings,
	})
	state, msg, err := job.Ensure(ctx, r.Client, r.APIReader, restoreJob, time.Now())
	switch {
	case err != nil:
		return nil, world, false, err
	case state == job.Running:
		return nil, world, false, r.progress(ctx, rs, "Restoring", "downloading and extracting the data")
	case state == job.Failed:
		var res agentv1.JobResult
		_ = json.Unmarshal([]byte(msg), &res)
		reason := v1alpha1.RestoreReasonDownloadFailed
		if strings.Contains(strings.ToLower(res.Message), "checksum") {
			reason = v1alpha1.RestoreReasonChecksumMismatch
		}
		return nil, world, false, r.fail(ctx, rs, reason, "the restore Job failed: "+cmp.Or(res.Message, msg, job.NoResult))
	}
	var res agentv1.JobResult
	if err := json.Unmarshal([]byte(msg), &res); err != nil || res.Phase != agentv1.PhaseSucceeded || res.Restore == nil {
		return nil, world, false, r.fail(ctx, rs, v1alpha1.RestoreReasonDownloadFailed, "the restore Job "+job.Unsucceeded(res))
	}
	// Older images may ignore the optional field. Never commit an
	// unacknowledged reset or a reset the customer did not request.
	if res.Restore.ResetDimension != rs.Spec.ResetDimension {
		return nil, world, false, r.fail(ctx, rs, v1alpha1.RestoreReasonDownloadFailed, "The restore job did not confirm the requested terrain. The original volume was kept.")
	}
	// A backup tells Paper's forks apart, which the files cannot; the files
	// can hold a newer world than the backup recorded.
	world = v1alpha1.WorldStatus{SoftwareType: v1alpha1.SoftwareType(res.Restore.World.SoftwareType), DataVersion: res.Restore.World.DataVersion}
	if backup != nil && backup.Status.Runtime != nil {
		if rs.Spec.ExpectedSelection != "" && world.SoftwareType != "" && !resolve.CompatibleSoftware(world.SoftwareType, backup.Status.Runtime.Type) {
			return nil, world, false, r.fail(ctx, rs, v1alpha1.RestoreReasonIncompatibleSoftware,
				fmt.Sprintf("The archive contains a %s world that the saved %s runtime cannot open. The original volume was kept.", world.SoftwareType, backup.Status.Runtime.Type))
		}
		world.SoftwareType = cmp.Or(backup.Status.Runtime.Type, world.SoftwareType)
		world.DataVersion = max(world.DataVersion, backup.Status.Runtime.DataVersion)
	}
	return claim, world, true, nil
}

// restoreClaimNames are the names a restore's volume can have: a new
// server's first volume, or a volume beside the active one.
func restoreClaimNames(rs *v1alpha1.MinecraftRestore) (first, beside string) {
	first = workload.PVCName(&v1alpha1.MinecraftServer{Name: string(rs.Spec.ServerName)})
	return first, first + "-" + string(rs.UID)[:8]
}

// createdFor reports whether the operator created claim for rs. Users can
// write a restore's metadata, so it never names the volume a restore
// writes into, records a world on or switches the server to.
func createdFor(claim *corev1.PersistentVolumeClaim, rs *v1alpha1.MinecraftRestore) bool {
	return claim.Labels[kube.LabelOperation] == string(rs.UID) && claim.Labels[v1alpha1.LabelServerUID] == string(rs.Spec.ServerUID)
}

// ownClaim returns the volume the operator created for rs, nil when there
// is none.
func ownClaim(ctx context.Context, c client.Reader, rs *v1alpha1.MinecraftRestore) (*corev1.PersistentVolumeClaim, error) {
	first, beside := restoreClaimNames(rs)
	for _, name := range []string{first, beside} {
		claim := &corev1.PersistentVolumeClaim{}
		found, err := kube.Get(ctx, c, types.NamespacedName{Namespace: rs.Namespace, Name: name}, claim)
		if err != nil {
			return nil, err
		}
		if found && createdFor(claim, rs) {
			return claim, nil
		}
	}
	return nil, nil
}

// createClaim creates the restore's volume: as large as the old one (or
// the spec, when larger) and its snapshot's restore size, with its
// StorageClass.
func (r *Reconciler) createClaim(ctx context.Context, rs *v1alpha1.MinecraftRestore, srv *v1alpha1.MinecraftServer, vol workload.Volume,
	class *v1alpha1.MinecraftServerClass, backup *v1alpha1.MinecraftBackup) error {
	first, name := restoreClaimNames(rs)
	if vol.StatefulSet == nil && len(vol.PVCs) == 0 {
		// A new server's first volume, unless an earlier attempt's, or a
		// previous server's, is still being deleted.
		found, err := kube.Get(ctx, r.Client, types.NamespacedName{Namespace: rs.Namespace, Name: first}, &corev1.PersistentVolumeClaim{})
		if err != nil {
			return err
		}
		if !found {
			name = first
		}
	}
	size, sc := workload.Limit(srv, vol), (*string)(class.Spec.StorageClassName)
	if vol.PVC != nil {
		sc = vol.PVC.Spec.StorageClassName
	}
	fromSnapshot := backup != nil && backup.Status.VolumeSnapshot != nil
	if fromSnapshot {
		if need := snapshotRestoreSize(backup); need.Cmp(size) > 0 {
			size = need
		}
	}
	claim := workload.PersistentVolumeClaim(srv, size, sc)
	claim.Name = name
	claim.Labels[kube.LabelOperation] = string(rs.UID)
	if nw := rs.Spec.Source.NewWorld; nw != nil {
		raw, err := json.Marshal(nw)
		if err != nil {
			return err
		}
		claim.Annotations = map[string]string{workload.AnnotationNewWorld: string(raw)}
	}
	if fromSnapshot {
		claim.Spec.DataSource = &corev1.TypedLocalObjectReference{APIGroup: new(kube.VolumeSnapshotGVK.Group), Kind: kube.VolumeSnapshotGVK.Kind,
			Name: string(backup.Status.VolumeSnapshot.Name)}
	}
	err := r.Create(ctx, claim)
	if apierrors.IsAlreadyExists(err) {
		// The cache may not show the claim created by an earlier pass yet.
		cur := &corev1.PersistentVolumeClaim{}
		if found, err := kube.Get(ctx, r.APIReader, client.ObjectKeyFromObject(claim), cur); err != nil || !found || createdFor(cur, rs) {
			return err
		}
		return r.fail(ctx, rs, v1alpha1.RestoreReasonDownloadFailed, fmt.Sprintf("PersistentVolumeClaim %q exists but was not created for this restore", name))
	}
	if err != nil {
		return fmt.Errorf("creating the restore volume: %w", err)
	}
	return r.progress(ctx, rs, "Restoring", "restoring into a new volume")
}

// snapshotProblem reports, from an uncached read, why a snapshot backup's
// VolumeSnapshot can no longer fill a volume: it is gone, or another one
// took its name.
func (r *Reconciler) snapshotProblem(ctx context.Context, backup *v1alpha1.MinecraftBackup) (reason, msg string, err error) {
	ref := backup.Status.VolumeSnapshot
	snap := &unstructured.Unstructured{}
	snap.SetGroupVersionKind(kube.VolumeSnapshotGVK)
	found, err := kube.Get(ctx, r.APIReader, types.NamespacedName{Namespace: backup.Namespace, Name: string(ref.Name)}, snap)
	switch {
	case meta.IsNoMatchError(err):
		return v1alpha1.RestoreReasonBackupNotFound, "the VolumeSnapshot API (snapshot.storage.k8s.io/v1) is not installed", nil
	case err != nil:
		return "", "", err
	case !found:
		return v1alpha1.RestoreReasonBackupNotFound, fmt.Sprintf("the backup's VolumeSnapshot %q does not exist", ref.Name), nil
	case string(snap.GetUID()) != string(ref.UID):
		return v1alpha1.RestoreReasonBackupUIDMismatch, "the backup's VolumeSnapshot was deleted and recreated", nil
	}
	return "", "", nil
}

// provision has a Pod use the claim: storage that binds on first use
// provisions a volume only for a Pod.
func (r *Reconciler) provision(ctx context.Context, rs *v1alpha1.MinecraftRestore, srv *v1alpha1.MinecraftServer,
	class *v1alpha1.MinecraftServerClass, vol workload.Volume, claim *corev1.PersistentVolumeClaim) error {
	image, err := job.Image(ctx, r.Client, srv, class)
	if err != nil {
		return err
	}
	settings, err := job.PodSettingsFor(ctx, r.Client, class, vol)
	if err != nil {
		return err
	}
	bindJob := job.Bind(job.Input{
		Name: JobName(rs), Namespace: rs.Namespace, Owner: rs, OwnerKind: restoreGVK,
		ServerUID: string(srv.UID), Server: srv.Name, Operation: string(rs.UID),
		Image: image, ClaimName: claim.Name, PodSettings: settings,
	})
	state, msg, err := job.Ensure(ctx, r.Client, r.APIReader, bindJob, time.Now())
	if err != nil {
		return err
	}
	if state == job.Failed {
		// Its Pod is gone, so storage that binds on first use never binds.
		return r.fail(ctx, rs, v1alpha1.RestoreReasonDownloadFailed, "provisioning the restored volume failed: "+cmp.Or(msg, "the Job failed"))
	}
	return r.progress(ctx, rs, "Restoring", "waiting for the restored volume to be provisioned")
}

// createRestoreRequest signs the download URL once, for the request Secret,
// or fails the restore when the backup's location is gone.
func (r *Reconciler) createRestoreRequest(ctx context.Context, rs *v1alpha1.MinecraftRestore, srv *v1alpha1.MinecraftServer,
	claim *corev1.PersistentVolumeClaim, backup *v1alpha1.MinecraftBackup, name string) (failed bool, err error) {
	req := agentv1.RestoreRequest{ResetDimension: rs.Spec.ResetDimension, MaxBytes: claim.Spec.Resources.Requests.Storage().Value()}
	if backup != nil {
		loc := &v1alpha1.MinecraftBackupLocation{}
		found, err := kube.Get(ctx, r.Client, types.NamespacedName{Name: string(backup.Status.LocationName)}, loc)
		if err != nil {
			return false, err
		}
		if !found {
			return true, r.fail(ctx, rs, v1alpha1.RestoreReasonNoBackupLocation, fmt.Sprintf("the backup's location %q does not exist", backup.Status.LocationName))
		}
		store, err := r.Stores(ctx, loc)
		if err != nil {
			return false, err
		}
		u, err := store.PresignGet(ctx, backup.Status.ObjectStore.Key, downloadURLTTL)
		if err != nil {
			return false, err
		}
		req.URL, req.Checksum = u, string(backup.Status.ObjectStore.Checksum)
	} else {
		req.URL, req.Checksum = string(rs.Spec.Source.Archive.URL), string(rs.Spec.Source.Archive.Checksum)
	}
	labels := job.PodLabels(string(srv.UID), srv.Name, string(rs.UID))
	secret, err := job.RequestSecret(name, rs.Namespace, rs, restoreGVK, labels, agentv1.JobRequest{Restore: &req})
	if err != nil {
		return false, err
	}
	if err := r.Create(ctx, secret); err != nil && !apierrors.IsAlreadyExists(err) {
		return false, err
	}
	return false, nil
}

// checkSoftware fails a restore whose world the server could not open: it
// starts spec.software's runtime, or the applied one while spec.software is
// held back (a deprecated or removed version, say). A server that starts
// nothing until spec.software is corrected has the correction checked.
func (r *Reconciler) checkSoftware(ctx context.Context, srv *v1alpha1.MinecraftServer, class *v1alpha1.MinecraftServerClass,
	sts *appsv1.StatefulSet, world v1alpha1.WorldStatus) (reason, msg string, err error) {
	sw := srv.Spec.Software
	if world.SoftwareType != "" && !resolve.CompatibleSoftware(world.SoftwareType, sw.Type) {
		return v1alpha1.RestoreReasonIncompatibleSoftware,
			fmt.Sprintf("the restored world was saved by %s, which %s cannot open; set spec.software to it first", world.SoftwareType, sw.Type), nil
	}
	catalog := &v1alpha1.MinecraftRuntimeCatalog{}
	found, err := kube.GetReadOnly(ctx, r.Client, types.NamespacedName{Name: string(class.Spec.CatalogName)}, catalog)
	if err != nil {
		return "", "", err
	}
	if !found {
		// Only the applied runtime can start without the catalog.
		catalog = &v1alpha1.MinecraftRuntimeCatalog{Name: string(class.Spec.CatalogName)}
	}
	var applied *resolve.Applied
	if sts != nil {
		if applied, _, err = server.AppliedConfig(ctx, r.APIReader, srv, sts); err != nil {
			return "", "", err
		}
	}
	rt, held, starts := resolve.SelectRuntime(resolve.Input{Server: srv, Class: class, Catalog: catalog, Applied: applied})
	if !starts {
		return "", "", nil
	}
	kept := ""
	if held != nil {
		kept = ", which the server keeps while spec.software is held back: " + held.Message
	}
	if world.SoftwareType != "" && !resolve.CompatibleSoftware(world.SoftwareType, rt.Type) {
		return v1alpha1.RestoreReasonIncompatibleSoftware,
			fmt.Sprintf("the restored world was saved by %s, which %s %s cannot open%s", world.SoftwareType, rt.Type, rt.Version, kept), nil
	}
	if world.DataVersion > rt.DataVersion {
		return v1alpha1.RestoreReasonDowngradeRejected,
			fmt.Sprintf("the restored world has data version %d, newer than %s %s (%d)%s", world.DataVersion, rt.Type, rt.Version, rt.DataVersion, kept), nil
	}
	return "", "", nil
}

// recordWorld records the world on claim as read, never on a claim that
// took its name since.
func (r *Reconciler) recordWorld(ctx context.Context, claim *corev1.PersistentVolumeClaim, world v1alpha1.WorldStatus, backup *v1alpha1.MinecraftBackup, prepared string) error {
	return kube.PatchAnnotations(ctx, r.Client, claim, func(annotations map[string]string) {
		delete(annotations, workload.AnnotationPreparedSelection)
		if prepared != "" {
			annotations[workload.AnnotationPreparedSelection] = prepared
		}
		delete(annotations, workload.AnnotationSelection)
		if backup != nil && backup.Status.ContentSHA256 != "" && backup.Status.Runtime != nil {
			saved := workload.Selection{Runtime: *backup.Status.Runtime, ContentSHA256: backup.Status.ContentSHA256}
			annotations[workload.AnnotationSelection] = saved.Encode()
		}
		annotations[workload.AnnotationDataInitializedTime] = time.Now().UTC().Format(time.RFC3339)
		if world.SoftwareType != "" || world.DataVersion > 0 {
			annotations[workload.AnnotationWorldSoftwareType] = string(world.SoftwareType)
			annotations[workload.AnnotationWorldDataVersion] = strconv.Itoa(int(world.DataVersion))
		} else {
			delete(annotations, workload.AnnotationWorldSoftwareType)
			delete(annotations, workload.AnnotationWorldDataVersion)
		}
	})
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

// firstVolumeProblem reports why claim cannot become the server's first
// volume, from an uncached read: another live volume holds a world, or the
// server would select another volume.
func (r *Reconciler) firstVolumeProblem(ctx context.Context, srv *v1alpha1.MinecraftServer, claim string) (string, error) {
	vol, err := workload.Volumes(ctx, r.APIReader, srv)
	if err != nil && !errors.Is(err, workload.ErrAmbiguousClaim) {
		return "", err
	}
	for _, p := range vol.PVCs {
		if p.Name != claim && p.DeletionTimestamp.IsZero() && workload.InitializedTime(&p) != nil {
			return "the server's StatefulSet was deleted during the restore, so the restored volume cannot be switched in; the server keeps its data", nil
		}
	}
	if err != nil {
		return "the restored volume cannot become the server's volume: " + err.Error(), nil
	}
	if vol.Claim != claim {
		return fmt.Sprintf("the server would start on its volume %q, not the restored one; delete that volume and restore again", vol.Claim), nil
	}
	return "", nil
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

var restoreGVK = v1alpha1.SchemeGroupVersion.WithKind("MinecraftRestore")

func JobName(rs *v1alpha1.MinecraftRestore) string {
	return "qumine-restore-" + string(rs.UID)[:13]
}

// A long download must not authorize a different choice at the swap. Use
// uncached reads here, just as for the claim and StatefulSet commit point.
func (r *Reconciler) matchesRecovery(ctx context.Context, rs *v1alpha1.MinecraftRestore, srv *v1alpha1.MinecraftServer, backup *v1alpha1.MinecraftBackup) (bool, error) {
	if !queue.WantsSafetyBackup(rs) {
		return false, nil
	}
	var cur v1alpha1.MinecraftServer
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(srv), &cur); err != nil {
		return false, err
	}
	req := cur.Spec.Recovery
	if cur.UID != srv.UID || req == nil || string(req.Name) != rs.Name || !ptr.Equal(req.Backup, rs.Spec.Source.Backup) || req.NewWorld != (rs.Spec.Source.NewWorld != nil) {
		return false, nil
	}
	hash := resolve.RequestedContentSHA256(&cur.Spec)
	if backup != nil {
		var saved v1alpha1.MinecraftBackup
		if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(backup), &saved); err != nil {
			return false, client.IgnoreNotFound(err)
		}
		if saved.UID != backup.UID || string(saved.Spec.ServerUID) != string(srv.UID) || !saved.DeletionTimestamp.IsZero() ||
			saved.Status.Phase != v1alpha1.OperationCompleted || saved.Status.Runtime == nil ||
			saved.Status.ContentSHA256 != hash || resolve.SelectionSHA256(hash, *saved.Status.Runtime) != rs.Spec.ExpectedSelection {
			return false, nil
		}
	} else if !req.NewWorld {
		return false, nil
	}
	class, _, err := serverclass.Resolve(ctx, r.APIReader, &cur)
	if err != nil || class == nil {
		return false, err
	}
	if mp := cur.Spec.Modpack; mp != nil && mp.File != "" {
		proof := cur.Status.Recovery
		if proof == nil || proof.Name != req.Name || !ptr.Equal(proof.Backup, req.Backup) ||
			proof.CheckedSelection != resolve.PreparedSelection(rs.Spec.ExpectedSelection, string(rs.Spec.ExpectedPackImportClaim)) ||
			rs.Spec.ExpectedPackImportClaim == "" || rs.Spec.ExpectedPackImportClaim != class.Spec.PackImportClaim {
			return false, nil
		}
	} else if rs.Spec.ExpectedPackImportClaim != "" {
		return false, nil
	}
	var catalog v1alpha1.MinecraftRuntimeCatalog
	if err := r.APIReader.Get(ctx, types.NamespacedName{Name: string(class.Spec.CatalogName)}, &catalog); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	rt, held, ok := resolve.SelectRuntime(resolve.Input{Server: &cur, Class: class, Catalog: &catalog})
	return ok && held == nil && resolve.SelectionSHA256(hash, rt) == rs.Spec.ExpectedSelection, nil
}
