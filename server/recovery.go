package server

import (
	"context"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
	"github.com/qumine/operator/kube"
	"github.com/qumine/operator/queue"
	"github.com/qumine/operator/resolve"
	"github.com/qumine/operator/workload"
)

func recoveryComplete(req *v1alpha1.RecoveryRequest, status *v1alpha1.RecoveryStatus) bool {
	return status != nil && status.Name == req.Name && ptr.Equal(status.Backup, req.Backup) && status.Phase == v1alpha1.OperationCompleted
}

func recoveryStatus(req *v1alpha1.RecoveryRequest, phase v1alpha1.OperationPhase, message string, prior *v1alpha1.RecoveryStatus) *v1alpha1.RecoveryStatus {
	out := &v1alpha1.RecoveryStatus{Name: req.Name, Backup: req.Backup, Phase: phase, Message: kube.Truncate(message, 1024)}
	if prior != nil && prior.Name == req.Name && ptr.Equal(prior.Backup, req.Backup) {
		out.CheckedSelection = prior.CheckedSelection
	}
	return out
}

// recoverSelection keeps the existing template untouched until the normal
// restore controller commits a replacement claim. A recovery has one name
// across retries. Never replay a completed restore after its object expires.
func (r *Reconciler) recoverSelection(ctx context.Context, srv *v1alpha1.MinecraftServer, obs *observed, st *statusBuilder, in resolve.Input) (ctrl.Result, error) {
	req := srv.Spec.Recovery
	report := func(phase v1alpha1.OperationPhase, message string) (ctrl.Result, error) {
		st.next.Recovery = recoveryStatus(req, phase, message, srv.Status.Recovery)
		res := ctrl.Result{}
		if !queue.Done(phase) {
			res.RequeueAfter = 3 * time.Second
		}
		if phase == v1alpha1.OperationFailed || phase == v1alpha1.OperationPending {
			reason := v1alpha1.ServerReasonCheckingContent
			if phase == v1alpha1.OperationFailed {
				reason = v1alpha1.ServerReasonContentCheckFailed
			}
			st.setCondition(v1alpha1.ServerConditionUpdatePending, metav1.ConditionTrue, reason, message)
		}

		return res, r.writeStatus(ctx, srv, st)
	}
	fail := func(msg string) (ctrl.Result, error) { return report(v1alpha1.OperationFailed, msg) }
	// A suspension or an explicit stop always wins, including a failed check.
	if obs.sts != nil && mustStop(srv) && ptr.Deref(obs.sts.Spec.Replicas, 0) != 0 {
		if err := r.scaleToZero(ctx, obs.sts); err != nil {
			return ctrl.Result{}, err
		}
	}
	prior := srv.Status.Recovery
	if prior != nil && prior.Name == req.Name {
		if !ptr.Equal(prior.Backup, req.Backup) {
			return fail("This recovery name already belongs to a different backup.")
		}
		if prior.Phase == v1alpha1.OperationFailed {
			return fail(prior.Message)
		}
	}
	key := types.NamespacedName{Namespace: srv.Namespace, Name: string(req.Name)}
	var rs v1alpha1.MinecraftRestore
	found, err := kube.Get(ctx, r.APIReader, key, &rs)
	if err != nil {
		return ctrl.Result{}, err
	}
	if found {
		if !recovers(&rs, srv) {
			return fail("This recovery name is already in use.")
		}
		switch rs.Status.Phase {
		case v1alpha1.OperationCompleted:
			st.next.Upgrade = nil
			if !req.NewWorld {
				return report(v1alpha1.OperationCompleted, "The world and its saved selection were restored.")
			}
			if sb := rs.Status.SafetyBackup; sb != nil {
				st.next.Upgrade = &v1alpha1.UpgradeStatus{TargetHash: rs.Spec.ExpectedSelection, Backup: v1alpha1.LocalBackupReference{Name: sb.Name, UID: sb.UID}}
			}
			return report(v1alpha1.OperationCompleted, "The new world and its software are ready to start.")
		case v1alpha1.OperationFailed:
			if c := meta.FindStatusCondition(rs.Status.Conditions, v1alpha1.RestoreConditionSucceeded); c != nil && c.Message != "" {
				return fail(c.Message)
			}
			return fail("The world could not be restored.")
		default:
			return report(v1alpha1.OperationRunning, "Waiting for the safety backup and restore.")
		}
	}
	if prior != nil && prior.Name == req.Name && prior.Phase == v1alpha1.OperationRunning {
		return fail("The restore disappeared. Check the active world before requesting another restore.")
	}
	if (req.Backup == nil) != req.NewWorld {
		return fail("Choose one saved backup or a new world.")
	}
	// Create decodes its response into the restore, including the backup
	// reference. Keep that write separate from the cached recovery request.
	source := v1alpha1.DataSource{Backup: req.Backup.DeepCopy()}
	var saved *v1alpha1.RuntimeStatus // what the backup ran, nil for a new world
	if req.NewWorld {
		source.NewWorld = &v1alpha1.NewWorld{}
	} else {
		var problem string
		if saved, problem, err = r.recoveryBackup(ctx, srv); err != nil {
			return ctrl.Result{}, err
		} else if problem != "" {
			return fail(problem)
		}
	}
	candidate, problem := recoveryCandidate(in, source.NewWorld, saved)
	if problem != "" {
		return fail(problem)
	}
	desired := candidate.Desired
	plan := updatePlan{desired: desired, desiredHash: desired.Hash()}
	if desired.Pod.DownloadCache != "" {
		// The check may use the cache, and converge doesn't run before it. It goes on
		// without the cache if this fails, and needs only the Jobs' policy itself.
		if err := r.protect(ctx, srv, in.Class, desired); err != nil {
			logf.FromContext(ctx).Error(err, "applying the server's NetworkPolicies before its recovery")
		}
	}
	if err := r.checkContent(ctx, srv, &plan); err != nil {
		return ctrl.Result{}, err
	}
	switch plan.checkReason {
	case v1alpha1.ServerReasonCheckingContent:
		return report(v1alpha1.OperationPending, "Verifying the saved software, pack and addons.")
	case v1alpha1.ServerReasonContentCheckFailed:
		return fail(plan.checkMessage)
	}
	rt := resolve.RuntimeStatus(desired.Runtime)
	if desired.Runtime.Resolve {
		if plan.checked == nil || (saved != nil && *plan.checked != *saved && !plan.checked.SameInstallation(*saved)) {
			return fail("The verified installation differs from the backup.")
		}
		rt = *plan.checked
		if v := resolve.UnsupportedBlueMap(srv, rt); v != nil {
			return fail(v.Message)
		}
		pin := v1alpha1.CheckedRuntime{Request: candidate.RuntimeRequest, Runtime: *plan.checked}
		if srv.Status.CheckedRuntime == nil || *srv.Status.CheckedRuntime != pin {
			st.next.CheckedRuntime = &pin
			return report(v1alpha1.OperationPending, "The saved installation is verified.")
		}
	}
	selection := resolve.SelectionSHA256(resolve.RequestedContentSHA256(&srv.Spec), rt)
	// A user-writable restore spec cannot itself attest to a successful Job.
	// Persist the receipt through the server status subresource before creation.
	if claim := desired.Pod.PackImportClaim; claim != "" {
		receipt := resolve.PreparedSelection(selection, claim)
		if prior == nil || prior.Name != req.Name || prior.CheckedSelection != receipt {
			st.next.Recovery = recoveryStatus(req, v1alpha1.OperationPending, "The local server ZIP was verified.", nil)
			st.next.Recovery.CheckedSelection = receipt
			return ctrl.Result{RequeueAfter: time.Second}, r.writeStatus(ctx, srv, st)
		}
	}
	rs = v1alpha1.MinecraftRestore{
		Namespace: key.Namespace, Name: key.Name, Labels: workload.Selector(srv),
		OwnerReferences: workload.OwnerReferences(srv),
		Spec: v1alpha1.MinecraftRestoreSpec{ServerName: v1alpha1.ServerName(srv.Name), ServerUID: v1alpha1.UID(srv.UID), SafetyBackup: new(true),
			ExpectedPackImportClaim: v1alpha1.ObjectName(desired.Pod.PackImportClaim),
			ExpectedSelection:       selection, Source: source},
	}
	if err := r.Create(ctx, &rs); kube.Refused(err) {
		return fail("The recovery was refused. Check the server's restore policy and resource limits.")
	} else if err != nil && !apierrors.IsAlreadyExists(err) {
		return ctrl.Result{}, err
	}
	return report(v1alpha1.OperationRunning, "A safety backup will be taken before replacing the world.")
}

