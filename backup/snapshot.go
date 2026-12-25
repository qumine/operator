package backup

import (
	"context"
	"errors"
	"fmt"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/agent"
	"github.com/qumine/operator/kube"
	"github.com/qumine/operator/queue"
	"github.com/qumine/operator/workload"
)

const (
	// maxSavePause bounds how long a server runs without saving while its
	// snapshot is being cut.
	maxSavePause = 5 * time.Minute
	// pauseGrace is how long after maxSavePause the agent resumes saves by
	// itself, should the operator be gone.
	pauseGrace = time.Minute
	// saveStepWait bounds a pass's wait for the pause's answer, so a server
	// that does not answer holds no worker; a later pass asks again.
	saveStepWait = 30 * time.Second
	// maxCutWait bounds how long a requested snapshot may take to be cut,
	// which holds a stopped server stopped meanwhile.
	maxCutWait = 5 * time.Minute
)

// runSnapshot reads srv and loc only until the cut is recorded; after it
// they are nil.
func (r *Reconciler) runSnapshot(ctx context.Context, b *v1alpha1.MinecraftBackup, srv *v1alpha1.MinecraftServer,
	loc *v1alpha1.MinecraftBackupLocation) (ctrl.Result, error) {
	if _, err := r.RESTMapper().RESTMapping(kube.VolumeSnapshotGVK.GroupKind(), kube.VolumeSnapshotGVK.Version); meta.IsNoMatchError(err) {
		return ctrl.Result{}, r.fail(ctx, b, v1alpha1.BackupReasonUploadFailed, "the VolumeSnapshot API (snapshot.storage.k8s.io/v1) is not installed")
	} else if err != nil {
		return ctrl.Result{}, err
	}
	snap := &unstructured.Unstructured{}
	snap.SetGroupVersionKind(kube.VolumeSnapshotGVK)
	found, err := kube.Get(ctx, r.Client, types.NamespacedName{Namespace: b.Namespace, Name: b.Name}, snap)
	if err != nil {
		return ctrl.Result{}, err
	}
	if found && snap.GetLabels()[kube.LabelOperation] != string(b.UID) {
		return ctrl.Result{}, r.fail(ctx, b, v1alpha1.BackupReasonUploadFailed,
			fmt.Sprintf("VolumeSnapshot %q exists but was not created for this backup", b.Name))
	}
	if ref := b.Status.VolumeSnapshot; ref != nil && (!found || string(snap.GetUID()) != string(ref.UID)) {
		// Cut once already: a new snapshot could be cut from a server that
		// runs again.
		return ctrl.Result{}, r.fail(ctx, b, v1alpha1.BackupReasonUploadFailed, "the backup's VolumeSnapshot was deleted before it was ready")
	}
	var lease *coordinationv1.Lease
	var pause queue.SavePause
	if b.Status.VolumeSnapshot == nil {
		if lease, pause, err = r.readPause(ctx, b); err != nil {
			return ctrl.Result{}, err
		}
	}
	if found && b.Status.VolumeSnapshot == nil {
		// Until the cut is recorded, only the process whose saves were
		// paused may run: a replacement Pod or a restarted container saves
		// freely, and the cut would capture its writes halfway.
		pod, err := workload.ServerPod(ctx, r.APIReader, srv)
		if err != nil {
			return ctrl.Result{}, err
		}
		if s := workload.Session(pod); pod != nil && (s == "" || s != pause.Session) {
			return ctrl.Result{}, r.fail(ctx, b, v1alpha1.BackupReasonUploadFailed, "the server's Pod was replaced or restarted before its snapshot was cut")
		}
	}
	created, _, _ := unstructured.NestedString(snap.Object, "status", "creationTime")
	if created == "" && pauseExpired(pause) {
		return ctrl.Result{}, r.fail(ctx, b, v1alpha1.BackupReasonUploadFailed,
			fmt.Sprintf("the snapshot was not cut within %s of pausing the server's saves", maxSavePause))
	}
	if !found {
		return r.requestSnapshot(ctx, b, srv, loc, snap, lease, pause)
	}
	if created != "" {
		if res, done, err := r.confirmCut(ctx, b, snap, created, pause); done || err != nil {
			return res, err
		}
	}
	if msg, found, _ := unstructured.NestedString(snap.Object, "status", "error", "message"); found && msg != "" {
		return ctrl.Result{}, r.fail(ctx, b, v1alpha1.BackupReasonUploadFailed, "the snapshot failed: "+msg)
	}
	// The request time is recorded on the snapshot, which users cannot
	// change; readiness after the cut may take hours.
	if created == "" && b.Status.VolumeSnapshot == nil && !time.Now().Before(snap.GetCreationTimestamp().Add(maxCutWait)) {
		return ctrl.Result{}, r.fail(ctx, b, v1alpha1.BackupReasonUploadFailed,
			fmt.Sprintf("the snapshot was not cut within %s of its request", maxCutWait))
	}
	ready, _, _ := unstructured.NestedBool(snap.Object, "status", "readyToUse")
	if !ready || b.Status.VolumeSnapshot == nil {
		return ctrl.Result{RequeueAfter: backupPollInterval}, nil
	}
	b.Status.Phase = v1alpha1.OperationCompleted
	b.Status.CompletionTime = new(metav1.Now())
	b.Status.ObservedGeneration = b.Generation
	if size, found, _ := unstructured.NestedString(snap.Object, "status", "restoreSize"); found {
		if q, err := resource.ParseQuantity(size); err == nil {
			b.Status.SizeBytes = q.Value()
		}
	}
	if b.Status.ExpirationTime, err = r.expiration(ctx, b); err != nil {
		return ctrl.Result{}, err
	}
	kube.SetCondition(&b.Status.Conditions, b.Generation, v1alpha1.BackupConditionSucceeded, metav1.ConditionTrue, "Completed", "the snapshot is ready")
	return ctrl.Result{}, r.Status().Update(ctx, b)
}

