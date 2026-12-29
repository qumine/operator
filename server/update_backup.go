package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/kube"
	"github.com/qumine/operator/queue"
	"github.com/qumine/operator/resolve"
	"github.com/qumine/operator/workload"
)

// beforeUpdateNeeded protects game, loader, addon and pack changes, which can
// change the world format or remove modded blocks from the world, and a
// confirmed question, after which the game does remove them.
// A server without a StatefulSet starts for the first time, which is no
// update.
func beforeUpdateNeeded(srv *v1alpha1.MinecraftServer, obs *observed, desired *resolve.Applied) bool {
	if obs.sts == nil || obs.dataInitialized == nil {
		return false
	}
	b := srv.Spec.Backups
	required := b != nil && b.RequireBeforeUpdate
	if !required && (obs.class.Spec.Backups == nil || b != nil && b.BeforeUpdate != nil && !*b.BeforeUpdate) {
		return false
	}
	if c := desired.Server.ConfirmQuestion; c != "" && obs.applied != nil && c != obs.applied.Server.ConfirmQuestion {
		return true
	}
	// A successful restore already supplied this exact selection and took its
	// own safety backup. Do not back up the restored world as an upgrade.
	if saved := workload.RecordedSelection(obs.pvc); saved != nil && saved.Runtime == resolve.RuntimeStatus(desired.Runtime) && saved.ContentSHA256 == resolve.ContentSHA256(desired.Server) {
		return false
	}
	if obs.applied == nil {
		// The template's configuration is missing or was edited, so only
		// the world recorded on the volume tells what the update changes.
		w := obs.world
		return w == nil || v1alpha1.SoftwareType(desired.Runtime.Type) != w.SoftwareType || desired.Runtime.DataVersion > w.DataVersion
	}
	worldVersion := obs.applied.Runtime.DataVersion
	if obs.world != nil && obs.world.DataVersion > worldVersion {
		worldVersion = obs.world.DataVersion
	}
	return desired.Runtime.Type != obs.applied.Runtime.Type || desired.Runtime.DataVersion > worldVersion ||
		desired.Runtime.LoaderVersion != obs.applied.Runtime.LoaderVersion ||
		desired.Runtime.Version != obs.applied.Runtime.Version ||
		desired.Runtime.Build != obs.applied.Runtime.Build ||
		!slices.Equal(desired.Server.Addons, obs.applied.Server.Addons) ||
		!slices.Equal(desired.Server.BedrockPacks, obs.applied.Server.BedrockPacks) ||
		!resolve.SameModpack(desired.Server.Modpack, obs.applied.Server.Modpack)
}

// beforeUpdateKey names the backup that gates one update of srv. An update
// leaves the template applied at appliedGeneration for desiredHash, so a
// recreated server, and a later update to the same configuration (after a
// restore brought back an older world, say), each take their own backup.
func beforeUpdateKey(srv *v1alpha1.MinecraftServer, appliedGeneration int64, desiredHash string) types.NamespacedName {
	attempt := sha256.Sum256([]byte(string(srv.UID) + "/" + strconv.FormatInt(appliedGeneration, 10) + "/" + desiredHash))
	return types.NamespacedName{Namespace: srv.Namespace, Name: srv.Name + "-update-" + hex.EncodeToString(attempt[:5])}
}

// beforeUpdatePhase returns the phase of the backup at key that gates an
// update of srv, creating it. A create the API server refuses counts as a
// failed backup, and refused says why.
func (r *Reconciler) beforeUpdatePhase(ctx context.Context, srv *v1alpha1.MinecraftServer, key types.NamespacedName) (
	phase v1alpha1.OperationPhase, refused string, err error) {
	b := &v1alpha1.MinecraftBackup{}
	found, err := kube.Get(ctx, r.Client, key, b)
	if err != nil {
		return "", "", err
	}
	if !found {
		if err := r.Create(ctx, queue.Backup(srv, key.Name, v1alpha1.BackupBeforeUpdate)); kube.Refused(err) {
			return v1alpha1.OperationFailed, err.Error(), nil
		} else if err != nil {
			return "", "", err
		}
		return "", "", nil
	}
	if string(b.Spec.ServerUID) != string(srv.UID) || b.Spec.Trigger != v1alpha1.BackupBeforeUpdate {
		// Another backup took the name: this update cannot be gated.
		return v1alpha1.OperationFailed, "", nil
	}
	return b.Status.Phase, "", nil
}

// cancelSupersededUpdateBackups deletes the server's BeforeUpdate backups
// other than gate that have not started: their update was reverted or
// replaced, and they would wait at the head of the queue for a stop that may
// never come. A running one finishes, its capture holding the server stopped.
func (r *Reconciler) cancelSupersededUpdateBackups(ctx context.Context, srv *v1alpha1.MinecraftServer,
	backups []v1alpha1.MinecraftBackup, gate string) error {
	for i := range backups {
		b := &backups[i]
		if b.Name == gate || b.Spec.Trigger != v1alpha1.BackupBeforeUpdate || !strings.HasPrefix(b.Name, srv.Name+"-update-") ||
			!b.DeletionTimestamp.IsZero() || (b.Status.Phase != "" && b.Status.Phase != v1alpha1.OperationPending) {
			continue
		}
		// The resourceVersion keeps a backup that started meanwhile.
		if err := r.Delete(ctx, b, client.Preconditions{UID: &b.UID, ResourceVersion: &b.ResourceVersion}); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("cancelling the superseded update backup %s: %w", b.Name, err)
		}
	}
	return nil
}
