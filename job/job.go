// Package job runs the agent's one-shot Jobs on a server's volume: it builds
// them and their request Secret, places them like the server, and reads
// their result.
package job

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentv1 "github.com/qumine/operator/api/agent/v1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/kube"
)

type State int

const (
	Running State = iota
	Succeeded
	Failed
)

// resultWait bounds how long a finished Job's result may take to show
// on its Pod.
const resultWait = time.Minute

// NoResult explains a failed Job without a result or a reason from
// Kubernetes: one that could not write it exits non-zero.
const NoResult = "it wrote no result"

// Unsucceeded says how a Job that completed without a Succeeded result
// ended: an agent that breaks its contract may still say why it failed.
func Unsucceeded(res agentv1.JobResult) string {
	if res.Phase == agentv1.PhaseFailed && res.Message != "" {
		return "failed: " + res.Message
	}
	return "reported no result"
}

// Ensure creates job unless it exists and reports its state, with the
// result of a finished one. A Job of that name not created for job's
// operation, or for the claim job records (users may create one), fails the
// operation. The termination result is always read from the API server.
func Ensure(ctx context.Context, c client.Client, uncached client.Reader, job *batchv1.Job, now time.Time) (State, string, error) {
	return EnsureIf(ctx, c, uncached, job, now, func() (bool, error) { return true, nil })
}

// EnsureIf is Ensure for a Job that is created only when may, asked right
// before that, allows it. Until then it counts as running.
func EnsureIf(ctx context.Context, c client.Client, uncached client.Reader, job *batchv1.Job, now time.Time, may func() (bool, error)) (State, string, error) {
	if job.Spec.Template.Spec.Containers[0].Image == "" {
		return Failed, "no image to run the Job with", nil
	}
	key := client.ObjectKeyFromObject(job)
	var cur batchv1.Job
	found, err := kube.Get(ctx, c, key, &cur)
	if err != nil {
		return Running, "", err
	}
	if !found {
		if ok, err := may(); err != nil || !ok {
			return Running, "", err
		}
		if err := c.Create(ctx, job); err == nil {
			return Running, "", nil
		} else if !apierrors.IsAlreadyExists(err) {
			return Running, "", fmt.Errorf("creating Job %s: %w", job.Name, err)
		}
		// A cache miss can hide a foreign Job or a creation still in flight.
		if found, err := kube.Get(ctx, uncached, key, &cur); err != nil || !found {
			return Running, "", err
		}
	}
	if cur.Labels[kube.LabelOperation] != job.Labels[kube.LabelOperation] {
		return Failed, fmt.Sprintf("Job %s/%s exists but was not created for this operation", cur.Namespace, cur.Name), nil
	}
	if cur.Spec.Template.Annotations[AnnotationClaimUID] != job.Spec.Template.Annotations[AnnotationClaimUID] {
		return Failed, fmt.Sprintf("Job %s/%s was created for an earlier PersistentVolumeClaim of that name", cur.Namespace, cur.Name), nil
	}
	state, finished, failure := Running, time.Time{}, ""
	for _, cond := range cur.Status.Conditions {
		if cond.Status != corev1.ConditionTrue {
			continue
		}
		switch cond.Type {
		case batchv1.JobComplete:
			state, finished = Succeeded, cond.LastTransitionTime.Time
		case batchv1.JobFailed:
			state, finished = Failed, cond.LastTransitionTime.Time
			// BackoffLimitExceeded only says that its Pods failed; a deadline says more.
			if cond.Reason != batchv1.JobReasonBackoffLimitExceeded {
				failure = reasonAndMessage(cond.Reason, cond.Message)
			}
		}
	}
	if state == Running {
		return state, "", nil
	}
	msg, stopped, err := terminationMessage(ctx, uncached, &cur, job.Spec.Template.Spec.Containers[0].Name, state)
	if err != nil {
		return Running, "", err
	}
	if msg == "" && now.Before(finished.Add(resultWait)) {
		return Running, "", nil
	}
	if msg == "" && state == Failed {
		msg = cmp.Or(stopped, failure)
	}
	return state, msg, nil
}

