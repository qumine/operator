package server

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	agentv1 "github.com/qumine/operator/api/agent/v1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/kube"
	"github.com/qumine/operator/resolve"
	"github.com/qumine/operator/workload"
)

// Status limits from the API.
const (
	maxUnappliedFields  = 16
	maxUnappliedMessage = 256
	maxEffectiveValue   = 256
	maxTerminationMsg   = 1024
	maxBedrockAddresses = 16
)

// Reasons the operator uses beyond the API's constants.
const (
	reasonAccepted     = "Accepted"
	reasonReady        = "Ready"
	reasonProvisioning = "Provisioning"
	reasonStarting     = "Starting"
	reasonStopping     = "Stopping"
	reasonStopped      = "Stopped"
	reasonPending      = "Pending"
	reasonStable       = "Stable"
	reasonUpToDate     = "UpToDate"
	reasonRoutable     = "Routable"
	reasonInitialized  = "Initialized"
	reasonExposed      = "Exposed"
	reasonPublished    = "Published"
)

// statusBuilder computes the next status; fields a pass does not set keep
// their previous value.
type statusBuilder struct {
	srv  *v1alpha1.MinecraftServer
	obs  *observed
	now  metav1.Time
	next v1alpha1.MinecraftServerStatus

	voice     voiceHealth
	geyser    sidecarHealth
	blueMap   sidecarHealth
	blockedBy *resolve.Violation
	// bootstrapping and bootstrapFailed describe the bootstrap restore.
	bootstrapping   string
	bootstrapFailed string
	// replicas is what this pass scales to; nil keeps the StatefulSet's.
	replicas *int32
	// restoring names the restore that holds the server.
	restoring string
	sleeping  bool
	// startWait explains a temporary dependency that holds a requested
	// start at zero replicas, even though the server is meant to run.
	startWait string
	// cannotStart says why the template's runtime must not start.
	cannotStart string
	// backupRefused is why the API server refused the backup before an
	// update.
	backupRefused string
	// keepLastTermination leaves status.lastTermination as it was, so the
	// next pass still sees a clean exit as new.
	keepLastTermination bool
	// goingToSleep says why an awake OnDemand server is going to sleep.
	goingToSleep string
}

func (b *statusBuilder) wake(w *v1alpha1.WakeStatus) {
	if w != nil {
		b.next.Wake = w
	}
}

func (b *statusBuilder) activity(a *v1alpha1.ActivityStatus) {
	if a != nil {
		b.next.Activity = a
	}
}

func (b *statusBuilder) usage(u *v1alpha1.UsageStatus) {
	if u != nil {
		b.next.Usage = u
	}
}

func (b *statusBuilder) players(p v1alpha1.PlayersStatus) {
	if b.next.Players == nil || *b.next.Players != p {
		b.next.Players = &p
	}
}

func (b *statusBuilder) usedBytes(n int64) {
	if b.next.Storage == nil {
		b.next.Storage = &v1alpha1.StorageStatus{}
	}
	b.next.Storage.UsedBytes = n
}

// The exclusive operation takes precedence while it evicts a files Pod.
// Keep the hold separate from phase: browsing an asleep server never wakes it.
func (b *statusBuilder) volumeHeld(backup, files bool) {
	switch {
	case b.restoring != "":
		b.setCondition(v1alpha1.ServerConditionVolumeHeld, metav1.ConditionTrue, v1alpha1.ServerReasonRestore, "a restore is replacing the server's data")
	case backup:
		b.setCondition(v1alpha1.ServerConditionVolumeHeld, metav1.ConditionTrue, v1alpha1.ServerReasonBackup, "a backup is capturing the stopped server's volume")
	case files:
		b.setCondition(v1alpha1.ServerConditionVolumeHeld, metav1.ConditionTrue, v1alpha1.ServerReasonFileManager, "the file manager is using the server's volume")
	default:
		b.setCondition(v1alpha1.ServerConditionVolumeHeld, metav1.ConditionFalse, v1alpha1.ServerReasonReleased, "no auxiliary operation holds the server's volume")
	}
}

