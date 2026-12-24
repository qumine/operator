package restore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/kube"
	"github.com/qumine/operator/serverclass"
	"github.com/qumine/operator/workload"
)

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

// snapshotRestoreSize is the smallest volume a snapshot backup fills (the
// snapshot's restoreSize): CSI binds no smaller claim.
func snapshotRestoreSize(backup *v1alpha1.MinecraftBackup) resource.Quantity {
	return *resource.NewQuantity(backup.Status.SizeBytes, resource.BinarySI)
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
