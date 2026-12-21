package job

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	agentv1 "github.com/qumine/operator/api/agent/v1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/optest"
)

// A finished Job's result decides a restore's world and a backup's
// checksum, and a missing one fails them. The cache can show the Job before
// its Pod's result, so the result is read uncached, waited for a bounded
// time, and taken only from the Job's own Pods. A failed Job without one
// says why it failed, when Kubernetes does.
func TestJobResults(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	result := agentv1.JobResult{Phase: agentv1.PhaseSucceeded, Restore: &agentv1.RestoreResult{World: agentv1.WorldInfo{SoftwareType: "Paper", DataVersion: 4189}}}
	want, _ := json.Marshal(result)
	backoff := &batchv1.JobCondition{Reason: batchv1.JobReasonBackoffLimitExceeded, Message: "Job has reached the specified backoff limit"}
	oomKilled := &corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "OOMKilled", ExitCode: 137}}
	tests := []struct {
		name      string
		finished  time.Duration // ago
		cached    bool          // the cache shows the Pod's result
		api       bool          // the API shows it
		foreign   bool          // the Pod is not the Job's
		retry     bool          // the Job also owns an earlier failed Pod
		failed    *batchv1.JobCondition
		container *corev1.ContainerState // the Pod's container, without a result
		sidecar   bool                   // a sidecar completed after it
		state     State
		msg       string
	}{
		{name: "the cache lags behind the Job", finished: time.Second, api: true, state: Succeeded, msg: string(want)},
		{name: "the result is not shown yet", finished: 10 * time.Second, state: Running},
		{name: "the successful retry's result is pending", finished: time.Second, retry: true, state: Running},
		{name: "the successful retry's result is visible", finished: time.Second, retry: true, api: true, state: Succeeded, msg: string(want)},
		{name: "the result never shows", finished: resultWait, state: Succeeded},
		{name: "a Pod labelled like the Job's", finished: resultWait, cached: true, api: true, foreign: true, state: Succeeded},
		{name: "an OOMKilled Job with a sidecar", finished: resultWait, api: true, failed: backoff, container: oomKilled, sidecar: true,
			state: Failed, msg: "OOMKilled (exit code 137)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			job, pod := optest.FinishedJob("games", "qumine-restore-x", "11111111-2222-4333-8444-555555555555", result)
			job.Status.Conditions[0].LastTransitionTime = metav1.NewTime(now.Add(-tt.finished))
			if tt.retry {
				pod.Status.Phase = corev1.PodSucceeded
				pod.Status.ContainerStatuses[0].State.Terminated.FinishedAt = job.Status.Conditions[0].LastTransitionTime
			}
			if tt.foreign {
				pod.OwnerReferences = nil
			}
			if tt.failed != nil {
				job.Status.Conditions[0].Type, job.Status.Conditions[0].Reason, job.Status.Conditions[0].Message = batchv1.JobFailed, tt.failed.Reason, tt.failed.Message
				pod.Status.ContainerStatuses[0].State = *tt.container
			}
			if tt.sidecar {
				pod.Status.ContainerStatuses = append(pod.Status.ContainerStatuses, corev1.ContainerStatus{Name: "mesh",
					State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "Completed", ExitCode: 0}}})
			}
			objects := func(shown bool) client.Client {
				current := pod.DeepCopy()
				if !shown {
					current.Status = corev1.PodStatus{}
				}
				builder := optest.Builder(nil, job.DeepCopy(), current)
				if tt.retry {
					failed := pod.DeepCopy()
					failed.Name += "-previous"
					failed.Status.Phase = corev1.PodFailed
					failed.Status.ContainerStatuses[0].State.Terminated = &corev1.ContainerStateTerminated{
						ExitCode: 1, Message: "interrupted", FinishedAt: metav1.NewTime(now.Add(-time.Minute)),
					}
					builder.WithObjects(failed)
				}
				return builder.Build()
			}
			cached, api := objects(tt.cached), objects(tt.api)
			desired := job.DeepCopy()
			desired.Spec.Template.Spec.Containers = []corev1.Container{{Name: "job", Image: optest.PaperImage}}
			state, msg, err := Ensure(t.Context(), cached, api, desired, now)
			if err != nil || state != tt.state || msg != tt.msg {
				t.Errorf("ensureJob = %v, %q, %v; want %v, %q", state, msg, err, tt.state, tt.msg)
			}
		})
	}
}

// A Job that exists under an operation's Job name but was not created for
// it (by a user who may create Jobs in the namespace) fails the operation,
// also when the operator's cache, which holds only its own Jobs, does not
// show it; the operation's cleanup leaves it.
func TestEnsureJobTrustsOnlyItsOperation(t *testing.T) {
	b, _ := optest.BackupObjects()
	job := Agent(Input{Name: "qumine-backup-x", Namespace: "games", Owner: b, OwnerKind: v1alpha1.SchemeGroupVersion.WithKind("MinecraftBackup"),
		ServerUID: string(b.Spec.ServerUID), Server: "publishing", Operation: string(b.UID), Image: optest.PaperImage})
	foreign := job.DeepCopy()
	foreign.Labels = map[string]string{"app": "mine"}
	foreign.OwnerReferences = nil
	foreign.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	api := optest.Builder(nil, foreign).Build()
	filtered := optest.Builder(nil).WithInterceptorFuncs(interceptor.Funcs{Create: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
		return apierrors.NewAlreadyExists(batchv1.Resource("jobs"), obj.GetName())
	}}).Build()
	for name, cached := range map[string]client.Client{"in the cache": api, "outside the cache": filtered} {
		t.Run(name, func(t *testing.T) {
			if state, msg, err := Ensure(t.Context(), cached, api, job.DeepCopy(), time.Now()); state != Failed || err != nil {
				t.Errorf("ensureJob = %v, %q, %v; want a failed operation", state, msg, err)
			}
		})
	}
	if err := Delete(t.Context(), api, api, "games", job.Name, string(b.UID)); err != nil {
		t.Fatal(err)
	}
	if err := api.Get(t.Context(), client.ObjectKeyFromObject(foreign), &batchv1.Job{}); err != nil {
		t.Errorf("the cleanup deleted the user's Job: %v", err)
	}
}