// terminationMessage reads the result uncached: a cache can show the finished
// Job before its Pod's status. Only the container the operator rendered, in
// the Job's own Pods, counts. stopped is why the newest attempt stopped or
// never started, when the kubelet says more than that it failed.
func terminationMessage(ctx context.Context, c client.Reader, job *batchv1.Job, container string, outcome State) (msg, stopped string, err error) {
	sel, err := metav1.LabelSelectorAsSelector(job.Spec.Selector)
	if err != nil {
		return "", "", err
	}
	var pods corev1.PodList
	if err := c.List(ctx, &pods, client.InNamespace(job.Namespace), client.MatchingLabelsSelector{Selector: sel}); err != nil {
		return "", "", fmt.Errorf("listing the Pods of Job %s: %w", job.Name, err)
	}
	var last *corev1.ContainerStateTerminated
	var newest metav1.Time
	newestName := ""
	for _, p := range pods.Items {
		if !metav1.IsControlledBy(&p, job) {
			continue
		}
		var state corev1.ContainerState
		if i := slices.IndexFunc(p.Status.ContainerStatuses, func(cs corev1.ContainerStatus) bool { return cs.Name == container }); i >= 0 {
			state = p.Status.ContainerStatuses[i].State
		}
		t, w := state.Terminated, state.Waiting
		// A failed attempt can remain visible while the successful retry's
		// result is still pending. Its error must not end the wait.
		if outcome == Succeeded && (t == nil || t.ExitCode != 0 || p.Status.Phase == corev1.PodFailed) {
			continue
		}
		if t != nil && t.Message != "" && (last == nil || !t.FinishedAt.Before(&last.FinishedAt)) {
			last = t
		}
		// Timestamps have whole seconds; the name, not the list order,
		// breaks a tie.
		if cmp.Or(p.CreationTimestamp.Compare(newest.Time), strings.Compare(p.Name, newestName)) < 0 {
			continue
		}
		newest, newestName, stopped = p.CreationTimestamp, p.Name, ""
		switch {
		case t != nil && t.ExitCode != 0 && t.Reason != "" && t.Reason != "Error":
			stopped = fmt.Sprintf("%s (exit code %d)", t.Reason, t.ExitCode)
		case w != nil && w.Message != "":
			stopped = reasonAndMessage(w.Reason, w.Message)
		}
	}
	if last == nil {
		return "", stopped, nil
	}
	return last.Message, stopped, nil
}

// reasonAndMessage joins a Kubernetes reason and message, either of which
// may be empty.
func reasonAndMessage(reason, msg string) string {
	if reason == "" || msg == "" {
		return reason + msg
	}
	return reason + ": " + msg
}

// Delete deletes the operation's agent Job, never a user's Job of the
// same name, and its request Secret. The Secret holds pre-signed URLs and is
// owned by the operation, not the Job, so it stays until it is deleted here.
func Delete(ctx context.Context, c client.Client, uncached client.Reader, namespace, name, operation string) error {
	job := &batchv1.Job{}
	found, err := kube.Get(ctx, uncached, types.NamespacedName{Namespace: namespace, Name: name}, job)
	if err != nil {
		return err
	}
	if found && job.Labels[kube.LabelOperation] == operation {
		err := c.Delete(ctx, job, client.Preconditions{UID: &job.UID}, client.PropagationPolicy(metav1.DeletePropagationBackground))
		if client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("deleting Job %s: %w", name, err)
		}
	}
	secret := &corev1.Secret{Namespace: namespace, Name: name}
	if err := c.Delete(ctx, secret); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("deleting the request Secret %s: %w", name, err)
	}
	return nil
}

// image uses the last runtime's agent for Jobs on its volume. Before the
// first start, fall back to the selected game or the catalog's first image.
func image(ctx context.Context, c client.Reader, srv *v1alpha1.MinecraftServer, class *v1alpha1.MinecraftServerClass) (string, error) {
	if rt := srv.Status.Runtime; rt != nil && rt.Image != "" {
		return rt.Image, nil
	}
	catalog := &v1alpha1.MinecraftRuntimeCatalog{}
	if found, err := kube.Get(ctx, c, types.NamespacedName{Name: string(class.Spec.CatalogName)}, catalog); err != nil || !found {
		return "", err
	}
	for _, img := range catalog.Spec.Images {
		if img.Type == srv.Spec.Software.Type && img.Version == srv.Spec.Software.Version {
			return img.Image, nil
		}
	}
	if len(catalog.Spec.Images) > 0 {
		return catalog.Spec.Images[0].Image, nil
	}
	return "", nil
}