// Only publish the transition. The full status follows a successful apply.
func (b *statusBuilder) announceProvisioning() {
	msg := cmp.Or(b.startWait, "preparing the server's storage, configuration and workload")
	b.setCondition(v1alpha1.ServerConditionReady, metav1.ConditionFalse, reasonProvisioning, msg)
	b.setCondition(v1alpha1.ServerConditionProgressing, metav1.ConditionTrue, reasonProvisioning, msg)
	b.srv.Status.Phase = v1alpha1.ServerProvisioning
	b.srv.Status.Players = nil
	b.srv.Status.Conditions = slices.Clone(b.next.Conditions)
}

func (b *statusBuilder) beforeUpdate(state string) {
	if state != gateFailed {
		b.setCondition(v1alpha1.ServerConditionUpdatePending, metav1.ConditionTrue, v1alpha1.ServerReasonBackupBeforeUpdate,
			"taking a backup before the world format changes")
		return
	}
	why := b.cannotStart
	if why == "" && b.obs.applied == nil {
		// A gate keeps the observed template; a server already stopped was
		// not scaled down for its unknown configuration, so cannotStart is unset.
		why = configurationUnknown
	}
	msg := "the backup before this update failed, so the server keeps its previous software; delete the failed backup to retry"
	switch {
	case b.backupRefused != "":
		msg = "the backup before this update could not be created, so the update waits: " + b.backupRefused
		if why != "" {
			msg += "; the server stays stopped: " + why
		}
	case why != "":
		msg = "the backup before this update failed, and the server stays stopped: " + why + "; delete the failed backup to retry"
	}
	b.setCondition(v1alpha1.ServerConditionUpdatePending, metav1.ConditionTrue, v1alpha1.ServerReasonBackupFailed, msg)
}

func (b *statusBuilder) degraded(reason, msg string) {
	if reason == "" {
		b.setCondition(v1alpha1.ServerConditionDegraded, metav1.ConditionFalse, "Healthy", "no problems detected")
		return
	}
	b.setCondition(v1alpha1.ServerConditionDegraded, metav1.ConditionTrue, reason, msg)
}

func newStatusBuilder(srv *v1alpha1.MinecraftServer, obs *observed, now time.Time) *statusBuilder {
	b := &statusBuilder{srv: srv, obs: obs, now: metav1.Time{Time: now.UTC().Truncate(time.Second)}}
	// Only conditions, storage and upgrade are edited in place. Keep the
	// remaining fields shared until updateStatus detaches the response target.
	b.next = srv.Status
	b.next.Conditions = slices.Clone(srv.Status.Conditions)
	b.next.Storage = srv.Status.Storage.DeepCopy()
	b.next.Upgrade = srv.Status.Upgrade.DeepCopy()
	b.next.ObservedGeneration = srv.Generation
	b.next.ObservedStartRequest = srv.Spec.StartRequest
	return b
}

func (b *statusBuilder) blocked(v *resolve.Violation) {
	b.blockedBy = v
	b.violations([]resolve.Violation{*v})
}

func (b *statusBuilder) violations(vs []resolve.Violation) {
	b.next.UnappliedFields = nil
	for _, v := range vs {
		if len(b.next.UnappliedFields) == maxUnappliedFields {
			break
		}
		b.next.UnappliedFields = append(b.next.UnappliedFields, v1alpha1.UnappliedField{
			Path: v.Path, Reason: v.Reason,
			Message:        kube.Truncate(v.Message, maxUnappliedMessage),
			EffectiveValue: kube.Truncate(v.EffectiveValue, maxEffectiveValue),
		})
	}
	if len(vs) == 0 {
		b.setCondition(v1alpha1.ServerConditionAccepted, metav1.ConditionTrue, reasonAccepted,
			"the spec is applied or waits for the next start")
		return
	}
	msgs := make([]string, 0, len(vs))
	for _, v := range vs {
		msgs = append(msgs, fmt.Sprintf("%s: %s", v.Path, v.Message))
	}
	b.setCondition(v1alpha1.ServerConditionAccepted, metav1.ConditionFalse, vs[0].Reason, strings.Join(msgs, "; "))
}

