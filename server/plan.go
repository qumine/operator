package server

import (
	"crypto/sha256"
	"fmt"
	"slices"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/resolve"
	"github.com/qumine/operator/workload"
)

// overdueGrace is how long an overdue platform update waits for players to
// leave.
const overdueGrace = time.Hour

// maxHold bounds how long the gateway holds a joining player; a server
// that takes longer to start is better reported with the disconnect
// message.
const maxHold = 5 * time.Minute

func holdTimeout(class *v1alpha1.MinecraftServerClass) time.Duration {
	d := resolve.DefaultStartupTimeout
	if lc := class.Spec.Lifecycle; lc != nil && lc.StartupTimeout != nil {
		d = lc.StartupTimeout.Duration
	}
	return min(d, maxHold)
}

func stopGracePeriod(class *v1alpha1.MinecraftServerClass) time.Duration {
	if lc := class.Spec.Lifecycle; lc != nil && lc.StopGracePeriod != nil {
		return lc.StopGracePeriod.Duration
	}
	return resolve.DefaultStopGracePeriod
}

// The BeforeUpdate backup an update waits for.
const (
	gateRunning = "running"
	gateFailed  = "failed"
)

// updatePlan decides whether the Pod template is rewritten from the desired
// configuration in this pass. Edits never interrupt a running server: they
// wait for its next start unless a restart is requested, the class applies
// platform changes immediately, or an update is overdue.
type updatePlan struct {
	desired       *resolve.Applied
	desiredHash   string
	desiredDigest [sha256.Size]byte
	// same means the template already runs the desired configuration.
	same bool
	// platformOnly means the spec generation is applied, so a difference
	// comes from the class or catalog.
	platformOnly              bool
	pendingSince              *metav1.Time
	full                      bool
	backupGate                string
	checkReason, checkMessage string
	checked                   *v1alpha1.RuntimeStatus
}

func planUpdate(srv *v1alpha1.MinecraftServer, obs *observed, desired *resolve.Applied, now time.Time) updatePlan {
	running := workload.Started(obs.pod)
	desired = holdFirstBoot(srv, obs, desired, running)
	p := updatePlan{desired: desired}
	p.desiredHash, p.desiredDigest = desired.HashAndDigest()
	// A template that names the desired hash runs it even when its
	// ConfigMap is missing or was edited; the full pass rewrites that.
	p.same = obs.sts != nil && obs.sts.Spec.Template.Annotations[AnnotationConfigHash] == p.desiredHash
	// The acted-on restart token lives in the Pod template, so it survives
	// a status loss and a stale cache can only re-apply the same template.
	restartRequested := srv.Spec.RestartRequest != "" && srv.Spec.RestartRequest != templateToken(obs) &&
		(running || workload.CrashLooping(obs.pod))
	p.platformOnly = obs.applied != nil && obs.appliedGeneration == srv.Generation
	immediate := !p.same && p.platformOnly && obs.class.Spec.Lifecycle != nil &&
		obs.class.Spec.Lifecycle.UpdatePolicy == v1alpha1.UpdateImmediate
	p.pendingSince = platformPendingSince(srv, platformPending(obs, desired) && !p.same, now)
	delayed := updateOverdue(srv, obs.class, p.pendingSince, now)
	p.full = obs.sts == nil || obs.applied == nil || !running || restartRequested || immediate || delayed
	return p
}

// holdFirstBoot keeps the first boot's template once its world exists.
// The volume then asks for RequireExisting, or for the map of an imported
// world, without any edit, which must not restart the server or report an
// update. The next start applies it.
func holdFirstBoot(srv *v1alpha1.MinecraftServer, obs *observed, desired *resolve.Applied, running bool) *resolve.Applied {
	if !running || obs.applied == nil || obs.appliedGeneration != srv.Generation ||
		desired.Server.WorldPolicy == obs.applied.Server.WorldPolicy && desired.Pod.BlueMap == obs.applied.Pod.BlueMap {
		return desired
	}
	held := *desired
	held.Server.WorldPolicy = obs.applied.Server.WorldPolicy
	held.Pod.BlueMap = obs.applied.Pod.BlueMap
	if held.Hash() != obs.appliedHash {
		return desired
	}
	return &held
}

