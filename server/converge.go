package server

import (
	"context"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
	"github.com/qumine/operator/resolve"
	"github.com/qumine/operator/workload"
)

func annotation(sts *appsv1.StatefulSet, key string) string {
	if sts == nil {
		return ""
	}
	return sts.Annotations[key]
}

// sleepEvent tells kubectl users what a new sleep request, just recorded,
// led to.
func (r *Reconciler) sleepEvent(srv *v1alpha1.MinecraftServer, run runDecision) {
	switch run.sleepOutcome {
	case sleepRequested:
		r.Events.Eventf(srv, nil, corev1.EventTypeNormal, "SleepRequested", "Sleep", "going to sleep at the user's request")
	case sleepNoHostnames, sleepNotApplicable:
		r.Events.Eventf(srv, nil, corev1.EventTypeNormal, "SleepRequestIgnored", "Sleep",
			"spec.sleepRequest is recorded without effect: %s", run.sleepIgnored)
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
	st.updatePending(!plan.full && !plan.same, plan.platformOnly)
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
			if a.current(obs.pod, time.Now()) {
				st.voice, st.geyser, st.blueMap = a.voice, a.geyser, a.blueMap
			}
			if a.used {
				st.usedBytes(a.usedBytes)
			}
		}
	}

	run.after(sched.requeue)
	run.after(overdueRequeue(obs.class, plan.pendingSince, time.Now()))
	return ctrl.Result{RequeueAfter: run.requeue}, r.writeStatus(ctx, srv, st)
}