func (b *statusBuilder) updatePending(pending, platformOnly bool) {
	if !pending {
		b.setCondition(v1alpha1.ServerConditionUpdatePending, metav1.ConditionFalse, reasonUpToDate,
			"the server runs the accepted configuration")
		return
	}
	reason, msg := v1alpha1.ServerReasonSpecChanged, "spec changes wait for the next start; change spec.restartRequest to apply them now"
	if platformOnly {
		reason, msg = v1alpha1.ServerReasonCatalogUpdated, "a new runtime image waits for the next start"
		if applied := b.obs.appliedClass; applied != nil && applied.Generation != b.obs.class.Generation {
			reason, msg = v1alpha1.ServerReasonClassChanged, "class changes wait for the next start"
		}
	}
	b.setCondition(v1alpha1.ServerConditionUpdatePending, metav1.ConditionTrue, reason, msg)
}

// upgrade ends the recorded rollback point once the Pod on tmpl accepts
// players or another selection is applied, and until then records whether
// tmpl's content was attempted.
func (b *statusBuilder) upgrade(tmpl appliedTemplate) {
	u, pod := b.next.Upgrade, b.obs.pod
	if u == nil {
		return
	}
	if tmpl.applied == nil || u.TargetHash != tmpl.applied.SelectionSHA256() {
		b.next.Upgrade = nil
		return
	}
	if pod == nil || pod.Annotations[AnnotationConfigHash] != tmpl.hash {
		return
	}
	if workload.Ready(pod) {
		b.next.Upgrade = nil
	} else if workload.Started(pod) || lastTermination(pod) != nil {
		u.AttemptedContentSHA256 = resolve.ContentSHA256(tmpl.applied.Server)
	}
}

// agentReading publishes the last reading of the server's agent. The health
// of its sidecars counts only while the reading is current.
func (b *statusBuilder) agentReading(a agentReading, current bool) {
	b.players(a.players)
	if current {
		b.voice, b.geyser, b.blueMap = a.voice, a.geyser, a.blueMap
	}
	if a.used {
		b.usedBytes(a.usedBytes)
	}
}

func (b *statusBuilder) build() v1alpha1.MinecraftServerStatus {
	pod, prev := b.obs.pod, b.next.Phase
	b.next.Phase = b.phase()
	if !workload.Started(pod) {
		b.next.Players = nil
	}
	b.ready()
	b.voiceChat()
	b.bedrockReady()
	b.blueMapReady()
	stopped := func(p v1alpha1.ServerPhase) bool { return p == v1alpha1.ServerStopped || p == v1alpha1.ServerSleeping }
	if stopped(b.next.Phase) && !stopped(prev) {
		b.next.LastStopTime = &b.now
	}
	b.progressing()
	b.dataInitialized()
	b.storage()
	if t := lastTermination(pod); t != nil && !b.keepLastTermination {
		b.next.LastTermination = t
	}
	return b.next
}

// phase summarizes what this pass observed and scales to.
func (b *statusBuilder) phase() v1alpha1.ServerPhase {
	obs, pod := b.obs, b.obs.pod
	replicas := int32(0)
	switch {
	case b.replicas != nil:
		replicas = *b.replicas
	case obs.sts != nil:
		replicas = ptr.Deref(obs.sts.Spec.Replicas, 0)
	}
	switch {
	case b.restoring != "":
		return v1alpha1.ServerRestoring
	case b.bootstrapping != "" || b.bootstrapFailed != "" || (b.blockedBy != nil && obs.sts == nil):
		return v1alpha1.ServerPending
	case replicas == 0 && pod == nil && b.sleeping:
		return v1alpha1.ServerSleeping
	case replicas == 0 && pod != nil:
		return v1alpha1.ServerStopping
	case replicas == 0 && b.startWait == "":
		return v1alpha1.ServerStopped
	case workload.CrashLooping(pod):
		return v1alpha1.ServerFailed
	case workload.Ready(pod):
		return v1alpha1.ServerRunning
	case waitingForContainer(pod):
		return v1alpha1.ServerProvisioning
	}
	return v1alpha1.ServerStarting
}

