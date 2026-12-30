package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/resolve"
	"github.com/qumine/operator/workload"
)

// pass is one reconcile of a server that no restore or recovery holds.
type pass struct {
	srv     *v1alpha1.MinecraftServer
	obs     *observed
	spec    resolve.Result
	st      *statusBuilder
	backups []v1alpha1.MinecraftBackup

	// captureHeld means a Job captures the stopped volume, agentCapturing
	// that the running server's agent captures it.
	captureHeld, agentCapturing bool
	// bootstrapping means the volume still waits for spec.bootstrap.backup.
	bootstrapping bool

	// The gates before a start or an update hold plan and run back.
	plan updatePlan
	run  runDecision

	// unprotected is why a policy could not be applied. stopsOnly means that
	// the pass goes on nevertheless, as it stops the server or drains it for
	// that, and keeps the template.
	unprotected error
	stopsOnly   bool
}

// wait keeps the server stopped for now, and says what its start waits for.
func (p *pass) wait(why string) {
	p.run.replicas, p.st.startWait = 0, why
}

// refuse keeps the server stopped because its template must not start, and
// answers joins with the failure instead of holding them for a start.
func (p *pass) refuse(why string) {
	p.run.replicas, p.st.cannotStart = 0, why
	p.run.route = RouteOptions{State: RouteFailed, Drain: true}
}

