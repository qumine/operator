package restore

import (
	"context"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/kube"
	"github.com/qumine/operator/queue"
	"github.com/qumine/operator/resolve"
	"github.com/qumine/operator/server"
	"github.com/qumine/operator/serverclass"
)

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
	found, err := kube.Get(ctx, r.Client, types.NamespacedName{Name: string(class.Spec.CatalogName)}, catalog)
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
	var savedRuntime *v1alpha1.RuntimeStatus
	if backup != nil {
		var saved v1alpha1.MinecraftBackup
		if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(backup), &saved); err != nil {
			return false, client.IgnoreNotFound(err)
		}
		if saved.UID != backup.UID || string(saved.Spec.ServerUID) != string(srv.UID) || !saved.DeletionTimestamp.IsZero() ||
			saved.Status.Phase != v1alpha1.OperationCompleted || saved.Status.Runtime == nil || saved.Status.Runtime.Image == "" ||
			saved.Status.ContentSHA256 != hash {
			// A backup with no recorded image is rejected here too: SameInstallation
			// ignores the image, so without this the swap gate would accept metadata
			// that the recovery setup gate rejects.
			return false, nil
		}
		savedRuntime = saved.Status.Runtime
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
	if !ok || held != nil || resolve.SelectionSHA256(hash, rt) != rs.Spec.ExpectedSelection {
		// The current approved selection must still match the one recorded on
		// the restore, so a long download cannot authorize a drifted image.
		return false, nil
	}
	// The current catalog image may be an approved successor of the one the
	// backup saved — same game, loader, build, data version and installation,
	// new digest. The check above binds the swap to the current approved
	// selection; this binds it to the backup's installation, image aside.
	if savedRuntime != nil && !savedRuntime.SameInstallation(rt) {
		return false, nil
	}
	return true, nil
}
