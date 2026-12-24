// Package server reconciles MinecraftServers: it renders and runs a server's
// objects, sleeps and wakes it, applies updates, takes its scheduled,
// before-update and final backups, and reports its status.
package server

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/qumine/operator/agent"
	agentv1 "github.com/qumine/operator/api/agent/v1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
	runtimev1 "github.com/qumine/operator/api/runtime/v1"
	"github.com/qumine/operator/kube"
	"github.com/qumine/operator/queue"
	"github.com/qumine/operator/resolve"
	"github.com/qumine/operator/sandbox"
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
	poller         *poller
	DisableGateway bool
	// gatewayProblem is why routes are unavailable, discovered once at
	// startup. While it is set, no route is read or watched.
	gatewayProblem string
}

type agentClient interface {
	Status(ctx context.Context, ep agent.Endpoint) (agentv1.Status, error)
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
		WorldClaim:    obs.claimName,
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
	if run.startWaits {
		st.next.ObservedStartRequest = annotations[annStartRequest]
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
