// Package server reconciles MinecraftServers: it renders and runs a server's
// objects, sleeps and wakes it, applies updates, takes its scheduled,
// before-update and final backups, and reports its status.
package server

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	agentv1 "github.com/qumine/operator/api/agent/v1"
	gatewayv1alpha1 "github.com/qumine/operator/api/gateway/v1alpha1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
	runtimev1 "github.com/qumine/operator/api/runtime/v1"

	"github.com/qumine/operator/agent"
	"github.com/qumine/operator/kube"
	"github.com/qumine/operator/queue"
	"github.com/qumine/operator/resolve"
	"github.com/qumine/operator/sandbox"
	"github.com/qumine/operator/serverclass"
	"github.com/qumine/operator/workload"
)

const (
	fieldOwner = "qumine-operator"
	// Finalizer keeps a server until its final backup is verified and
	// its volume is deleted.
	Finalizer = "qumine.io/server"
)

type Reconciler struct {
	client.Client
	// APIReader reads Secrets, which the manager does not cache, and the
	// StatefulSet a pass just applied.
	APIReader         client.Reader
	Network           sandbox.NetworkOptions
	OperatorNamespace string
	CABundle          string
	DownloadProxy     string
	DownloadMirrors   map[string]string
	Agents            *agent.Keyring
	AgentClient       agentClient
	Events            events.EventRecorder
	mem               memory
	// poller polls agents once SetupWithManager made it.
	poller *poller
	// Discover once at startup. No route reads or watches on standalone clusters.
	DisableGateway bool
	gatewayProblem string
}

// agentClient is what the server controller uses of the agent API.
type agentClient interface {
	Status(ctx context.Context, ep agent.Endpoint) (agentv1.Status, error)
}

type observed struct {
	accessGeneration int64 // stamped on the access ConfigMap in this pass
	class            *v1alpha1.MinecraftServerClass
	// classProblem explains a missing class.
	classProblem string
	catalog      *v1alpha1.MinecraftRuntimeCatalog
	sts          *appsv1.StatefulSet
	pvc          *corev1.PersistentVolumeClaim
	pod          *corev1.Pod
	route        *gatewayv1alpha1.MinecraftRoute
	svc          *corev1.Service
	// portsSvc is the Service that publishes spec.ports beside a gateway.
	portsSvc *corev1.Service

	// What the StatefulSet's Pod template references.
	applied           *resolve.Applied
	appliedHash       string
	configRevision    configRevision
	appliedGeneration int64
	appliedClass      *v1alpha1.AppliedClassStatus
	// staleTemplate means the live StatefulSet is gone or names another
	// configuration, so the cached one's missing ConfigMap says nothing.
	staleTemplate bool

	// claimName is the active data volume (workload.AnnotationVolume).
	claimName string

	// From the PVC's annotations.
	world           *v1alpha1.WorldStatus
	dataInitialized *metav1.Time
	volumeSize      *resource.Quantity
	newWorld        *v1alpha1.NewWorld
}

func (r *Reconciler) Reconcile(ctx context.Context, req reconcile.Request) (ctrl.Result, error) {
	return kube.RequeueOnConflict(r.reconcile(ctx, req))
}

