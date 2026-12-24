package restore

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	agentv1 "github.com/qumine/operator/api/agent/v1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/job"
	"github.com/qumine/operator/kube"
	"github.com/qumine/operator/resolve"
	"github.com/qumine/operator/sandbox"
	"github.com/qumine/operator/workload"
)

// fill returns the restore's new volume and the world it holds, nil until it
// is filled from the restore's source.
func (r *Reconciler) fill(ctx context.Context, rs *v1alpha1.MinecraftRestore, srv *v1alpha1.MinecraftServer, vol workload.Volume,
	class *v1alpha1.MinecraftServerClass, backup *v1alpha1.MinecraftBackup) (*corev1.PersistentVolumeClaim, v1alpha1.WorldStatus, error) {
	var world v1alpha1.WorldStatus
	claim, err := ownClaim(ctx, r.Client, rs)
	if err != nil {
		return nil, world, err
	}
	jobName := JobName(rs)
	started, err := kube.Get(ctx, r.Client, types.NamespacedName{Namespace: rs.Namespace, Name: jobName}, &batchv1.Job{})
	if err != nil {
		return nil, world, err
	}
	// The Job is created only once the cache shows the claim, so a claim
	// missing after that is the filled volume, deleted.
	if claim == nil && started || claim != nil && !claim.DeletionTimestamp.IsZero() {
		return nil, world, r.fail(ctx, rs, v1alpha1.RestoreReasonDownloadFailed, "the restore's volume was deleted during the restore")
	}

	fromSnapshot := backup != nil && backup.Status.VolumeSnapshot != nil
	// CSI fills the volume from the snapshot's name when it provisions it,
	// at any time until the claim shows Bound: only reads through that pass
	// prove the snapshot was the backup's.
	if fromSnapshot {
		if reason, msg, err := r.snapshotProblem(ctx, backup); err != nil {
			return nil, world, err
		} else if reason != "" {
			return nil, world, r.fail(ctx, rs, reason, msg)
		}
	}
	if claim == nil {
		return nil, world, r.createClaim(ctx, rs, srv, vol, class, backup)
	}
	// A snapshot fills only a claim provisioned from it; a claim's data
	// source cannot change.
	if ds := claim.Spec.DataSource; fromSnapshot && (ds == nil || ptr.Deref(ds.APIGroup, "") != kube.VolumeSnapshotGVK.Group ||
		ds.Kind != kube.VolumeSnapshotGVK.Kind || ds.Name != string(backup.Status.VolumeSnapshot.Name)) {
		return nil, world, r.fail(ctx, rs, v1alpha1.RestoreReasonDownloadFailed, msgVolumeReplaced)
	}
	if !started {
		// A restore writes only into a volume the server does not run on.
		active, err := workload.Volumes(ctx, r.APIReader, srv)
		if err != nil {
			return nil, world, err
		}
		if active.StatefulSet != nil && active.Claim == claim.Name {
			return nil, world, r.fail(ctx, rs, v1alpha1.RestoreReasonDownloadFailed,
				fmt.Sprintf("PersistentVolumeClaim %q is the server's active volume", claim.Name))
		}
	}

	if rs.Spec.Source.NewWorld != nil || fromSnapshot {
		// A restore Job's success proves its volume was provisioned. These
		// volumes have none, and the old volume stays until they are bound.
		if claim.Status.Phase != corev1.ClaimBound {
			return nil, world, r.provision(ctx, rs, srv, class, vol, claim)
		}
		// A reset's world is empty, which any software may open.
		if fromSnapshot && backup.Status.Runtime != nil {
			world = v1alpha1.WorldStatus{SoftwareType: backup.Status.Runtime.Type, DataVersion: backup.Status.Runtime.DataVersion}
		}
		return claim, world, nil
	}

	if !started {
		if failed, err := r.createRestoreRequest(ctx, rs, srv, claim, backup, jobName); err != nil || failed {
			return nil, world, err
		}
	}
	world, finished, err := r.runJob(ctx, rs, srv, vol, class, backup, claim)
	if err != nil || !finished {
		return nil, world, err
	}
	return claim, world, nil
}