// recovers reports whether rs is the restore srv's recovery request created.
func recovers(rs *v1alpha1.MinecraftRestore, srv *v1alpha1.MinecraftServer) bool {
	req := srv.Spec.Recovery
	return metav1.IsControlledBy(rs, srv) && rs.Spec.ServerUID == v1alpha1.UID(srv.UID) &&
		ptr.Equal(rs.Spec.Source.Backup, req.Backup) && (rs.Spec.Source.NewWorld != nil) == req.NewWorld &&
		rs.Spec.ExpectedSelection != "" && queue.WantsSafetyBackup(rs)
}

// recoveryBackup reads the runtime of the backup a recovery asks for. problem
// says why that backup cannot be recovered.
func (r *Reconciler) recoveryBackup(ctx context.Context, srv *v1alpha1.MinecraftServer) (saved *v1alpha1.RuntimeStatus, problem string, err error) {
	ref := srv.Spec.Recovery.Backup
	var b v1alpha1.MinecraftBackup
	found, err := kube.Get(ctx, r.APIReader, types.NamespacedName{Namespace: srv.Namespace, Name: string(ref.Name)}, &b)
	if err != nil {
		return nil, "", err
	}
	if !found || b.UID != types.UID(ref.UID) || b.Spec.ServerUID != v1alpha1.UID(srv.UID) || string(b.Spec.ServerName) != srv.Name ||
		!b.DeletionTimestamp.IsZero() || b.Status.Phase != v1alpha1.OperationCompleted {
		return nil, "The selected backup is no longer available for this server.", nil
	}
	saved = b.Status.Runtime
	if saved == nil || saved.Image == "" || b.Status.ContentSHA256 != resolve.RequestedContentSHA256(&srv.Spec) {
		return nil, "The proposed software, pack or addons do not match the saved selection.", nil
	}
	return saved, "", nil
}