func (r *Reconciler) reconcile(ctx context.Context, req reconcile.Request) (ctrl.Result, error) {
	var srv v1alpha1.MinecraftServer
	// The cache supplies the nested fields. Detach before finalization,
	// patching metadata or decoding an API write into this object.
	if err := r.Get(ctx, req.NamespacedName, &srv, client.UnsafeDisableDeepCopy); err != nil {
		if apierrors.IsNotFound(err) {
			r.pollAgent(ctx, req.NamespacedName, nil, nil)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !srv.DeletionTimestamp.IsZero() {
		r.pollAgent(ctx, req.NamespacedName, nil, nil)
		return r.finalize(ctx, srv.DeepCopy())
	}
	if !slices.Contains(srv.Finalizers, Finalizer) {
		srv = *srv.DeepCopy()
		if err := kube.SetFinalizer(ctx, r.Client, &srv, Finalizer, true); err != nil {
			return ctrl.Result{}, err
		}
	}

	obs, err := r.observe(ctx, &srv)
	if err != nil {
		return ctrl.Result{}, err
	}
	r.pollAgent(ctx, req.NamespacedName, &srv, obs.pod)
	if obs.staleTemplate {
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	// Revocation takes precedence over a replacement check or recovery.
	// A running Pod retains its mounts until it terminates.
	revoked := obs.sts != nil && revokedImport(obs.sts.Spec.Template.Spec.Volumes, obs.class)
	if revoked && ptr.Deref(obs.sts.Spec.Replicas, 0) > 0 {
		if err := r.scaleToZero(ctx, obs.sts); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	pullSecret := ""
	if obs.catalog != nil && obs.catalog.Spec.ImagePullSecretRef != nil {
		if pullSecret, err = r.ensurePullSecret(ctx, &srv, obs.catalog); err != nil {
			return ctrl.Result{}, err
		}
	}
	caBundle, err := r.ensureCABundle(ctx, &srv)
	if err != nil {
		return ctrl.Result{}, err
	}
	input := resolve.Input{
		WorldClaim:    claimName(&srv, obs.claimName),
		ServerMetrics: r.Network.ServerMetricsNamespace != "",
		Server:        &srv, Class: obs.class, Catalog: obs.catalog, ClassProblem: obs.classProblem,
		GatewayProblem: r.gatewayProblem,
		Applied:        obs.applied, World: obs.world, Initialized: obs.dataInitialized != nil, NewWorld: obs.newWorld, VolumeSize: obs.volumeSize,
		PullSecretName: pullSecret, CABundleName: caBundle, DownloadProxy: r.DownloadProxy,
		DownloadMirrors: r.DownloadMirrors, CatalogMirror: r.Network.MirrorURL(),
	}
	p := resolve.Compute(input)
	st := newStatusBuilder(&srv, obs, time.Now())

	backups, err := queue.ServerBackups(ctx, r.Client, &srv)
	if err != nil {
		return ctrl.Result{}, err
	}
	ops, err := queue.Pending(ctx, r.Client, &srv, backups)
	if err != nil {
		return ctrl.Result{}, err
	}
	// An ordinary restore can also interrupt a pending content check.
	activeRestore := queue.ActiveRestore(ops)
	if activeRestore != nil || srv.Status.Recovery != nil && srv.Status.Recovery.Phase == v1alpha1.OperationPending {
		if err := r.cancelChecks(ctx, &srv, func(j *batchv1.Job) bool { return revokedImport(j.Spec.Template.Spec.Volumes, obs.class) }); err != nil {
			return ctrl.Result{}, err
		}
	}
	// A blocked server is held too: the restore waits for its hold.
	if rs := activeRestore; rs != nil {
		if req := srv.Spec.Recovery; req != nil && string(req.Name) == rs.Name {
			st.next.Recovery = recoveryStatus(req, v1alpha1.OperationRunning, "Restoring the world and its saved software.", srv.Status.Recovery)
		}
		return r.holdForRestore(ctx, &srv, obs, p, st, rs)
	}
	if r.poller != nil {
		r.poller.release(req.NamespacedName)
	}
	if req := srv.Spec.Recovery; req != nil && !recoveryComplete(req, srv.Status.Recovery) {
		return r.recoverSelection(ctx, &srv, obs, st, input)
	}
	captureHeld := queue.CaptureRunning(ops, v1alpha1.BackupCapturedByOperator)
	bootstrap := obs.dataInitialized == nil && srv.Spec.Bootstrap != nil && srv.Spec.Bootstrap.Backup != nil
	// Starting and cancelling must use the same decision, including when
	// only the import source changed after a restore.
	var plan updatePlan
	if p.Desired != nil {
		plan = planUpdate(&srv, obs, p.Desired, time.Now())
	}
	prepared, check := plan.contentDecision(obs)
	// Reverting an edit can leave no replacement Job to cancel the previous one.
	if c := meta.FindStatusCondition(srv.Status.Conditions, v1alpha1.ServerConditionUpdatePending); c != nil && c.Reason == v1alpha1.ServerReasonCheckingContent && !check {
		if err := r.cancelChecks(ctx, &srv, func(*batchv1.Job) bool { return true }); err != nil {
			return ctrl.Result{}, err
		}
	}
	if p.Blocked != nil || bootstrap {
		// These paths skip the files Pod reaper but still publish status.
		gone, err := workload.FilesPodGone(ctx, r.Client, &srv)
		if err != nil {
			return ctrl.Result{}, err
		}
		st.volumeHeld(captureHeld, !gone)
	}
	if p.Blocked != nil {
		// runStrategy Stopped always applies, even without a class. Nor
		// does a template whose configuration is unknown start.
		stop := revoked || srv.Spec.RunStrategy == v1alpha1.RunStopped || p.Accepted.RunStrategy == v1alpha1.RunStopped ||
			srv.Spec.EULA == nil || !srv.Spec.EULA.Accepted
		if obs.sts != nil && obs.applied == nil {
			stop, st.cannotStart, st.replicas = true, configurationUnknown, new(int32(0))
		}
		// Never hold joins for a start that cannot come.
		if stop && obs.route != nil {
			state := RouteStopped
			if st.cannotStart != "" && srv.Spec.RunStrategy != v1alpha1.RunStopped {
				state = RouteFailed
			}
			if err := r.ensure(ctx, &srv, drainedRoute(&srv, obs.class, obs.route, state)); err != nil {
				return ctrl.Result{}, err
			}
		}
		if stop && obs.sts != nil && ptr.Deref(obs.sts.Spec.Replicas, 0) != 0 {
			if err := r.scaleToZero(ctx, obs.sts); err != nil {
				return ctrl.Result{}, err
			}
		}
		st.blocked(p.Blocked)
		return ctrl.Result{}, r.writeStatus(ctx, &srv, st)
	}
	if bootstrap && p.RuntimeRequest == "" {
		return r.bootstrap(ctx, &srv, p, st)
	}

	// The cache may not show our own last write yet. Acting on an older
	// spec than the one already applied could flip the template back.
	if obs.appliedGeneration > srv.Generation {
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}

	run := r.decideRun(&srv, obs, p, stopGracePeriod(obs.class), queue.CaptureRunning(ops, v1alpha1.BackupCapturedByAgent))
	if captureHeld && run.replicas > 0 {
		// A Job reads the volume; a start (a wake) waits for it.
		st.startWait = "waiting for the backup to release the data volume"
		run.replicas = 0
	}
	if run.persistWakeFirst {
		// The baseline must be durable before wakeOnJoin is enabled. A clean
		// exit that starts the sleep must still be new on the next pass.
		st.wake(run.wake)
		st.keepLastTermination = true
		return ctrl.Result{RequeueAfter: time.Second}, r.writeStatus(ctx, &srv, st)
	}

	if check {
		if err := r.checkContent(ctx, &srv, &plan); err != nil {
			return ctrl.Result{}, err
		}
		if plan.checked != nil {
			// Resolve again with the verified data version, before a
			// backup, restore, volume creation or change to the template.
			srv.Status.CheckedRuntime = &v1alpha1.CheckedRuntime{Request: p.RuntimeRequest, Runtime: *plan.checked}
			return ctrl.Result{RequeueAfter: time.Second}, r.updateStatus(ctx, &srv)
		}
		if plan.checkReason != "" && (obs.applied == nil || bootstrap) {
			st.setCondition(v1alpha1.ServerConditionUpdatePending, metav1.ConditionTrue, plan.checkReason, plan.checkMessage)
			if plan.checkReason == v1alpha1.ServerReasonCheckingContent {
				st.startWait = plan.checkMessage
				return ctrl.Result{RequeueAfter: 5 * time.Second}, r.writeStatus(ctx, &srv, st)
			}
			st.blocked(&resolve.Violation{Path: "spec.software", Reason: plan.checkReason, Message: plan.checkMessage})
			return ctrl.Result{}, r.writeStatus(ctx, &srv, st)
		}
		if plan.checkReason != "" {
			// Retain the old template, replica count is still controlled
			// normally so a user can stop a server with an invalid update.
			plan.full = false
			if run.replicas > 0 && !workload.Started(obs.pod) {
				run.replicas = 0
				if plan.checkReason == v1alpha1.ServerReasonContentCheckFailed {
					st.cannotStart = plan.checkMessage
					run.route = RouteOptions{State: RouteFailed, Drain: true}
				} else {
					st.startWait = plan.checkMessage
				}
			}
			if plan.checkReason == v1alpha1.ServerReasonCheckingContent {
				run.after(5 * time.Second)
			}
		}
	}
	// A change of software or installed content waits for a BeforeUpdate backup taken
	// from the stopped volume.
	gate := ""
	if !prepared && plan.full && !plan.same && beforeUpdateNeeded(&srv, obs, p.Desired) {
		key := beforeUpdateKey(&srv, obs.appliedGeneration, plan.desiredHash)
		var phase v1alpha1.OperationPhase
		var refused string
		if obs.class.Spec.Backups == nil {
			phase, refused = v1alpha1.OperationFailed, "the selected server class has no backup location"
		} else {
			phase, refused, err = r.beforeUpdatePhase(ctx, &srv, key)
			if err != nil {
				return ctrl.Result{}, err
			}
		}
		gate, st.backupRefused = key.Name, refused
		if refused != "" {
			// Fixing the refusal brings no event, so the create is retried.
			run.after(30 * time.Second)
		}
		if phase == v1alpha1.OperationCompleted {
			// Journal the exact rollback point before submitting the template.
			// A crash after SSA must not lose it, or select the latest backup.
			var b v1alpha1.MinecraftBackup
			if err := r.APIReader.Get(ctx, key, &b); err != nil {
				return ctrl.Result{}, client.IgnoreNotFound(err)
			}
			if b.Spec.Trigger != v1alpha1.BackupBeforeUpdate || string(b.Spec.ServerUID) != string(srv.UID) ||
				b.Status.Phase != v1alpha1.OperationCompleted || !b.DeletionTimestamp.IsZero() {
				return ctrl.Result{RequeueAfter: time.Second}, nil
			}
			point := v1alpha1.UpgradeStatus{TargetHash: p.Desired.SelectionSHA256(), Backup: v1alpha1.LocalBackupReference{Name: v1alpha1.ObjectName(b.Name), UID: v1alpha1.UID(b.UID)}}
			// When correcting a failed rollout the latest capture can itself
			// contain a broken installation. Keep the original working point.
			if b.Status.Unready && srv.Status.Upgrade != nil {
				point.Backup = srv.Status.Upgrade.Backup
			}
			if srv.Status.Upgrade == nil || *srv.Status.Upgrade != point {
				srv.Status.Upgrade = &point
				return ctrl.Result{RequeueAfter: time.Second}, r.updateStatus(ctx, &srv)
			}
		}
		plan.waitForBackup(phase)
		if plan.backupGate == gateRunning && run.replicas > 0 {
			st.startWait = "waiting for the backup before updating the server"
			run.replicas = 0
		}
	}
	tmpl := plan.template(&srv, obs)
	// A kept template stays stopped while its runtime cannot open the world
	// on the volume (a restore brought back a newer one) or its
	// configuration is unknown. Joins then get the failure message instead
	// of being held for a start.
	why := configurationUnknown
	if tmpl.applied != nil {
		why = cannotOpen(resolve.RuntimeStatus(tmpl.applied.Runtime), obs.world)
		if claim := tmpl.applied.Pod.PackImportClaim; claim != "" && claim != string(obs.class.Spec.PackImportClaim) {
			why = "the class no longer permits the applied pack import claim"
		}
	}
	if why != "" && run.replicas > 0 {
		run.replicas, st.cannotStart = 0, why
		run.route = RouteOptions{State: RouteFailed, Drain: true}
	}
	// Bedrock must advertise the load balancer's address: a server that does
	// not run yet waits for it. One that runs keeps its environment.
	bedrock := bedrockPodFor(&srv, obs.class, obs.svc)
	if tmpl.applied != nil && tmpl.applied.Runtime.Type == runtimev1.SoftwareBedrock {
		bedrock = nativeBedrockPod(tmpl.applied.Server, obs.class, obs.svc)
	} else if tmpl.applied != nil && srv.Spec.Bedrock != nil && (slices.ContainsFunc(tmpl.applied.Server.Addons, resolve.IsLegacyGeyser) || !plan.full && !plan.same) {
		// The translator, its backend and its authentication settings must
		// roll together, even if a content check or backup delays the update.
		bedrock = bedrockPod{env: templateBedrockEnv(obs.sts)}
	}
	if bedrock.wait != "" && run.replicas > 0 && !workload.Started(obs.pod) {
		run.replicas, st.startWait = 0, bedrock.wait
	}
	if err := r.cancelSupersededUpdateBackups(ctx, &srv, backups, gate); err != nil {
		return ctrl.Result{}, err
	}
	reap, filesGone, err := r.reapFilesPod(ctx, &srv, run.replicas > 0 || captureHeld || plan.backupGate == gateRunning)
	if err != nil {
		return ctrl.Result{}, err
	}
	run.after(reap)
	st.volumeHeld(captureHeld, !filesGone)
	if !filesGone && run.replicas > 0 {
		// Both Pods could mount the volume on one node. A start (a wake)
		// waits; its removal of AnnotationSleeping keeps it pending.
		st.startWait = "waiting for the file manager to release the data volume"
		run.replicas = 0
		run.after(5 * time.Second)
	}

	// Publish the transition before applying resources, even if a slow or
	// failed apply delays the full report. Only the final report may advance
	// the wake counter, request tokens or applied generation.
	if obs.pod == nil && (run.replicas > 0 || st.startWait != "") && srv.Status.Phase != v1alpha1.ServerProvisioning {
		st.announceProvisioning()
		if err := r.updateStatus(ctx, &srv); err != nil {
			return ctrl.Result{}, err
		}
	}
	if err := r.reconcileVolume(ctx, &srv, obs, p.StorageSize); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.reconcileSupporting(ctx, &srv, obs); err != nil {
		return ctrl.Result{}, err
	}

	usage, session, persistAfter := r.accountUsage(&srv, obs.pod, annotation(obs.sts, annLastSession))
	st.usage(usage)
	run.after(persistAfter)
	sched, err := r.scheduleBackups(ctx, &srv, obs.class, backups, annotation(obs.sts, annLastScheduled), obs.dataInitialized != nil)
	if err != nil {
		return ctrl.Result{}, err
	}
	annotations, err := stsAnnotations(tmpl.generation, tmpl.class)
	if err != nil {
		return ctrl.Result{}, err
	}
	maps.Copy(annotations, run.annotations)
	annotations[annLastSession] = session
	annotations[annLastScheduled] = sched.lastScheduled
	// An empty value releases the annotation from the field manager.
	maps.DeleteFunc(annotations, func(_, value string) bool { return value == "" })
	stateRV := ""
	if obs.sts != nil {
		stateRV = obs.sts.ResourceVersion
	}
	// A restore switches a stopped server's volume. The template a failed
	// BeforeUpdate backup keeps still mounts the replaced one, and is
	// rendered again on the restored one before it starts; one whose
	// configuration is unknown never starts.
	remount := tmpl.applied != nil && obs.sts != nil && workload.TemplateClaim(obs.sts) != obs.claimName
	// Turning spec.bedrock on or off, or a new load balancer address,
	// changes Geyser's environment at once: the template's configuration
	// stays, and the server restarts.
	rebedrock := tmpl.applied != nil && obs.sts != nil && bedrock.wait == "" && !sameEnv(templateBedrockEnv(obs.sts), bedrock.env)
	// Dynamic Bedrock addresses and transitions must always be rendered.
	stopped := plan.full && run.replicas == 0 && bedrock.wait == "" && len(bedrock.env) == 0 && !remount && !rebedrock
	stamp := stoppedTemplate{digest: plan.desiredDigest, claim: obs.claimName, restart: tmpl.token, configVersion: obs.configRevision.resourceVersion}
	reuse := stopped && r.stoppedCurrent(&srv, obs, plan, stamp)
	full := plan.full && !reuse
	if full {
		cm, err := ConfigMap(&srv, tmpl.applied, tmpl.hash)
		if err != nil {
			return ctrl.Result{}, err
		}
		stamp.configVersion, err = r.ensureVersion(ctx, &srv, cm)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("applying config: %w", err)
		}
	}
	if full || remount || rebedrock {
		in := StatefulSetInput{Applied: tmpl.applied, Hash: tmpl.hash, ClaimName: obs.claimName, RestartToken: tmpl.token,
			Replicas: run.replicas, ResourceVersion: stateRV, BedrockEnv: bedrock.env}
		// Apply the run state against the version we just ensured. A concurrent
		// change must cause a conflict rather than being adopted by a later GET.
		stateRV, err = r.ensureVersion(ctx, &srv, StatefulSet(&srv, in))
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("applying StatefulSet: %w", err)
		}
		if stopped && stateRV != "" {
			r.rememberStopped(&srv, stamp)
		}
		if stateRV == "" {
			fresh := &appsv1.StatefulSet{}
			if err := r.APIReader.Get(ctx, types.NamespacedName{Namespace: srv.Namespace, Name: workload.StatefulSetName(&srv)}, fresh); err != nil {
				return ctrl.Result{}, err
			}
			stateRV = fresh.ResourceVersion
		}
	}
	if run.route.State == RouteStarting {
		run.route.State = startupState(obs, tmpl, plan)
		if run.route.State == RouteFailed {
			run.route.WakeOnJoin = false
		}
	}
	// The route goes first: the drain-start marker below must never be
	// recorded for a drain that was not published. A template whose
	// configuration is unknown never starts; the route follows the update.
	if len(p.Hostnames) == 0 {
		if obs.route != nil {
			if err := r.Delete(ctx, obs.route); client.IgnoreNotFound(err) != nil {
				return ctrl.Result{}, err
			}
		}
	} else if err := r.applyRoute(ctx, &srv, obs, p.Hostnames, cmp.Or(tmpl.applied, p.Desired), run.route); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.applyRunState(ctx, &srv, run.replicas, annotations, stateRV); err != nil {
		return ctrl.Result{}, err
	}
	// The status mirrors the sleep request the StatefulSet now records.
	st.next.ObservedSleepRequest = annotations[annSleepRequest]
	if annotations[annSleepRequest] != annotation(obs.sts, annSleepRequest) {
		r.sleepEvent(&srv, run)
	}
	if err := r.unstickPod(ctx, obs.pod, tmpl); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.collectConfigMaps(ctx, &srv, tmpl.hash, plan.desiredHash, obs.pod); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.trackWorld(ctx, srv.UID, obs, tmpl.applied, tmpl.hash); err != nil {
		return ctrl.Result{}, err
	}
	st.next.LastBackup = lastBackup(backups)
	return r.report(ctx, &srv, obs, p, plan, tmpl, run, sched, st)
}

// sleepEvent tells kubectl users what a new sleep request, just recorded,
// led to.
func (r *Reconciler) sleepEvent(srv *v1alpha1.MinecraftServer, run runDecision) {
	if r.Events == nil {
		return
	}
	switch run.sleepOutcome {
	case sleepRequested:
		r.Events.Eventf(srv, nil, corev1.EventTypeNormal, "SleepRequested", "Sleep", "going to sleep at the user's request")
	case sleepNoHostnames, sleepNotApplicable:
		r.Events.Eventf(srv, nil, corev1.EventTypeNormal, "SleepRequestIgnored", "Sleep",
			"spec.sleepRequest is recorded without effect: %s", run.sleepIgnored)
	}
}

// holdForRestore stops the server for rs and, once the Jobs' NetworkPolicy
// is applied as the last step, records rs's UID on it: the restore starts
// its work only then. The restore replaces the world, the access files
// with it, so status.access and the agent's reading are dropped; only the
// restored server's agent publishes again.
func (r *Reconciler) holdForRestore(ctx context.Context, srv *v1alpha1.MinecraftServer, obs *observed, p resolve.Result,
	st *statusBuilder, rs *v1alpha1.MinecraftRestore) (ctrl.Result, error) {
	if r.poller != nil {
		r.poller.hold(client.ObjectKeyFromObject(srv))
	}
	st.next.Access = nil
	if obs.sts != nil && ptr.Deref(obs.sts.Spec.Replicas, 0) != 0 {
		if err := r.scaleToZero(ctx, obs.sts); err != nil {
			return ctrl.Result{}, err
		}
	}
	if _, _, err := r.reapFilesPod(ctx, srv, true); err != nil {
		return ctrl.Result{}, err
	}
	if obs.applied != nil && len(p.Hostnames) > 0 {
		if err := r.applyRoute(ctx, srv, obs, p.Hostnames, obs.applied, RouteOptions{State: RouteRestoring, Drain: true}); err != nil {
			return ctrl.Result{}, err
		}
	} else if obs.route != nil {
		// Without the configuration's PROXY protocol or hostnames, the route
		// keeps its own, and joins still get the restore response.
		if err := r.ensure(ctx, srv, drainedRoute(srv, obs.class, obs.route, RouteRestoring)); err != nil {
			return ctrl.Result{}, err
		}
	}
	if err := r.applyJobPolicy(ctx, srv, string(rs.UID)); err != nil {
		return ctrl.Result{}, err
	}
	if p.Blocked != nil {
		st.blocked(p.Blocked)
	} else {
		st.violations(p.Violations)
	}
	st.restoring = rs.Name
	st.volumeHeld(false, false)
	return ctrl.Result{RequeueAfter: 10 * time.Second}, r.writeStatus(ctx, srv, st)
}

// bootstrap fills a new server's first volume from spec.bootstrap.backup.
func (r *Reconciler) bootstrap(ctx context.Context, srv *v1alpha1.MinecraftServer, p resolve.Result, st *statusBuilder) (ctrl.Result, error) {
	if err := r.applyJobPolicy(ctx, srv, ""); err != nil {
		return ctrl.Result{}, err
	}
	rs, err := r.bootstrapRestore(ctx, srv)
	if err != nil {
		return ctrl.Result{}, err
	}
	st.violations(p.Violations)
	if string(rs.Spec.ServerUID) != string(srv.UID) {
		// A previous server's (this one was recreated under its name), or
		// one a user created; its deletion need not enqueue this server.
		if !rs.DeletionTimestamp.IsZero() {
			st.bootstrapping = fmt.Sprintf("waiting for MinecraftRestore %q of another server to be deleted", rs.Name)
			return ctrl.Result{RequeueAfter: 5 * time.Second}, r.writeStatus(ctx, srv, st)
		}
		st.bootstrapFailed = fmt.Sprintf("MinecraftRestore %q belongs to another server; delete it to bootstrap this one", rs.Name)
		return ctrl.Result{RequeueAfter: 30 * time.Second}, r.writeStatus(ctx, srv, st)
	}
	switch rs.Status.Phase {
	case v1alpha1.OperationFailed:
		msg := "restoring the bootstrap backup failed"
		if c := meta.FindStatusCondition(rs.Status.Conditions, v1alpha1.RestoreConditionSucceeded); c != nil {
			msg += ": " + c.Message
		}
		st.bootstrapFailed = msg
		return ctrl.Result{}, r.writeStatus(ctx, srv, st)
	case v1alpha1.OperationCompleted:
		// The cache can lag behind the restore's commit; an uncached read
		// tells that from a volume deleted since.
		vol, err := workload.Volumes(ctx, r.APIReader, srv)
		if err != nil {
			return ctrl.Result{}, err
		}
		if vol.Initialized() {
			return ctrl.Result{RequeueAfter: time.Second}, nil
		}
		st.bootstrapFailed = fmt.Sprintf("the bootstrapped volume no longer exists; delete MinecraftRestore %q to bootstrap again", rs.Name)
		return ctrl.Result{}, r.writeStatus(ctx, srv, st)
	default:
		st.bootstrapping = "restoring the bootstrap backup"
		return ctrl.Result{RequeueAfter: 5 * time.Second}, r.writeStatus(ctx, srv, st)
	}
}

func (r *Reconciler) report(ctx context.Context, srv *v1alpha1.MinecraftServer, obs *observed, p resolve.Result,
	plan updatePlan, tmpl appliedTemplate, run runDecision, sched scheduleResult, st *statusBuilder) (ctrl.Result, error) {
	violations := p.Violations
	if sched.violation != nil {
		violations = append(violations, *sched.violation)
	}
	st.violations(violations)
	if u := st.next.Upgrade; u != nil {
		switch {
		case tmpl.applied == nil || u.TargetHash != tmpl.applied.SelectionSHA256():
			st.next.Upgrade = nil
		case obs.pod != nil && obs.pod.Annotations[AnnotationConfigHash] == tmpl.hash:
			if workload.Ready(obs.pod) {
				st.next.Upgrade = nil
			} else if workload.Started(obs.pod) || lastTermination(obs.pod) != nil {
				u.AttemptedContentSHA256 = resolve.ContentSHA256(tmpl.applied.Server)
			}
		}
	}
	st.next.ObservedRestartRequest = tmpl.token
	if tmpl.applied != nil {
		st.next.Runtime = new(resolve.RuntimeStatus(tmpl.applied.Runtime))
	}
	st.next.AppliedGeneration, st.next.AppliedClass = tmpl.generation, tmpl.class
	st.replicas, st.sleeping = &run.replicas, run.sleeping
	st.goingToSleep = goingToSleep(run)
	st.updatePending(!plan.full && !plan.same, plan.platformOnly, obs)
	if plan.checkReason != "" {
		st.setCondition(v1alpha1.ServerConditionUpdatePending, metav1.ConditionTrue, plan.checkReason, plan.checkMessage)
	}
	if plan.backupGate != "" {
		st.beforeUpdate(plan.backupGate)
	}
	st.next.PlatformUpdatePendingSince = plan.pendingSince
	st.wake(run.wake)
	st.activity(run.activity)
	st.next.NextScheduledBackupTime = sched.next
	st.degraded(degradedReason(obs, run, sched))
	javaPort, bedrockPort, err := r.listenerPorts(ctx, obs.class)
	if err != nil {
		return ctrl.Result{}, err
	}
	primaryPort := javaPort
	if nativeBedrock(srv) {
		primaryPort = bedrockPort
	}
	st.routable(p.Hostnames, primaryPort)
	st.bedrock(p.Hostnames, bedrockPort)
	st.ports()
	if r.poller != nil {
		if a, ok := r.poller.reading(client.ObjectKeyFromObject(srv)); ok {
			st.players(a.players)
			st.voice = a.currentVoice(obs.pod, time.Now())
			st.geyser, st.blueMap = a.currentSidecars(obs.pod, time.Now())
			if a.used {
				st.usedBytes(a.usedBytes)
			}
		}
	}

	res := ctrl.Result{}
	for _, d := range []time.Duration{run.requeue, sched.requeue, overdueRequeue(obs.class, plan.pendingSince, time.Now())} {
		if d > 0 && (res.RequeueAfter == 0 || d < res.RequeueAfter) {
			res.RequeueAfter = d
		}
	}
	return res, r.writeStatus(ctx, srv, st)
}

func (r *Reconciler) observe(ctx context.Context, srv *v1alpha1.MinecraftServer) (*observed, error) {
	obs := &observed{}
	ns := srv.Namespace
	class, problem, err := serverclass.ResolveCached(ctx, r.Client, srv)
	if err != nil {
		return nil, err
	}

	obs.class, obs.classProblem = class, problem
	if class != nil {
		cat := &v1alpha1.MinecraftRuntimeCatalog{}
		found, err := kube.GetReadOnly(ctx, r.Client, types.NamespacedName{Name: string(class.Spec.CatalogName)}, cat)
		if err != nil {
			return nil, err
		}
		if found {
			obs.catalog = cat
		}
	}
	vol, err := workload.ObserveVolumes(ctx, r.Client, srv)
	if err != nil {
		return nil, err
	}
	obs.sts, obs.claimName, obs.pvc = vol.StatefulSet, vol.Claim, vol.PVC
	if obs.pod, err = workload.ServerPod(ctx, r.Client, srv); err != nil {
		return nil, err
	}
	if r.gatewayProblem == "" {
		route := &gatewayv1alpha1.MinecraftRoute{}
		found, err := kube.GetReadOnly(ctx, r.Client, types.NamespacedName{Namespace: ns, Name: RouteName(srv)}, route)
		if err != nil {
			return nil, err
		}
		if found {
			obs.route = route
		}
	}
	svc := &corev1.Service{}
	found, err := kube.GetReadOnly(ctx, r.Client, types.NamespacedName{Namespace: ns, Name: ServiceName(srv)}, svc)
	if err != nil {
		return nil, err
	}
	if found {
		obs.svc = svc
	}
	portsSvc := &corev1.Service{}
	found, err = kube.GetReadOnly(ctx, r.Client, types.NamespacedName{Namespace: ns, Name: PortsServiceName(srv)}, portsSvc)
	if err != nil {
		return nil, err
	}
	if found && metav1.IsControlledBy(portsSvc, srv) {
		obs.portsSvc = portsSvc
	}

	if obs.sts != nil {
		a := obs.sts.Annotations
		obs.appliedGeneration, _ = strconv.ParseInt(a[AnnotationAppliedGeneration], 10, 64)
		if raw := a[AnnotationAppliedClass]; raw != "" {
			var c v1alpha1.AppliedClassStatus
			if err := json.Unmarshal([]byte(raw), &c); err == nil {
				obs.appliedClass = &c
			}
		}
		if obs.applied, obs.appliedHash, err = readAppliedConfig(ctx, r.Client, srv, obs.sts, &obs.configRevision); err != nil {
			return nil, err
		}
		// The cache can lag behind the ConfigMap just applied, and an
		// update from a configuration that is gone waits for a backup.
		// It can lag behind the StatefulSet too, whose earlier ConfigMap
		// was collected since.
		if obs.applied == nil {
			if obs.applied, obs.appliedHash, err = AppliedConfig(ctx, r.APIReader, srv, obs.sts); err != nil {
				return nil, err
			}
		}
		if obs.applied == nil {
			live := &appsv1.StatefulSet{}
			found, err := kube.Get(ctx, r.APIReader, client.ObjectKeyFromObject(obs.sts), live)
			if err != nil {
				return nil, err
			}
			hash := AnnotationConfigHash
			obs.staleTemplate = !found || live.Spec.Template.Annotations[hash] != obs.sts.Spec.Template.Annotations[hash]
		}
	}
	if obs.pvc != nil {
		a := obs.pvc.Annotations
		obs.dataInitialized = workload.InitializedTime(obs.pvc)
		obs.world = workload.RecordedWorld(obs.pvc)
		if q, ok := obs.pvc.Spec.Resources.Requests[corev1.ResourceStorage]; ok {
			obs.volumeSize = &q
		}
		if raw := a[workload.AnnotationNewWorld]; raw != "" {
			var nw v1alpha1.NewWorld
			if err := json.Unmarshal([]byte(raw), &nw); err == nil {
				obs.newWorld = &nw
			}
		}
	}
	return obs, nil
}

// configurationUnknown is why a template stays stopped when AppliedConfig
// cannot read its configuration.
const configurationUnknown = "the configuration it last applied is missing or was edited"

// AppliedConfig is the configuration sts's Pod template starts from and its
// hash, nil when it references none that can be read and matches its hash.
// Namespace editors can edit the ConfigMap; the hash is an integrity check
// against that, not a security boundary.
func AppliedConfig(ctx context.Context, c client.Reader, srv *v1alpha1.MinecraftServer, sts *appsv1.StatefulSet) (*resolve.Applied, string, error) {
	return readAppliedConfig(ctx, c, srv, sts, nil)
}

func readAppliedConfig(ctx context.Context, c client.Reader, srv *v1alpha1.MinecraftServer, sts *appsv1.StatefulSet, revision *configRevision) (*resolve.Applied, string, error) {
	hash := sts.Spec.Template.Annotations[AnnotationConfigHash]
	if hash == "" {
		return nil, "", nil
	}
	cm := &corev1.ConfigMap{}
	found, err := kube.GetReadOnly(ctx, c, types.NamespacedName{Namespace: srv.Namespace, Name: ConfigName(srv, hash)}, cm)
	if err != nil || !found {
		return nil, "", err
	}
	// The stored text is checked, not a re-encoding: a field added to or
	// removed from Applied since it was written must not invalidate it.
	raw := []byte(cm.Data[ConfigFile])
	if resolve.HashOf(raw) != hash {
		return nil, "", nil
	}
	var applied resolve.Applied
	// The requested count is only a capacity hint. The stored version may
	// differ, for example when a managed addon replaced a legacy plugin.
	if n := len(srv.Spec.Addons); n > 0 && srv.Status.AppliedGeneration == srv.Generation {
		applied.Server.Addons = make([]runtimev1.Addon, 0, n)
	}
	if json.Unmarshal(raw, &applied) != nil {
		return nil, "", nil
	}
	// Unmarshal replaces an explicit [] with a new empty slice. Only an
	// omitted field leaves the empty preallocated slice untouched.
	if len(applied.Server.Addons) == 0 && cap(applied.Server.Addons) > 0 {
		applied.Server.Addons = nil
	}
	if revision != nil {
		*revision = configRevision{uid: cm.UID, resourceVersion: cm.ResourceVersion}
	}
	return &applied, hash, nil
}

// listenerPorts are the ports of the class's Java and Bedrock listeners,
// 0 when unknown. The Gateway API is optional, so a missing kind counts as
// no Gateway.
func (r *Reconciler) listenerPorts(ctx context.Context, class *v1alpha1.MinecraftServerClass) (java, bedrock int32, err error) {
	gw := resolve.Gateway(class)
	if gw == nil || r.gatewayProblem != "" {
		return 0, 0, nil
	}
	java, err = r.listenerPort(ctx, &gw.ParentRef)
	if err != nil {
		return 0, 0, err
	}
	bedrock, err = r.listenerPort(ctx, gw.BedrockListener())
	return java, bedrock, err
}

func gatewayKey(ref *gwapiv1.ParentReference) types.NamespacedName {
	if ref == nil || ref.Namespace == nil {
		return types.NamespacedName{}
	}
	return types.NamespacedName{Namespace: string(*ref.Namespace), Name: string(ref.Name)}
}

func (r *Reconciler) listenerPort(ctx context.Context, ref *gwapiv1.ParentReference) (int32, error) {
	if ref == nil || ref.Namespace == nil || ref.SectionName == nil {
		return 0, nil
	}
	obj := &gwapiv1.Gateway{}
	found, err := kube.GetReadOnly(ctx, r.Client, gatewayKey(ref), obj)
	if meta.IsNoMatchError(err) {
		return 0, nil
	}
	if err != nil || !found {
		return 0, err
	}
	return listenerPortOf(obj, string(*ref.SectionName)), nil
}

func (r *Reconciler) writeStatus(ctx context.Context, srv *v1alpha1.MinecraftServer, st *statusBuilder) error {
	if err := r.publishAccess(ctx, srv, st); err != nil {
		return err
	}
	next := st.build()
	// Identical conditions can skip the reflective walk. Keep Kubernetes
	// equality for equivalent timestamps and the rest of the status.
	if slices.Equal(srv.Status.Conditions, next.Conditions) {
		next.Conditions = srv.Status.Conditions
	}
	if equality.Semantic.DeepEqual(srv.Status, next) {
		return nil
	}
	srv.Status = next
	return r.updateStatus(ctx, srv)
}

func (r *Reconciler) updateStatus(ctx context.Context, srv *v1alpha1.MinecraftServer) error {
	*srv = *srv.DeepCopy()
	return r.Status().Update(ctx, srv)
}

// publishAccess sets status.access from the agent's last access report
// when the agent asserted the access generation the operator stamps now:
// the report then describes in-game changes since the current spec.access.
// A report from an older generation (the agent has not applied the change,
// or a live apply waits for the next start) is not published, and a
// status.access of another generation is cleared, on every status write: a
// tool adopting it would apply drift from an older spec onto the new one.
// Otherwise status.access stays, also while the server is stopped or
// asleep: the next start keeps the in-game changes, so it stays true.
func (r *Reconciler) publishAccess(ctx context.Context, srv *v1alpha1.MinecraftServer, st *statusBuilder) error {
	prev := st.next.Access
	var rep *v1alpha1.AccessStatus
	if r.poller != nil {
		if a, ok := r.poller.reading(client.ObjectKeyFromObject(srv)); ok {
			rep = a.access
		}
	}
	if prev == nil && rep == nil {
		return nil
	}
	generation := st.obs.accessGeneration
	if generation == 0 {
		// Blocked and restoring servers can publish status before applying
		// the access ConfigMap. Only those paths need a separate read.
		_, revision, err := r.accessConfigMap(ctx, srv)
		if err != nil {
			return err
		}
		generation = revision.stamp
	}
	st.next.Access = nextAccess(prev, rep, generation)
	return nil
}

// Ignore the report time when deciding whether a poll changed access.
func sameAccess(prev, rep *v1alpha1.AccessStatus) bool {
	if prev == nil || rep == nil {
		return prev == rep
	}
	return prev.Generation == rep.Generation && prev.Invalid == rep.Invalid && prev.MoreAdded == rep.MoreAdded &&
		ptr.Equal(prev.AllowlistEnabled, rep.AllowlistEnabled) &&
		slices.Equal(prev.OperatorsAdded, rep.OperatorsAdded) && slices.Equal(prev.OperatorsRemoved, rep.OperatorsRemoved) &&
		slices.Equal(prev.PlayersAdded, rep.PlayersAdded) && slices.Equal(prev.PlayersRemoved, rep.PlayersRemoved)
}

// nextAccess is status.access after prev, given the agent's report rep
// (nil without one) and the access generation the operator stamps. A report
// whose content prev already shows keeps prev's observedTime, so a restarted
// poll or operator writes nothing.
func nextAccess(prev, rep *v1alpha1.AccessStatus, generation int64) *v1alpha1.AccessStatus {
	switch {
	case rep != nil && rep.Generation == generation:
		if sameAccess(prev, rep) {
			return prev
		}
		return rep.DeepCopy()
	case prev != nil && prev.Generation != generation:
		return nil
	default:
		return prev
	}
}

// pollAgent polls the agent in srv's Pod while the Pod is ready, and stops
// polling the server's agent otherwise.
func (r *Reconciler) pollAgent(ctx context.Context, key types.NamespacedName, srv *v1alpha1.MinecraftServer, pod *corev1.Pod) {
	if r.poller == nil {
		return
	}
	t := pollTarget{server: key, gone: srv == nil}
	if workload.Ready(pod) {
		t.uid, t.session = srv.UID, workload.Session(pod)
		t.endpoint, _ = agent.EndpointFor(pod, r.Agents.Token(srv))
		t.geyser, t.blueMap = geyserAddress(pod), blueMapAddress(pod)
	}
	r.poller.watch(ctx, t)
}

func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	r.poller = newPoller(r.AgentClient, r.tickUsage)
	if err := mgr.Add(r.poller); err != nil {
		return err
	}
	// Backups and restores name their server in the spec; whoever creates
	// them need not set labels.
	byServerName := handler.EnqueueRequestsFromMapFunc(func(_ context.Context, o client.Object) []reconcile.Request {
		var name string
		switch op := o.(type) {
		case *v1alpha1.MinecraftBackup:
			name = string(op.Spec.ServerName)
		case *v1alpha1.MinecraftRestore:
			name = string(op.Spec.ServerName)
		}
		if name == "" {
			return nil
		}
		return []reconcile.Request{{Namespace: o.GetNamespace(), Name: name}}
	})
	byServerLabel := handler.EnqueueRequestsFromMapFunc(func(_ context.Context, o client.Object) []reconcile.Request {
		labels := o.GetLabels()
		// Job and operation watches already report progress. Only game
		// and file manager Pods contribute directly to server state.
		if _, pod := o.(*corev1.Pod); pod && labels[kube.LabelComponent] == "job" {
			return nil
		}
		name := cmp.Or(labels[v1alpha1.LabelServerName], labels[kube.LabelJobServer])
		if name == "" {
			return nil
		}
		return []reconcile.Request{{Namespace: o.GetNamespace(), Name: name}}
	})
	controller := ctrl.NewControllerManagedBy(mgr)
	if r.DisableGateway {
		r.gatewayProblem = "gateway integration is disabled. Enable it on the operator or choose a class with Service exposure"
	} else {
		routeKind := gatewayv1alpha1.SchemeGroupVersion.WithKind("MinecraftRoute")
		_, err := mgr.GetRESTMapper().RESTMapping(routeKind.GroupKind(), routeKind.Version)
		switch {
		case meta.IsNoMatchError(err):
			r.gatewayProblem = "MinecraftRoute is missing. Install QuMine Gateway and restart the operator"
			ctrl.Log.Info("MinecraftRoute not installed, running without gateway integration")
		case err != nil:
			return fmt.Errorf("discovering MinecraftRoute: %w", err)
		default:
			controller.Owns(&gatewayv1alpha1.MinecraftRoute{})
			kind := schema.GroupVersion(gwapiv1.GroupVersion).WithKind("Gateway")
			if _, err := mgr.GetRESTMapper().RESTMapping(kind.GroupKind(), kind.Version); err == nil {
				controller.Watches(&gwapiv1.Gateway{}, handler.EnqueueRequestsFromMapFunc(r.serversOfGateway), builder.WithPredicates(predicate.GenerationChangedPredicate{}))
			} else if !meta.IsNoMatchError(err) {
				return fmt.Errorf("discovering Gateway: %w", err)
			}
		}
	}
	return controller.
		For(&v1alpha1.MinecraftServer{}).
		Owns(&appsv1.StatefulSet{}).
		Owns(&batchv1.Job{}).
		Owns(&corev1.ConfigMap{}).
		Owns(&corev1.Service{}).
		Owns(&networkingv1.NetworkPolicy{}).
		Watches(&corev1.Pod{}, byServerLabel, builder.WithPredicates(predicate.Funcs{UpdateFunc: podChanged})).
		Watches(&corev1.PersistentVolumeClaim{}, byServerLabel).
		Watches(&v1alpha1.MinecraftBackup{}, byServerName).
		Watches(&v1alpha1.MinecraftRestore{}, byServerName).
		Watches(&v1alpha1.MinecraftServerClass{}, handler.EnqueueRequestsFromMapFunc(r.serversOfClass),
			builder.WithPredicates(predicate.Funcs{UpdateFunc: classChanged})).
		Watches(&v1alpha1.MinecraftRuntimeCatalog{}, handler.EnqueueRequestsFromMapFunc(r.serversOfCatalog)).
		WatchesRawSource(source.Channel(r.poller.changed, &handler.EnqueueRequestForObject{})).
		Named("minecraftserver").
		Complete(r)
}

// A files Pod's idle timer is armed on creation. Extending its deadline
// needs no reconcile: the reaper reads the latest timestamp when it fires.
func podChanged(e event.UpdateEvent) bool {
	old, next := e.ObjectOld, e.ObjectNew
	if next.GetLabels()[kube.LabelComponent] != "files" || old.GetUID() != next.GetUID() ||
		old.GetResourceVersion() == next.GetResourceVersion() || !old.GetDeletionTimestamp().Equal(next.GetDeletionTimestamp()) ||
		!maps.Equal(old.GetLabels(), next.GetLabels()) {
		return true
	}
	before, err := time.Parse(time.RFC3339, old.GetAnnotations()[workload.AnnotationLastUsed])
	if err != nil {
		before = old.GetCreationTimestamp().Time
	}
	after, err := time.Parse(time.RFC3339, next.GetAnnotations()[workload.AnnotationLastUsed])
	return err != nil || !after.After(before)
}

// Class readiness is informational. Only the spec and the default-class
// annotation affect servers. Keep resyncs and replacements.
func classChanged(e event.UpdateEvent) bool {
	prev, next := e.ObjectOld, e.ObjectNew
	return prev.GetResourceVersion() == next.GetResourceVersion() ||
		prev.GetUID() != next.GetUID() || prev.GetGeneration() != next.GetGeneration() ||
		prev.GetAnnotations()[v1alpha1.AnnotationDefaultClass] != next.GetAnnotations()[v1alpha1.AnnotationDefaultClass]
}

// The mapper receives both old and new classes. Removing the default
// annotation must wake servers that depended on the old default.
func (r *Reconciler) serversOfClass(ctx context.Context, o client.Object) []reconcile.Request {
	class := o.(*v1alpha1.MinecraftServerClass)
	return r.serversByClass(ctx, []v1alpha1.MinecraftServerClass{*class})
}

func (r *Reconciler) serversOfGateway(ctx context.Context, o client.Object) []reconcile.Request {
	var classes v1alpha1.MinecraftServerClassList
	if err := r.List(ctx, &classes); err != nil {
		logf.FromContext(ctx).Error(err, "listing classes for Gateway")
		return nil
	}
	key := client.ObjectKeyFromObject(o)
	matches := slices.DeleteFunc(classes.Items, func(c v1alpha1.MinecraftServerClass) bool {
		gw := resolve.Gateway(&c)
		return gw == nil || gatewayKey(&gw.ParentRef) != key && gatewayKey(gw.BedrockParentRef) != key
	})
	return r.serversByClass(ctx, matches)
}

func (r *Reconciler) serversOfCatalog(ctx context.Context, o client.Object) []reconcile.Request {
	var classes v1alpha1.MinecraftServerClassList
	if err := r.List(ctx, &classes, client.MatchingFields{serverclass.CatalogIndex: o.GetName()}, client.UnsafeDisableDeepCopy); err != nil {
		logf.FromContext(ctx).Error(err, "listing classes of catalog", "catalog", o.GetName())
		return nil
	}
	return r.serversByClass(ctx, classes.Items)
}

func (r *Reconciler) serversByClass(ctx context.Context, classes []v1alpha1.MinecraftServerClass) []reconcile.Request {
	var reqs []reconcile.Request
	enqueue := func(name string) {
		var list v1alpha1.MinecraftServerList
		// Both watch mappings read names only. Never mutate informer objects.
		if err := r.List(ctx, &list, client.MatchingFields{classNameIndex: name}, client.UnsafeDisableDeepCopy); err != nil {
			logf.FromContext(ctx).Error(err, "listing servers of class", "class", name)
			return
		}
		for i := range list.Items {
			s := &list.Items[i]
			reqs = append(reqs, reconcile.Request{Namespace: s.Namespace, Name: s.Name})
		}
	}
	includeDefault := false
	for i := range classes {
		enqueue(classes[i].Name)
		includeDefault = includeDefault || serverclass.IsDefault(&classes[i])
	}
	if includeDefault {
		enqueue("")
	}
	return reqs
}

func annotation(sts *appsv1.StatefulSet, key string) string {
	if sts == nil {
		return ""
	}
	return sts.Annotations[key]
}

const classNameIndex = "spec.className"

// Indexes are the server indexes Reconciler reads.
var Indexes = []kube.Index{
	workload.ComponentIndex(&corev1.PersistentVolumeClaim{}, "data"),
	workload.ComponentIndex(&corev1.ConfigMap{}, "config"),
	{Object: &batchv1.Job{}, Field: workload.ServerUIDIndex, Extract: checkServerUID},
	{Object: &v1alpha1.MinecraftServer{}, Field: classNameIndex, Extract: func(o client.Object) []string {
		return []string{string(o.(*v1alpha1.MinecraftServer).Spec.ClassName)}
	}},
}