// requestSnapshot creates snap from the server's volume, once it holds
// still: its agent paused saving, or nothing uses it.
func (r *Reconciler) requestSnapshot(ctx context.Context, b *v1alpha1.MinecraftBackup, srv *v1alpha1.MinecraftServer,
	loc *v1alpha1.MinecraftBackupLocation, snap *unstructured.Unstructured, lease *coordinationv1.Lease, pause queue.SavePause) (ctrl.Result, error) {
	vol, err := workload.CachedVolumes(ctx, r.Client, srv)
	if err != nil {
		return ctrl.Result{}, err
	}
	if vol.PVC == nil || !vol.PVC.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, r.fail(ctx, b, v1alpha1.BackupReasonUploadFailed, fmt.Sprintf("the server's volume %q does not exist", vol.Claim))
	}
	// Once the snapshot exists the server may stop: it is cut from the
	// volume either way.
	if b.Status.CapturedBy == v1alpha1.BackupCapturedByAgent {
		// The process recorded must be the one the pause reaches, as
		// resumeSaves reads it: a cache behind a restart names the
		// process before it.
		pod, err := workload.ServerPod(ctx, r.APIReader, srv)
		if err != nil {
			return ctrl.Result{}, err
		}
		ep, err := agent.EndpointFor(pod, r.Agents.Token(srv))
		if err != nil || !workload.Ready(pod) || workload.Session(pod) == "" {
			return ctrl.Result{}, r.fail(ctx, b, v1alpha1.BackupReasonUploadFailed, "the server stopped during the backup")
		}
		pause, err = r.pauseSaves(ctx, b, srv, lease, pod, ep)
		if errors.Is(err, errSaveUnanswered) {
			return ctrl.Result{RequeueAfter: backupPollInterval}, nil
		}
		if msg := pauseRefusal(err); msg != "" {
			return ctrl.Result{}, r.fail(ctx, b, v1alpha1.BackupReasonUploadFailed, msg)
		}
		if err != nil {
			return ctrl.Result{}, err
		}
	} else if ok, err := r.volumeAlone(ctx, srv); err != nil || !ok {
		return ctrl.Result{RequeueAfter: backupPollInterval}, err
	}
	snap.SetName(b.Name)
	snap.SetNamespace(b.Namespace)
	snap.SetLabels(map[string]string{kube.LabelManagedBy: kube.ManagedBy, v1alpha1.LabelServerUID: string(srv.UID),
		kube.LabelOperation: string(b.UID)})
	spec := map[string]any{"source": map[string]any{"persistentVolumeClaimName": vol.Claim}}
	if loc.Spec.VolumeSnapshotClassName != nil {
		spec["volumeSnapshotClassName"] = string(*loc.Spec.VolumeSnapshotClassName)
	}
	snap.Object["spec"] = spec
	switch err := r.Create(ctx, snap); {
	case kube.Refused(err) || apierrors.IsInvalid(err) || apierrors.IsBadRequest(err):
		// A quota or the location's snapshot class rejects it; retrying
		// would keep the server's saves paused.
		return ctrl.Result{}, r.fail(ctx, b, v1alpha1.BackupReasonUploadFailed, "creating the VolumeSnapshot: "+err.Error())
	case err != nil && pause.Session != "":
		// Retried until the pause's deadline, not the controller's backoff.
		logf.FromContext(ctx).Error(err, "creating the VolumeSnapshot")
	case err != nil:
		return ctrl.Result{}, fmt.Errorf("creating the VolumeSnapshot: %w", err)
	}
	return ctrl.Result{RequeueAfter: backupPollInterval}, nil
}