func (b *statusBuilder) ready() {
	pod := b.obs.pod
	status, reason, msg := metav1.ConditionFalse, reasonPending, "the server is not provisioned"
	switch b.next.Phase {
	case v1alpha1.ServerRunning:
		status, reason, msg = metav1.ConditionTrue, reasonReady, "the server accepts players"
		if c := workload.PodCondition(pod, corev1.PodReady); c != nil {
			b.next.LastReadyTime = &metav1.Time{Time: c.LastTransitionTime.UTC()}
		}
	case v1alpha1.ServerFailed:
		reason, msg = v1alpha1.ServerReasonCrashLooping, "the server keeps crashing on start: "+waitingMessage(pod)
		if r, m := exitReason(pod); r != "" && r != agentv1.ReasonServerExited {
			reason, msg = r, m
		}
	case v1alpha1.ServerStopped, v1alpha1.ServerStopping:
		reason, msg = reasonStopped, "the server is stopped"
		if b.cannotStart != "" {
			msg = "the server stays stopped: " + b.cannotStart
		}
	case v1alpha1.ServerSleeping:
		reason, msg = "Sleeping", "the server sleeps; a player joining wakes it"
		if b.srv.Spec.WakePolicy == v1alpha1.WakeOnRequest {
			msg = "the server sleeps; only a new startRequest wakes it"
		}
	case v1alpha1.ServerRestoring:
		reason, msg = "Restoring", "MinecraftRestore "+b.restoring+" is replacing the data"
	case v1alpha1.ServerProvisioning:
		reason, msg = reasonProvisioning, cmp.Or(b.startWait, startingMessage(pod))
	case v1alpha1.ServerStarting:
		reason, msg = reasonStarting, startingMessage(pod)
		if r, m := exitReason(pod); r != "" && r != agentv1.ReasonServerExited && r != agentv1.ReasonBootstrapFailed {
			reason, msg = r, m
		}
	}
	b.setCondition(v1alpha1.ServerConditionReady, status, reason, msg)
}

func (b *statusBuilder) progressing() {
	phase := b.next.Phase
	awake := phase == v1alpha1.ServerRunning || phase == v1alpha1.ServerProvisioning || phase == v1alpha1.ServerStarting || phase == v1alpha1.ServerFailed
	status, reason, msg := metav1.ConditionTrue, "", ""
	switch {
	case phase == v1alpha1.ServerRestoring:
		reason, msg = "Restoring", "a restore is replacing the data"
	case awake && b.goingToSleep != "":
		reason, msg = v1alpha1.ServerReasonGoingToSleep, b.goingToSleep
	case phase == v1alpha1.ServerProvisioning:
		reason, msg = reasonProvisioning, cmp.Or(b.startWait, startingMessage(b.obs.pod))
	case phase == v1alpha1.ServerStarting:
		reason, msg = reasonStarting, "the server is starting"
	case phase == v1alpha1.ServerStopping:
		reason, msg = reasonStopping, "the server is saving the world and stopping"
	default:
		status, reason, msg = metav1.ConditionFalse, reasonStable, "no change in progress"
	}
	b.setCondition(v1alpha1.ServerConditionProgressing, status, reason, msg)
}

func (b *statusBuilder) dataInitialized() {
	b.next.DataInitializedTime, b.next.World = b.obs.dataInitialized, b.obs.world
	exit, exitMsg := exitReason(b.obs.pod)
	status, reason := metav1.ConditionFalse, v1alpha1.ServerReasonBootstrapPending
	msg := "the data directory is initialized when the server first accepts players"
	switch {
	case b.obs.dataInitialized != nil:
		status, reason, msg = metav1.ConditionTrue, reasonInitialized, "the data directory is initialized"
	case b.bootstrapFailed != "":
		reason, msg = v1alpha1.ServerReasonBootstrapFailed, b.bootstrapFailed
	case exit == agentv1.ReasonBootstrapFailed:
		reason, msg = v1alpha1.ServerReasonBootstrapFailed, exitMsg
	case b.bootstrapping != "":
		msg = b.bootstrapping
	}
	b.setCondition(v1alpha1.ServerConditionDataInitialized, status, reason, msg)
}

func (b *statusBuilder) storage() {
	pvc := b.obs.pvc
	if pvc == nil {
		return
	}
	next := &v1alpha1.StorageStatus{ClaimName: v1alpha1.ObjectName(pvc.Name)}
	if b.next.Storage != nil {
		next.UsedBytes = b.next.Storage.UsedBytes
	}
	if q, ok := pvc.Status.Capacity[corev1.ResourceStorage]; ok {
		next.Capacity = &q
	}
	b.next.Storage = next
}

func (b *statusBuilder) setCondition(typ string, status metav1.ConditionStatus, reason, msg string) {
	meta.SetStatusCondition(&b.next.Conditions, metav1.Condition{
		Type: typ, Status: status, Reason: reason, Message: kube.Truncate(msg, kube.MaxConditionMessage),
		ObservedGeneration: b.srv.Generation, LastTransitionTime: b.now,
	})
}