func (p *updatePlan) waitForBackup(phase v1alpha1.OperationPhase) {
	switch phase {
	case v1alpha1.OperationCompleted:
	case v1alpha1.OperationFailed:
		p.backupGate, p.full = gateFailed, false
	default:
		p.backupGate, p.full = gateRunning, false
	}
}

// appliedTemplate is what the Pod template runs after a pass.
type appliedTemplate struct {
	applied *resolve.Applied
	hash    string
	// token is the restart request the template records; one is recorded
	// without effect while the server is not running.
	token      string
	generation int64
	class      *v1alpha1.AppliedClassStatus
}

func (p *updatePlan) template(srv *v1alpha1.MinecraftServer, obs *observed) appliedTemplate {
	t := appliedTemplate{applied: obs.applied, hash: obs.appliedHash, token: templateToken(obs),
		generation: obs.appliedGeneration, class: obs.appliedClass}
	if p.full {
		t.applied, t.hash, t.token = p.desired, p.desiredHash, srv.Spec.RestartRequest
	}
	if p.full || p.same {
		t.generation = srv.Generation
		t.class = &v1alpha1.AppliedClassStatus{Name: v1alpha1.ObjectName(obs.class.Name),
			UID: v1alpha1.UID(obs.class.UID), Generation: obs.class.Generation}
	}
	return t
}

func templateToken(obs *observed) string {
	if obs.sts == nil {
		return ""
	}
	return obs.sts.Spec.Template.Annotations[AnnotationRestartRequest]
}

// platformPending reports a difference that comes from the platform (a
// class edit or a rebuilt image of the same version) rather than the spec.
func platformPending(obs *observed, desired *resolve.Applied) bool {
	if obs.applied == nil {
		return false
	}
	if obs.appliedClass != nil && obs.class != nil && obs.appliedClass.Generation != obs.class.Generation {
		return true
	}
	a, d := obs.applied.Runtime, desired.Runtime
	return a.Type == d.Type && a.Version == d.Version && a.Image != d.Image
}

func platformPendingSince(srv *v1alpha1.MinecraftServer, pending bool, now time.Time) *metav1.Time {
	if !pending {
		return nil
	}
	if t := srv.Status.PlatformUpdatePendingSince; t != nil {
		return t
	}
	return new(metav1.NewTime(now.UTC().Truncate(time.Second)))
}

// updateOverdue reports a platform update past the class's maxUpdateDelay.
// It waits up to overdueGrace for the players to leave.
func updateOverdue(srv *v1alpha1.MinecraftServer, class *v1alpha1.MinecraftServerClass, since *metav1.Time, now time.Time) bool {
	if since == nil || class == nil || class.Spec.Lifecycle == nil || class.Spec.Lifecycle.MaxUpdateDelay == nil {
		return false
	}
	waited := now.Sub(since.Time)
	limit := class.Spec.Lifecycle.MaxUpdateDelay.Duration
	if waited < limit {
		return false
	}
	empty := srv.Status.Players == nil || srv.Status.Players.Online == 0
	return empty || waited >= limit+overdueGrace
}

func overdueRequeue(class *v1alpha1.MinecraftServerClass, since *metav1.Time, now time.Time) time.Duration {
	if since == nil || class == nil || class.Spec.Lifecycle == nil || class.Spec.Lifecycle.MaxUpdateDelay == nil {
		return 0
	}
	if wait := since.Add(class.Spec.Lifecycle.MaxUpdateDelay.Duration).Sub(now); wait > 0 {
		return wait + time.Second
	}
	return 5 * time.Minute
}

// cannotOpen says why rt cannot open world, the world on the volume; it is
// empty when rt can.
func cannotOpen(rt v1alpha1.RuntimeStatus, world *v1alpha1.WorldStatus) string {
	switch {
	case world == nil:
		return ""
	case world.SoftwareType != "" && !resolve.CompatibleSoftware(world.SoftwareType, rt.Type):
		return fmt.Sprintf("the world on the volume was saved by %s, which %s %s cannot open", world.SoftwareType, rt.Type, rt.Version)
	case world.DataVersion > rt.DataVersion:
		return fmt.Sprintf("the world on the volume has data version %d, newer than %s %s (%d)", world.DataVersion, rt.Type, rt.Version, rt.DataVersion)
	}
	return ""
}

// beforeUpdateNeeded protects game, loader, addon and pack changes, which can
// change the world format or remove modded blocks from the world.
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