// converge drives a server whose spec resolved towards it: it decides
// whether the server runs and on which template, holds both back while a
// check, a backup or the volume requires it, then applies the result.
func (r *Reconciler) converge(ctx context.Context, p *pass) (ctrl.Result, error) {
	srv, obs, st, plan, run := p.srv, p.obs, p.st, &p.plan, &p.run
	*run = r.decideRun(srv, obs, p.spec, resolve.StopGracePeriod(obs.class), p.agentCapturing)
	if p.captureHeld && run.replicas > 0 {
		p.wait("waiting for the backup to release the data volume")
	}
	if run.persistWakeFirst {
		// The baseline must be durable before wakeOnJoin is enabled. A clean
		// exit that starts the sleep must still be new on the next pass.
		st.next.Wake = cmp.Or(run.wake, st.next.Wake)
		st.keepLastTermination = true
		return ctrl.Result{RequeueAfter: time.Second}, r.writeStatus(ctx, srv, st)
	}

	r.updateCachePolicy(ctx, srv, plan.desired)
	if err := r.ensurePolicies(ctx, srv, obs.class); err != nil {
		p.unprotected = fmt.Errorf("applying NetworkPolicy: %w", err)
		// No Pod starts without its policies, neither by scaling up nor by a
		// new template.
		p.stopsOnly = obs.sts != nil && (run.replicas == 0 || run.route.Drain && ptr.Deref(obs.sts.Spec.Replicas, 0) > 0)
	}
	if p.stopsOnly {
		plan.full = false
	} else if plan.unchecked {
		if res, done, err := r.gateOnContent(ctx, p); done || err != nil {
			return res, err
		}
	}
	// A change of software or installed content waits for a BeforeUpdate backup taken
	// from the stopped volume.
	if !plan.prepared && plan.full && !plan.same && beforeUpdateNeeded(srv, obs, p.spec.Desired) {
		if res, done, err := r.gateOnBackup(ctx, p); done || err != nil {
			return res, err
		}
	}
	tmpl := plan.template(srv, obs)
	if why := templateProblem(obs, tmpl); why != "" && run.replicas > 0 {
		p.refuse(why)
	}
	// Bedrock must advertise the load balancer's address: a server that does
	// not run yet waits for it. One that runs keeps its environment.
	bedrock := templateBedrockPod(srv, obs, plan, tmpl)
	if bedrock.wait != "" && run.replicas > 0 && !workload.Started(obs.pod) {
		p.wait(bedrock.wait)
	}
	if err := r.cancelSupersededUpdateBackups(ctx, srv, p.backups, plan.backupName); err != nil {
		return ctrl.Result{}, err
	}
	reap, filesGone, err := r.reapFilesPod(ctx, srv, run.replicas > 0 || p.captureHeld || plan.backupGate == gateRunning)
	if err != nil {
		return ctrl.Result{}, err
	}
	run.after(reap)
	st.volumeHeld(p.captureHeld, !filesGone)
	if !filesGone && run.replicas > 0 {
		// Both Pods could mount the volume on one node. A start (a wake)
		// waits; its removal of AnnotationSleeping keeps it pending.
		p.wait("waiting for the file manager to release the data volume")
		run.after(5 * time.Second)
	}

	// Publish the transition before applying resources, even if a slow or
	// failed apply delays the full report. Only the final report may advance
	// the wake counter, request tokens or applied generation.
	if obs.pod == nil && (run.replicas > 0 || st.startWait != "") && srv.Status.Phase != v1alpha1.ServerProvisioning {
		st.announceProvisioning()
		if err := r.updateStatus(ctx, srv); err != nil {
			return ctrl.Result{}, err
		}
	}
	if err := r.reconcileVolume(ctx, srv, obs, p.spec.StorageSize); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.reconcileSupporting(ctx, p); err != nil {
		return ctrl.Result{}, err
	}
	if obs.svcNameTaken || obs.portsNameTaken {
		// Deleting a Service the operator does not watch brings no event.
		run.after(time.Minute)
	}

	usage, session, persistAfter := r.accountUsage(srv, obs.pod, annotation(obs.sts, annLastSession))
	st.next.Usage = cmp.Or(usage, st.next.Usage)
	run.after(persistAfter)
	sched, err := r.scheduleBackups(ctx, srv, obs.class, p.backups, annotation(obs.sts, annLastScheduled), obs.dataInitialized != nil)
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
	stateRV, err := r.applyTemplate(ctx, p, tmpl, bedrock)
	if err != nil {
		return ctrl.Result{}, err
	}
	if run.route.State == RouteStarting {
		run.route.State = startupState(obs, tmpl, *plan)
		if run.route.State == RouteFailed {
			run.route.WakeOnJoin = false
		}
	}
	// The route goes first: the drain-start marker below must never be
	// recorded for a drain that was not published. A template whose
	// configuration is unknown never starts; the route follows the update.
	if len(p.spec.Hostnames) > 0 {
		if err := r.applyRoute(ctx, srv, obs, p.spec.Hostnames, cmp.Or(tmpl.applied, p.spec.Desired), run.route); err != nil {
			return ctrl.Result{}, err
		}
	} else if obs.route != nil {
		if err := r.Delete(ctx, obs.route); client.IgnoreNotFound(err) != nil {
			return ctrl.Result{}, err
		}
	}
	if err := r.applyRunState(ctx, srv, obs.sts, run.replicas, annotations, stateRV); err != nil {
		return ctrl.Result{}, err
	}
	if run.startWaits {
		st.next.ObservedStartRequest = annotations[annStartRequest]
	}
	// The status mirrors the sleep request the StatefulSet now records.
	st.next.ObservedSleepRequest = annotations[annSleepRequest]
	if annotations[annSleepRequest] != annotation(obs.sts, annSleepRequest) {
		r.sleepEvent(srv, *run)
	}
	if !p.stopsOnly {
		if err := r.unstickPod(ctx, obs.pod, tmpl); err != nil {
			return ctrl.Result{}, err
		}
	}
	if err := r.collectConfigMaps(ctx, srv, tmpl.hash, plan.desiredHash, obs.pod); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.trackWorld(ctx, obs, tmpl.applied, tmpl.hash); err != nil {
		return ctrl.Result{}, err
	}
	res, err := r.report(ctx, p, tmpl, sched)
	return res, errors.Join(p.unprotected, err)
}

func annotation(sts *appsv1.StatefulSet, key string) string {
	if sts == nil {
		return ""
	}
	return sts.Annotations[key]
}