// recoveryCandidate resolves what the recovered server starts from against
// the approved catalog, not the current volume. It can be older than the
// live world but must match saved, the backup's runtime. problem says why
// there is none.
func recoveryCandidate(in resolve.Input, newWorld *v1alpha1.NewWorld, saved *v1alpha1.RuntimeStatus) (candidate resolve.Result, problem string) {
	in.Applied, in.World, in.NewWorld = nil, nil, newWorld
	in.Initialized = newWorld == nil
	srv := *in.Server
	srv.Status.CheckedRuntime = nil
	in.Server = &srv
	candidate = resolve.Compute(in)
	if v := candidate.Blocked; v != nil {
		return candidate, v.Message
	}
	if len(candidate.Violations) > 0 {
		return candidate, candidate.Violations[0].Message
	}
	if saved == nil {
		return candidate, ""
	}
	desired := candidate.Desired
	switch {
	case desired.Runtime.Resolve:
		// The installation checksum is only known after the verification Job,
		// so pin the saved loader and build here and defer the installation
		// match to the verified-result gate below.
		desired.Server.Software.LoaderVersion = saved.LoaderVersion
		desired.Server.Software.Build = saved.Build
	case resolve.RuntimeStatus(desired.Runtime).SameInstallation(*saved):
		// Exact match, or the same game, loader, build, data version and
		// installation on an approved successor image (for example a Server
		// release that only rebuilt the image): restore the saved world on
		// the current catalog image.
	default:
		return candidate, "The game version, build, loader or installation in the catalog differs from the backup."
	}
	return candidate, ""
}