func waitingMessage(pod *corev1.Pod) string {
	cs := workload.ServerContainer(pod)
	if cs == nil || cs.State.Waiting == nil {
		return "no details"
	}
	if cs.State.Waiting.Message == "" {
		return cs.State.Waiting.Reason
	}
	return cs.State.Waiting.Reason + ": " + cs.State.Waiting.Message
}

// A retry after a container exit is still startup, not fresh provisioning.
// Keep reporting the runtime's exit reason until the retry or crash loop.
func waitingForContainer(pod *corev1.Pod) bool {
	cs := workload.ServerContainer(pod)
	return cs == nil || (cs.State.Running == nil && cs.State.Terminated == nil &&
		cs.RestartCount == 0 && cs.LastTerminationState.Terminated == nil)
}

func startingMessage(pod *corev1.Pod) string {
	if pod == nil {
		return "waiting for the Pod to be created"
	}
	if cs := workload.ServerContainer(pod); cs != nil && cs.State.Waiting != nil {
		return "waiting: " + waitingMessage(pod)
	}
	if pod.Status.Phase == corev1.PodPending {
		if c := workload.PodCondition(pod, corev1.PodScheduled); c != nil && c.Status != corev1.ConditionTrue {
			return "waiting to be scheduled: " + c.Message
		}
	}
	if waitingForContainer(pod) {
		return "waiting for the server container to start"
	}
	return "the server is starting and does not accept players yet"
}

func lastTermination(pod *corev1.Pod) *v1alpha1.TerminationStatus {
	cs := workload.ServerContainer(pod)
	if cs == nil || cs.LastTerminationState.Terminated == nil {
		return nil
	}
	t := cs.LastTerminationState.Terminated
	reason := cmp.Or(t.Reason, "Unknown")
	out := &v1alpha1.TerminationStatus{Reason: kube.Truncate(reason, 64), Message: kube.Truncate(t.Message, maxTerminationMsg), ExitCode: new(t.ExitCode)}
	if !t.FinishedAt.IsZero() {
		out.FinishedAt = &metav1.Time{Time: t.FinishedAt.UTC()}
	}
	return out
}

// runtimeReasons are the runtime's exit reasons (agent/v1) that conditions
// report as they are.
var runtimeReasons = map[string]bool{
	agentv1.ReasonInvalidConfig: true, agentv1.ReasonPrepareFailed: true, agentv1.ReasonBootstrapFailed: true,
	agentv1.ReasonAddonDownloadFailed: true, agentv1.ReasonAddonChecksumMismatch: true, agentv1.ReasonAddonConflict: true,
	agentv1.ReasonBedrockPackFailed: true, agentv1.ReasonAddonIncompatible: true, agentv1.ReasonServerExited: true, agentv1.ReasonAgentAPIFailed: true,
	agentv1.ReasonModpackDownloadFailed: true, agentv1.ReasonModpackChecksumMismatch: true, agentv1.ReasonModpackInvalid: true,
	agentv1.ReasonModpackIncompatible: true, agentv1.ReasonModpackConflict: true, agentv1.ReasonConfigFailed: true,
}

// exitReason parses the runtime's "<Reason>: <message>" termination message
// of the server container's last exit.
func exitReason(pod *corev1.Pod) (string, string) {
	t := lastTermination(pod)
	if t == nil || t.Message == "" {
		return "", ""
	}
	reason, msg, ok := strings.Cut(t.Message, ": ")
	if !ok || !runtimeReasons[reason] {
		return "", ""
	}
	return reason, kube.Truncate(msg, kube.MaxConditionMessage)
}

func degradedReason(obs *observed, run runDecision, sched scheduleResult) (string, string) {
	switch {
	case run.degraded != "":
		return run.degraded, run.degradedMsg
	case workload.CrashLooping(obs.pod):
		return v1alpha1.ServerReasonCrashLooping, "the server keeps crashing"
	case sched.refused != "":
		return v1alpha1.ServerReasonScheduledBackupFailed, "the scheduled backup could not be created: " + sched.refused
	case sched.degraded:
		return v1alpha1.ServerReasonScheduledBackupFailed, "the last scheduled backup failed"
	}
	return "", ""
}