// gateOnContent checks the proposed content before any backup or change to
// the template. A server without a template waits for the result, which done
// says ends the pass; any other keeps its template meanwhile.
func (r *Reconciler) gateOnContent(ctx context.Context, p *pass) (res ctrl.Result, done bool, err error) {
	srv, st, plan := p.srv, p.st, &p.plan
	if err := r.checkContent(ctx, srv, plan); err != nil {
		return ctrl.Result{}, true, err
	}
	if plan.checked != nil {
		// Resolve again with the verified data version, before a
		// backup, restore, volume creation or change to the template.
		srv.Status.CheckedRuntime = &v1alpha1.CheckedRuntime{Request: p.spec.RuntimeRequest, Runtime: *plan.checked}
		return ctrl.Result{RequeueAfter: time.Second}, true, r.updateStatus(ctx, srv)
	}
	if plan.checkReason == "" {
		return ctrl.Result{}, false, nil
	}
	checking := plan.checkReason == v1alpha1.ServerReasonCheckingContent
	if p.obs.applied == nil || p.bootstrapping {
		st.setCondition(v1alpha1.ServerConditionUpdatePending, metav1.ConditionTrue, plan.checkReason, plan.checkMessage)
		if checking {
			st.startWait = plan.checkMessage
			return ctrl.Result{RequeueAfter: 5 * time.Second}, true, r.writeStatus(ctx, srv, st)
		}
		st.blocked(&resolve.Violation{Path: "spec.software", Reason: plan.checkReason, Message: plan.checkMessage})
		return ctrl.Result{}, true, r.writeStatus(ctx, srv, st)
	}
	// Retain the old template, replica count is still controlled
	// normally so a user can stop a server with an invalid update.
	plan.full = false
	if p.run.replicas > 0 && !workload.Started(p.obs.pod) {
		if plan.checkReason == v1alpha1.ServerReasonContentCheckFailed {
			p.refuse(plan.checkMessage)
		} else {
			p.wait(plan.checkMessage)
		}
	}
	if checking {
		p.run.after(5 * time.Second)
	}
	return ctrl.Result{}, false, nil
}

// gateOnBackup holds an update back until its BeforeUpdate backup completed
// and the rollback point is recorded, which done says ends the pass.
func (r *Reconciler) gateOnBackup(ctx context.Context, p *pass) (res ctrl.Result, done bool, err error) {
	plan := &p.plan
	key := beforeUpdateKey(p.srv, p.obs.appliedGeneration, plan.desiredHash)
	phase, refused := v1alpha1.OperationFailed, "the selected server class has no backup location"
	if p.obs.class.Spec.Backups != nil {
		if phase, refused, err = r.beforeUpdatePhase(ctx, p.srv, key); err != nil {
			return ctrl.Result{}, true, err
		}
	}
	plan.backupName, p.st.backupRefused = key.Name, refused
	if refused != "" {
		// Fixing the refusal brings no event, so the create is retried.
		p.run.after(30 * time.Second)
	}
	switch phase {
	case v1alpha1.OperationCompleted:
		return r.recordRollbackPoint(ctx, p, key)
	case v1alpha1.OperationFailed:
		plan.backupGate, plan.full = gateFailed, false
	default:
		plan.backupGate, plan.full = gateRunning, false
		if p.run.replicas > 0 {
			p.wait("waiting for the backup before updating the server")
		}
	}
	return ctrl.Result{}, false, nil
}

// recordRollbackPoint journals the exact rollback point before the template
// is submitted. A crash after SSA must not lose it, or select the latest
// backup.
func (r *Reconciler) recordRollbackPoint(ctx context.Context, p *pass, key types.NamespacedName) (res ctrl.Result, done bool, err error) {
	srv := p.srv
	var b v1alpha1.MinecraftBackup
	if err := r.APIReader.Get(ctx, key, &b); err != nil {
		return ctrl.Result{}, true, client.IgnoreNotFound(err)
	}
	if b.Spec.Trigger != v1alpha1.BackupBeforeUpdate || string(b.Spec.ServerUID) != string(srv.UID) ||
		b.Status.Phase != v1alpha1.OperationCompleted || !b.DeletionTimestamp.IsZero() {
		return ctrl.Result{RequeueAfter: time.Second}, true, nil
	}
	point := v1alpha1.UpgradeStatus{
		TargetHash: p.spec.Desired.SelectionSHA256(),
		Backup:     v1alpha1.LocalBackupReference{Name: v1alpha1.ObjectName(b.Name), UID: v1alpha1.UID(b.UID)},
	}
	// When correcting a failed rollout the latest capture can itself
	// contain a broken installation. Keep the original working point.
	if b.Status.Unready && srv.Status.Upgrade != nil {
		point.Backup = srv.Status.Upgrade.Backup
	}
	if srv.Status.Upgrade != nil && *srv.Status.Upgrade == point {
		return ctrl.Result{}, false, nil
	}
	srv.Status.Upgrade = &point
	return ctrl.Result{RequeueAfter: time.Second}, true, r.updateStatus(ctx, srv)
}

