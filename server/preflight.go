package server

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentv1 "github.com/qumine/operator/api/agent/v1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
	runtimev1 "github.com/qumine/operator/api/runtime/v1"

	"github.com/qumine/operator/job"
	"github.com/qumine/operator/kube"
	"github.com/qumine/operator/resolve"
	"github.com/qumine/operator/workload"
)

func revokedImport(volumes []corev1.Volume, class *v1alpha1.MinecraftServerClass) bool {
	for _, v := range volumes {
		if v.Name == packImportVolume && v.PersistentVolumeClaim != nil {
			return class == nil || v.PersistentVolumeClaim.ClaimName != string(class.Spec.PackImportClaim)
		}
	}
	return false
}

func (p *updatePlan) contentDecision(obs *observed) (prepared, check bool) {
	next := p.desired
	if obs.pvc != nil {
		receipt := obs.pvc.Annotations[workload.AnnotationPreparedSelection]
		if receipt != "" {
			if receipt == resolve.PreparedSelection(next.SelectionSHA256(), next.Pod.PackImportClaim) {
				return true, false
			}
			// The old template may already name the replacement source, even
			// though the newly restored volume was prepared against another one.
			if next.Pod.PackImportClaim != "" {
				return false, true
			}
		}
	}
	return false, !p.same && needsContentCheck(obs.applied, next)
}

// First installs check inside the game Pod. On upgrades, verify new content
// with the target runtime before the backup gate or any change of template.
func needsContentCheck(old, next *resolve.Applied) bool {
	if next.Runtime.Resolve {
		return true
	}
	// An installation digest pins the loader, not the location of a ZIP.
	if old != nil && next.Pod.PackImportClaim != "" && old.Pod.PackImportClaim != next.Pod.PackImportClaim {
		return true
	}
	if old == nil || next.Runtime.InstallSHA256 != "" {
		return false
	}
	// A verified flexible selection already passed this check, including
	// its exact addon set. Bundled builds need a check before replacement too.
	return old.Runtime != next.Runtime ||
		old.Server.Software != next.Server.Software ||
		!resolve.SameModpack(old.Server.Modpack, next.Server.Modpack) ||
		!slices.Equal(old.Server.Addons, next.Server.Addons) ||
		!slices.Equal(old.Server.BedrockPacks, next.Server.BedrockPacks)
}

func (r *Reconciler) checkContent(ctx context.Context, srv *v1alpha1.MinecraftServer, p *updatePlan) error {
	cm, err := ConfigMap(srv, p.desired, p.desiredHash)
	if err != nil {
		return err
	}
	if err := r.ensure(ctx, srv, cm); err != nil {
		return err
	}
	var taken policyTaken
	if err := r.applyJobPolicy(ctx, srv, ""); errors.As(err, &taken) {
		// The check waits, but the server can still be stopped.
		p.checkReason, p.checkMessage = v1alpha1.ServerReasonCheckingContent, taken.Error()
		return nil
	} else if err != nil {
		return err
	}
	// A different spec generation (including a fresh restart request) can
	// retry a failed download. Never reuse a result from an older server.
	sum := sha256.Sum256(fmt.Appendf(nil, "%s/%d/%s", srv.UID, srv.Generation, p.desiredHash))
	op := fmt.Sprintf("check-%x", sum[:16])
	pod := p.desired.Pod
	check := job.Agent(job.Input{
		Name: "qumine-" + op, Namespace: srv.Namespace, Operation: op, Owner: srv,
		OwnerKind: v1alpha1.SchemeGroupVersion.WithKind("MinecraftServer"),
		ServerUID: string(srv.UID), Server: srv.Name, Image: p.desired.Runtime.Image,
		CheckConfig: cm.Name, CABundle: pod.CABundle, PrepareRuntime: p.desired.Runtime.Resolve, DownloadProxy: pod.DownloadProxy,
		PullSecret: pod.ImagePullSecret, RuntimeClassName: pod.RuntimeClassName,
		NodeSelector: pod.NodeSelector, Tolerations: pod.Tolerations,
	})
	if mp := p.desired.Server.Modpack; mp != nil && mp.Format == runtimev1.ModpackServerZip {
		// A wrapped server pack can need both 2 GiB archives in /tmp.
		spec := &check.Spec.Template.Spec
		spec.Containers[0].Resources.Limits[corev1.ResourceEphemeralStorage] = resource.MustParse("5Gi")
		addPackImport(spec, pod.PackImportClaim)
	}
	if err := r.cancelChecks(ctx, srv, func(j *batchv1.Job) bool { return j.Name != check.Name }); err != nil {
		return err
	}
	state, msg, err := job.Ensure(ctx, r.Client, r.APIReader, check, time.Now())
	if err != nil {
		return err
	}
	if state == job.Running {
		p.checkReason = v1alpha1.ServerReasonCheckingContent
		p.checkMessage = "validating the proposed content before changing the running configuration"
		return nil
	}
	var result agentv1.JobResult
	parsed := json.Unmarshal([]byte(msg), &result) == nil
	switch {
	case parsed && state == job.Succeeded && result.Phase == agentv1.PhaseSucceeded:
		if !p.desired.Runtime.Resolve {
			return nil
		}
		if p.checked = checkedRuntime(srv, p.desired, result); p.checked != nil {
			return nil
		}
		msg = "the runtime check did not return a matching installation pin"
	case parsed:
		msg = result.Message
	case state == job.Succeeded:
		msg = job.NoResult
	}
	p.checkReason = v1alpha1.ServerReasonContentCheckFailed
	p.checkMessage = cmp.Or(msg, "the content check failed")
	if srv.Status.Runtime != nil {
		p.checkMessage += ". The previous configuration was kept"
	}
	return nil
}