// confirmCut records the cut of snap, created at that time, and resumes the
// server's saves. done ends the pass until the paused process's agent
// answered that its pause still held: the snapshot counts only then.
func (r *Reconciler) confirmCut(ctx context.Context, b *v1alpha1.MinecraftBackup, snap *unstructured.Unstructured,
	created string, pause queue.SavePause) (res ctrl.Result, done bool, err error) {
	// A cut after the pause's deadline may capture writes halfway, also
	// one seen only now.
	if cut, err := time.Parse(time.RFC3339, created); err == nil && pause.Session != "" &&
		!pause.Deadline.IsZero() && !cut.Before(pause.Deadline) {
		return ctrl.Result{}, true, r.fail(ctx, b, v1alpha1.BackupReasonUploadFailed,
			fmt.Sprintf("the snapshot was not cut within %s of pausing the server's saves", maxSavePause))
	}
	if b.Status.VolumeSnapshot == nil {
		// Recorded before saves resume. The recorded cut releases the
		// server (queue.CaptureRunning); the backup completes once the
		// snapshot is ready.
		b.Status.VolumeSnapshot = &v1alpha1.VolumeSnapshotReference{Name: v1alpha1.ObjectName(snap.GetName()), UID: v1alpha1.UID(snap.GetUID())}
		if err := r.Status().Update(ctx, b); err != nil {
			return ctrl.Result{}, true, err
		}
	}
	switch p, err := r.resumeSaves(ctx, b); {
	case errors.Is(err, errSavesPending):
		return ctrl.Result{RequeueAfter: backupPollInterval}, true, nil
	case err != nil:
		return ctrl.Result{}, true, err
	case p.Gone:
		return ctrl.Result{}, true, r.fail(ctx, b, v1alpha1.BackupReasonUploadFailed,
			"the server process whose saves were paused was gone before its agent answered the resume, so the snapshot does not count")
	case p.Expired:
		return ctrl.Result{}, true, r.fail(ctx, b, v1alpha1.BackupReasonUploadFailed,
			"the server's agent resumed its saves at its own deadline or as the server stopped, or it predates the pause API, before the operator resumed them, so the snapshot does not count")
	}
	return ctrl.Result{}, false, nil
}

// volumeAlone reports whether a stopped volume can be captured, from
// uncached reads: the server controller holds the server at zero replicas
// and removes the files Pod while it is captured, but a wake it decided
// before it saw the backup may still be pending.
func (r *Reconciler) volumeAlone(ctx context.Context, srv *v1alpha1.MinecraftServer) (bool, error) {
	sts := &appsv1.StatefulSet{}
	found, err := kube.Get(ctx, r.APIReader, types.NamespacedName{Namespace: srv.Namespace, Name: workload.StatefulSetName(srv)}, sts)
	if err != nil {
		return false, err
	}
	if !found {
		sts = nil
	}
	return workload.Idle(ctx, r.APIReader, srv, sts)
}

// deleteSnapshot deletes the backup's VolumeSnapshot: the one it recorded,
// or before that the one it created under its name, never another.
func (r *Reconciler) deleteSnapshot(ctx context.Context, b *v1alpha1.MinecraftBackup) error {
	name, recorded := b.Name, types.UID("")
	if ref := b.Status.VolumeSnapshot; ref != nil {
		name, recorded = string(ref.Name), types.UID(ref.UID)
	}
	snap := &unstructured.Unstructured{}
	snap.SetGroupVersionKind(kube.VolumeSnapshotGVK)
	found, err := kube.Get(ctx, r.Client, types.NamespacedName{Namespace: b.Namespace, Name: name}, snap)
	if meta.IsNoMatchError(err) {
		return nil
	}
	if err != nil || !found {
		return err
	}
	if recorded != "" && snap.GetUID() != recorded || recorded == "" && snap.GetLabels()[kube.LabelOperation] != string(b.UID) {
		return nil
	}
	// A conflict is another VolumeSnapshot that took the name meanwhile.
	uid := snap.GetUID()
	if err := r.Delete(ctx, snap, client.Preconditions{UID: &uid}); !apierrors.IsConflict(err) {
		return client.IgnoreNotFound(err)
	}
	return nil
}
