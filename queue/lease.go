package queue

import (
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	"k8s.io/utils/ptr"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/workload"
)

func LeaseName(srv *v1alpha1.MinecraftServer) string { return srv.Name + "-operation" }

// Lease reserves srv for the backup or restore whose UID is holder.
func Lease(srv *v1alpha1.MinecraftServer, holder string) *coordinationv1.Lease {
	return &coordinationv1.Lease{ObjectMeta: workload.ObjectMeta(srv, LeaseName(srv), "operation", true),
		Spec: coordinationv1.LeaseSpec{HolderIdentity: &holder}}
}

// Saves of a running server are paused around its snapshot by its agent,
// recorded before the pause on the server's operation Lease, which the
// backup holds and users do not edit: a resume is owed until the Lease
// records saves resumed.
const (
	// AnnotationSavesPaused names the server process (workload.Session)
	// whose agent is asked to pause its saves.
	AnnotationSavesPaused = "qumine.io/saves-paused"
	// AnnotationSavesPauseDeadline is when a snapshot that is not cut yet
	// fails, so saves resume.
	AnnotationSavesPauseDeadline = "qumine.io/saves-pause-deadline"
	// AnnotationSavesFlushConfirmed is when the agent answered the pause, its
	// world flushed.
	AnnotationSavesFlushConfirmed = "qumine.io/saves-flush-confirmed"
	AnnotationSavesResumed        = "qumine.io/saves-resumed"
	// AnnotationSavesExpired records that the agent answered the resume as
	// expired (its deadline or a stop resumed saves first), and
	// AnnotationSavesGone that the paused process was gone before it
	// answered: either way the snapshot does not count.
	AnnotationSavesExpired = "qumine.io/saves-pause-expired"
	AnnotationSavesGone    = "qumine.io/saves-paused-process-gone"
)

// SavePause is a snapshot backup's pause of a server process's saves.
type SavePause struct {
	Session                    string // the paused process, "" for none
	Deadline, Flushed, Resumed time.Time
	Expired                    bool // the agent answered the resume as expired
	Gone                       bool // the process was gone before it answered
}

func (p SavePause) Owed() bool { return p.Session != "" && p.Resumed.IsZero() }

// PausesSaves reports a backup that pauses its server's saves.
func PausesSaves(b *v1alpha1.MinecraftBackup) bool {
	return b.Status.Method == v1alpha1.BackupVolumeSnapshot && b.Status.CapturedBy == v1alpha1.BackupCapturedByAgent
}

// PauseOf is b's pause, recorded on lease, the server's operation Lease
// (nil for none), while b holds it.
func PauseOf(lease *coordinationv1.Lease, b *v1alpha1.MinecraftBackup) SavePause {
	if !PausesSaves(b) || lease == nil || ptr.Deref(lease.Spec.HolderIdentity, "") != string(b.UID) {
		return SavePause{}
	}
	a := lease.Annotations
	at := func(k string) time.Time { t, _ := time.Parse(time.RFC3339, a[k]); return t }
	return SavePause{Session: a[AnnotationSavesPaused], Deadline: at(AnnotationSavesPauseDeadline), Flushed: at(AnnotationSavesFlushConfirmed),
		Resumed: at(AnnotationSavesResumed), Expired: a[AnnotationSavesExpired] == "true", Gone: a[AnnotationSavesGone] == "true"}
}