// checkedRuntime is the installation a check Job resolved for desired, nil
// unless it matches the approved request.
func checkedRuntime(srv *v1alpha1.MinecraftServer, desired *resolve.Applied, result agentv1.JobResult) *v1alpha1.RuntimeStatus {
	rt := result.Runtime
	if rt == nil || rt.JavaMajor != desired.Server.Software.JavaMajor() {
		return nil
	}
	base := resolve.RuntimeStatus(desired.Runtime)
	selected := v1alpha1.RuntimeStatus{
		Type: v1alpha1.SoftwareType(rt.Type), Version: v1alpha1.GameVersion(rt.Version), Image: base.Image,
		DataVersion: rt.DataVersion, LoaderVersion: rt.LoaderVersion, Build: rt.Build, InstallSHA256: rt.InstallSHA256,
	}
	if !resolve.ValidSelection(srv.Spec.Software, base, selected) {
		return nil
	}
	return &selected
}

func checkServerUID(o client.Object) []string {
	labels := o.GetLabels()
	if uid := labels[v1alpha1.LabelServerUID]; uid != "" && strings.HasPrefix(labels[kube.LabelOperation], "check-") {
		return []string{uid}
	}
	return nil
}

// A queued Pod can lose its ConfigMap before it mounts it if another edit
// supersedes the check. Release its quota before starting the next check.
// Finished jobs remain available for their termination messages and TTL.
func (r *Reconciler) cancelChecks(ctx context.Context, srv *v1alpha1.MinecraftServer, cancel func(*batchv1.Job) bool) error {
	var jobs batchv1.JobList
	if err := r.List(ctx, &jobs, client.InNamespace(srv.Namespace),
		client.MatchingFields{workload.ServerUIDIndex: string(srv.UID)}); err != nil {
		return err
	}
	for i := range jobs.Items {
		j := &jobs.Items[i]
		op := j.Labels[kube.LabelOperation]
		if !cancel(j) || !strings.HasPrefix(op, "check-") || j.Name != "qumine-"+op ||
			!metav1.IsControlledBy(j, srv) || !j.DeletionTimestamp.IsZero() ||
			j.Status.CompletionTime != nil || j.Status.Succeeded != 0 || j.Status.Failed != 0 {
			continue
		}
		err := r.Delete(ctx, j, client.Preconditions{UID: &j.UID, ResourceVersion: &j.ResourceVersion},
			client.PropagationPolicy(metav1.DeletePropagationBackground))
		if err := client.IgnoreNotFound(err); err != nil {
			return err
		}
	}
	return nil
}