// runJob extracts the source into claim and returns the world it holds once
// the Job succeeded.
func (r *Reconciler) runJob(ctx context.Context, rs *v1alpha1.MinecraftRestore, srv *v1alpha1.MinecraftServer, vol workload.Volume,
	class *v1alpha1.MinecraftServerClass, backup *v1alpha1.MinecraftBackup, claim *corev1.PersistentVolumeClaim) (world v1alpha1.WorldStatus, finished bool, err error) {
	jobName := JobName(rs)
	image, err := job.Image(ctx, r.Client, srv, class)
	if err != nil {
		return world, false, err
	}
	settings, err := job.PodSettingsFor(ctx, r.Client, class, vol)
	if err != nil {
		return world, false, err
	}
	restoreJob := job.Agent(job.Input{
		Name: jobName, Namespace: rs.Namespace, Owner: rs, OwnerKind: restoreGVK,
		ServerUID: string(srv.UID), Server: srv.Name, Operation: string(rs.UID),
		Image: image, ClaimName: claim.Name, ClaimUID: string(claim.UID), RequestSecret: jobName,
		CABundle: sandbox.NamespaceCABundle(r.CABundle), PodSettings: settings,
	})
	state, msg, err := job.Ensure(ctx, r.Client, r.APIReader, restoreJob, time.Now())
	if err != nil {
		return world, false, err
	}
	if state == job.Running {
		return world, false, r.progress(ctx, rs, "Restoring", "downloading and extracting the data")
	}
	var res agentv1.JobResult
	parseErr := json.Unmarshal([]byte(msg), &res)
	if state == job.Failed {
		reason := v1alpha1.RestoreReasonDownloadFailed
		if strings.Contains(strings.ToLower(res.Message), "checksum") {
			reason = v1alpha1.RestoreReasonChecksumMismatch
		}
		return world, false, r.fail(ctx, rs, reason, "the restore Job failed: "+cmp.Or(res.Message, msg, job.NoResult))
	}
	if parseErr != nil || res.Phase != agentv1.PhaseSucceeded || res.Restore == nil {
		return world, false, r.fail(ctx, rs, v1alpha1.RestoreReasonDownloadFailed, "the restore Job "+job.Unsucceeded(res))
	}
	// Older images may ignore the optional field. Never commit an
	// unacknowledged reset or a reset the customer did not request.
	if res.Restore.ResetDimension != rs.Spec.ResetDimension {
		return world, false, r.fail(ctx, rs, v1alpha1.RestoreReasonDownloadFailed, "The restore job did not confirm the requested terrain. The original volume was kept.")
	}
	// A backup tells Paper's forks apart, which the files cannot; the files
	// can hold a newer world than the backup recorded.
	world = v1alpha1.WorldStatus{SoftwareType: v1alpha1.SoftwareType(res.Restore.World.SoftwareType), DataVersion: res.Restore.World.DataVersion}
	if backup != nil && backup.Status.Runtime != nil {
		if rs.Spec.ExpectedSelection != "" && world.SoftwareType != "" && !resolve.CompatibleSoftware(world.SoftwareType, backup.Status.Runtime.Type) {
			return world, false, r.fail(ctx, rs, v1alpha1.RestoreReasonIncompatibleSoftware,
				fmt.Sprintf("The archive contains a %s world that the saved %s runtime cannot open. The original volume was kept.", world.SoftwareType, backup.Status.Runtime.Type))
		}
		world.SoftwareType = cmp.Or(backup.Status.Runtime.Type, world.SoftwareType)
		world.DataVersion = max(world.DataVersion, backup.Status.Runtime.DataVersion)
	}
	return world, true, nil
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
