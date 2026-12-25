// Package queue decides which backup or restore of a server runs, one at a
// time: their order, the operation Lease that admits one, the save pause
// recorded on it, and the restore hold.
package queue

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/kube"
	"github.com/qumine/operator/workload"
)

type Operation struct {
	obj  client.Object
	kind string
}

func (o Operation) running() bool {
	switch op := o.obj.(type) {
	case *v1alpha1.MinecraftBackup:
		return op.Status.Phase == v1alpha1.OperationRunning
	case *v1alpha1.MinecraftRestore:
		return op.Status.Phase == v1alpha1.OperationRunning
	}
	return false
}

// Admit reports whether self may run now, reserving its server for it: one
// operation at a time in creation order, a safety backup within its restore.
// The operation Lease names the holder, taken by an optimistic write before
// any side effect; it lapses once the cache shows the holder left the queue.
func Admit(ctx context.Context, c client.Client, reader client.Reader, srv *v1alpha1.MinecraftServer, self client.Object) (bool, string, error) {
	lease := &coordinationv1.Lease{}
	found, err := kube.Get(ctx, reader, types.NamespacedName{Namespace: srv.Namespace, Name: LeaseName(srv)}, lease)
	if err != nil {
		return false, "", err
	}
	holder := ""
	if found {
		holder = ptr.Deref(lease.Spec.HolderIdentity, "")
	}
	// An admitted operation keeps its turn when an older one joins the
	// queue late, which waits for it.
	if holder != "" && holder == string(self.GetUID()) {
		return true, "", nil
	}
	backups, err := ServerBackups(ctx, c, srv)
	if err != nil {
		return false, "", err
	}
	// A backup that paused the server's saves keeps the reservation until
	// they resumed, also once it ended: the next snapshot would pause the
	// same process, and the late save-on would resume it mid-snapshot.
	if i := slices.IndexFunc(backups, func(b v1alpha1.MinecraftBackup) bool { return string(b.UID) == holder }); i >= 0 &&
		PauseOf(lease, &backups[i]).Owed() {
		return false, fmt.Sprintf("%s %s to resume the server's saves", backupKind, backups[i].Name), nil
	}
	ops, err := Pending(ctx, c, srv, backups)
	if err != nil {
		return false, "", err
	}
	turn := slices.IndexFunc(ops, func(op Operation) bool { return string(op.obj.GetUID()) == holder })
	if turn < 0 && len(ops) > 0 {
		turn = 0
	}
	if turn >= 0 && ops[turn].obj.GetUID() != self.GetUID() {
		if safetyBackupOf(self, ops[turn].obj) {
			return true, "", nil
		}
		return false, fmt.Sprintf("%s %s", ops[turn].kind, ops[turn].obj.GetName()), nil
	}
	want := Lease(srv, string(self.GetUID()))
	if !found {
		err := c.Create(ctx, want)
		if apierrors.IsAlreadyExists(err) {
			// Another admission created it first.
			return false, "", apierrors.NewConflict(coordinationv1.Resource("leases"), want.Name, err)
		}
		if err != nil {
			return false, "", fmt.Errorf("reserving the server: %w", err)
		}
		return true, "", nil
	}
	want.ResourceVersion = lease.ResourceVersion
	if err := c.Update(ctx, want); err != nil {
		return false, "", fmt.Errorf("reserving the server: %w", err)
	}
	return true, "", nil
}

// safetyBackupOf reports whether self is the safety backup of op, a running
// restore.
func safetyBackupOf(self, op client.Object) bool {
	b, ok := self.(*v1alpha1.MinecraftBackup)
	rs, isRestore := op.(*v1alpha1.MinecraftRestore)
	return ok && isRestore && rs.Status.Phase == v1alpha1.OperationRunning && IsSafetyBackup(b, rs)
}

// ServerBackups returns read-only informer entries. Copy any fields that
// will be mutated or included in a status write.
func ServerBackups(ctx context.Context, c client.Client, srv *v1alpha1.MinecraftServer) ([]v1alpha1.MinecraftBackup, error) {
	var backups v1alpha1.MinecraftBackupList
	if err := c.List(ctx, &backups, client.InNamespace(srv.Namespace), client.MatchingFields{ServerUIDIndex: string(srv.UID)}, client.UnsafeDisableDeepCopy); err != nil {
		return nil, err
	}
	return backups.Items, nil
}

// Pending returns the server's unfinished backups and restores in queue
// order. The underlying objects are read-only.
func Pending(ctx context.Context, c client.Client, srv *v1alpha1.MinecraftServer, backups []v1alpha1.MinecraftBackup) ([]Operation, error) {
	var restores v1alpha1.MinecraftRestoreList
	if err := c.List(ctx, &restores, client.InNamespace(srv.Namespace), client.MatchingFields{ServerUIDIndex: string(srv.UID)}, client.UnsafeDisableDeepCopy); err != nil {
		return nil, err
	}
	return Operations(backups, restores.Items), nil
}

