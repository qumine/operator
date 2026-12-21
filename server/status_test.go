package server

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	agentv1 "github.com/qumine/operator/api/agent/v1"
)

func TestRuntimeExitReasons(t *testing.T) {
	pod := &corev1.Pod{Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: "server",
		LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1,
			Message: "AddonChecksumMismatch: plugin luckperms: got sha256:aa, want sha256:bb"}}}}}}
	if r, m := exitReason(pod); r != agentv1.ReasonAddonChecksumMismatch || !strings.HasPrefix(m, "plugin luckperms") {
		t.Errorf("exitReason = %q %q", r, m)
	}
	pod.Status.ContainerStatuses[0].LastTerminationState.Terminated.Message = "AgentAPIFailed: the agent API stopped: accept: EMFILE"
	if r, _ := exitReason(pod); r != agentv1.ReasonAgentAPIFailed {
		t.Errorf("an agent whose API stopped: exitReason = %q", r)
	}
	for _, reason := range []string{agentv1.ReasonAddonIncompatible, agentv1.ReasonModpackDownloadFailed, agentv1.ReasonModpackChecksumMismatch,
		agentv1.ReasonModpackInvalid, agentv1.ReasonModpackIncompatible, agentv1.ReasonModpackConflict, agentv1.ReasonConfigFailed} {
		pod.Status.ContainerStatuses[0].LastTerminationState.Terminated.Message = reason + ": the reason's message"
		if r, m := exitReason(pod); r != reason || m != "the reason's message" {
			t.Errorf("exitReason = %q %q, want %s passed through", r, m, reason)
		}
	}
	pod.Status.ContainerStatuses[0].LastTerminationState.Terminated.Message = "java.lang.OutOfMemoryError: x"
	if r, _ := exitReason(pod); r != "" {
		t.Errorf("unknown prefixes are not reasons: %q", r)
	}
}