// applyTemplate renders the Pod template when it has to change, and returns
// the StatefulSet's resourceVersion the run state is applied against.
func (r *Reconciler) applyTemplate(ctx context.Context, p *pass, tmpl appliedTemplate, bedrock bedrockPod) (string, error) {
	srv, obs, plan := p.srv, p.obs, p.plan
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
	if plan.full {
		cm, err := ConfigMap(srv, tmpl.applied, tmpl.hash)
		if err != nil {
			return "", err
		}
		if err := r.ensure(ctx, srv, cm); err != nil {
			return "", fmt.Errorf("applying config: %w", err)
		}
	}
	if !plan.full && !remount && !rebedrock || p.stopsOnly {
		return stateRV, nil
	}
	// Apply the run state against the version we just ensured. A concurrent
	// change must cause a conflict rather than being adopted by a later GET.
	stateRV, err := r.ensureVersion(ctx, srv, StatefulSet(srv, StatefulSetInput{
		Applied: tmpl.applied, Hash: tmpl.hash, ClaimName: obs.claimName, RestartToken: tmpl.token,
		Replicas: p.run.replicas, ResourceVersion: stateRV, BedrockEnv: bedrock.env,
	}))
	if err != nil {
		return "", fmt.Errorf("applying StatefulSet: %w", err)
	}
	return stateRV, nil
}

// sleepEvent tells kubectl users what a new sleep request, just recorded,
// led to.
func (r *Reconciler) sleepEvent(srv *v1alpha1.MinecraftServer, run runDecision) {
	switch {
	case run.sleepRequested:
		r.Events.Eventf(srv, nil, corev1.EventTypeNormal, "SleepRequested", "Sleep", "going to sleep at the user's request")
	case run.sleepIgnored != "":
		r.Events.Eventf(srv, nil, corev1.EventTypeNormal, "SleepRequestIgnored", "Sleep",
			"spec.sleepRequest is recorded without effect: %s", run.sleepIgnored)
	}
}

// report publishes the status of a pass that applied everything.
func (r *Reconciler) report(ctx context.Context, p *pass, tmpl appliedTemplate, sched scheduleResult) (ctrl.Result, error) {
	srv, obs, st, plan, run := p.srv, p.obs, p.st, p.plan, p.run
	st.next.LastBackup = lastBackup(p.backups)
	violations := p.spec.Violations
	if sched.violation != nil {
		violations = append(violations, *sched.violation)
	}
	st.violations(violations)
	st.upgrade(tmpl)
	st.next.ObservedRestartRequest = tmpl.token
	if tmpl.applied != nil {
		st.next.Runtime = new(resolve.RuntimeStatus(tmpl.applied.Runtime))
	}
	st.next.AppliedGeneration, st.next.AppliedClass = tmpl.generation, tmpl.class
	st.replicas, st.sleeping = &run.replicas, run.sleeping
	st.goingToSleep = goingToSleep(run)
	st.updatePending(!plan.full && !plan.same, plan.platformOnly)
	if plan.checkReason != "" {
		st.setCondition(v1alpha1.ServerConditionUpdatePending, metav1.ConditionTrue, plan.checkReason, plan.checkMessage)
	}
	if plan.backupGate != "" {
		st.beforeUpdate(plan.backupGate)
	}
	st.next.PlatformUpdatePendingSince = plan.pendingSince
	st.next.Wake = cmp.Or(run.wake, st.next.Wake)
	st.next.Activity = cmp.Or(run.activity, st.next.Activity)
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
	st.routable(p.spec.Hostnames, primaryPort)
	st.bedrock(p.spec.Hostnames, bedrockPort)
	st.ports()
	if r.poller != nil {
		if a, ok := r.poller.reading(client.ObjectKeyFromObject(srv)); ok {
			st.agentReading(a, a.current(obs.pod, time.Now()))
		}
	}

	run.after(sched.requeue)
	run.after(overdueRequeue(obs.class, plan.pendingSince, time.Now()))
	return ctrl.Result{RequeueAfter: run.requeue}, r.writeStatus(ctx, srv, st)
}