// Operations are the unfinished operations among backups and restores, all
// of one server, in queue order.
func Operations(backups []v1alpha1.MinecraftBackup, restores []v1alpha1.MinecraftRestore) []Operation {
	var ops []Operation
	for i := range backups {
		b := &backups[i]
		// A deleted backup that runs keeps its place until its finalizer
		// stopped its capture and resumed saves.
		if Done(b.Status.Phase) || !b.DeletionTimestamp.IsZero() && b.Status.Phase != v1alpha1.OperationRunning {
			continue
		}
		ops = append(ops, Operation{obj: b, kind: backupKind})
	}
	for i := range restores {
		r := &restores[i]
		// A deleted restore keeps its place until it rolled back.
		if Done(r.Status.Phase) {
			continue
		}
		ops = append(ops, Operation{obj: r, kind: restoreKind})
	}
	sortOperations(ops)
	return ops
}

// sortOperations keeps a running operation at the head until it finishes,
// even when an older one joins the queue late (its server UID is pinned
// after the running one started).
func sortOperations(ops []Operation) {
	waiting := func(o Operation) int {
		if o.running() {
			return 0
		}
		return 1
	}
	slices.SortFunc(ops, func(a, b Operation) int {
		return cmp.Or(
			cmp.Compare(waiting(a), waiting(b)),
			a.obj.GetCreationTimestamp().Compare(b.obj.GetCreationTimestamp().Time),
			cmp.Compare(b.kind, a.kind), // restores first, so a safety backup never waits for itself
			cmp.Compare(a.obj.GetName(), b.obj.GetName()),
		)
	})
}

func Done(p v1alpha1.OperationPhase) bool {
	return p == v1alpha1.OperationCompleted || p == v1alpha1.OperationFailed
}

func ActiveRestore(ops []Operation) *v1alpha1.MinecraftRestore {
	for _, op := range ops {
		if r, ok := op.obj.(*v1alpha1.MinecraftRestore); ok && r.Status.Phase == v1alpha1.OperationRunning {
			return r
		}
	}
	return nil
}

// CaptureRunning reports whether by still reads the server's world. A
// snapshot backup stops capturing at the cut, which records
// status.volumeSnapshot, though it completes only once the snapshot is ready.
func CaptureRunning(ops []Operation, by v1alpha1.BackupCapturer) bool {
	for _, op := range ops {
		if b, ok := op.obj.(*v1alpha1.MinecraftBackup); ok && b.Status.Phase == v1alpha1.OperationRunning && b.Status.CapturedBy == by &&
			b.Status.VolumeSnapshot == nil {
			return true
		}
	}
	return false
}

const (
	backupKind  = "MinecraftBackup"
	restoreKind = "MinecraftRestore"
)

// ServerUIDIndex indexes both backups and restores.
const ServerUIDIndex = "spec.serverUID"

var Indexes = []kube.Index{
	{Object: &v1alpha1.MinecraftBackup{}, Field: ServerUIDIndex, Extract: func(o client.Object) []string {
		return []string{string(o.(*v1alpha1.MinecraftBackup).Spec.ServerUID)}
	}},
	{Object: &v1alpha1.MinecraftRestore{}, Field: ServerUIDIndex, Extract: func(o client.Object) []string {
		return []string{string(o.(*v1alpha1.MinecraftRestore).Spec.ServerUID)}
	}},
}

// Backup is a backup of srv the operator takes for trigger. It is pinned to
// srv's UID, so a server recreated under the name never picks it up.
func Backup(srv *v1alpha1.MinecraftServer, name string, trigger v1alpha1.BackupTrigger) *v1alpha1.MinecraftBackup {
	return &v1alpha1.MinecraftBackup{
		Name: name, Namespace: srv.Namespace, Labels: workload.Selector(srv),
		Spec: v1alpha1.MinecraftBackupSpec{ServerName: v1alpha1.ServerName(srv.Name), ServerUID: v1alpha1.UID(srv.UID), Trigger: trigger},
	}
}

// AnnotationSafetyBackupOf on a safety backup holds its restore's UID.
const AnnotationSafetyBackupOf = "qumine.io/safety-backup-of"

func SafetyBackupName(rs *v1alpha1.MinecraftRestore) string { return rs.Name + "-safety" }

// IsSafetyBackup reports whether b is the safety backup the operator created
// for rs. Users can give a Manual backup its name and annotation, but only
// the operator may create a BeforeRestore one (the api's admission policy).
func IsSafetyBackup(b *v1alpha1.MinecraftBackup, rs *v1alpha1.MinecraftRestore) bool {
	return WantsSafetyBackup(rs) && b.Name == SafetyBackupName(rs) && b.Annotations[AnnotationSafetyBackupOf] == string(rs.UID) &&
		b.Spec.Trigger == v1alpha1.BackupBeforeRestore && b.Spec.ServerUID == rs.Spec.ServerUID
}

func WantsSafetyBackup(rs *v1alpha1.MinecraftRestore) bool {
	return ptr.Deref(rs.Spec.SafetyBackup, true)
}

// AnnotationRestoreHold on the Jobs' NetworkPolicy holds the UID of the
// restore the server is held for. Applies that leave it out remove it.
const AnnotationRestoreHold = "qumine.io/restore-hold"
