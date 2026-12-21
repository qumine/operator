package workload

import (
	"strconv"

	corev1 "k8s.io/api/core/v1"
)

// crashLoopRestarts in CrashLoopBackOff make a server Failed.
const crashLoopRestarts = 3

func PodCondition(pod *corev1.Pod, t corev1.PodConditionType) *corev1.PodCondition {
	if pod == nil {
		return nil
	}
	for i := range pod.Status.Conditions {
		if pod.Status.Conditions[i].Type == t {
			return &pod.Status.Conditions[i]
		}
	}
	return nil
}

func Ready(pod *corev1.Pod) bool {
	c := PodCondition(pod, corev1.PodReady)
	return c != nil && c.Status == corev1.ConditionTrue && pod.DeletionTimestamp == nil
}

// Started reports whether the server process is running, so changing
// the Pod template would interrupt it.
func Started(pod *corev1.Pod) bool {
	if pod == nil || pod.DeletionTimestamp != nil || pod.Status.Phase != corev1.PodRunning {
		return false
	}
	cs := ServerContainer(pod)
	return cs != nil && cs.State.Running != nil
}

func ServerContainer(pod *corev1.Pod) *corev1.ContainerStatus {
	if pod == nil {
		return nil
	}
	for i := range pod.Status.ContainerStatuses {
		if pod.Status.ContainerStatuses[i].Name == "server" {
			return &pod.Status.ContainerStatuses[i]
		}
	}
	return nil
}

// Session names the server container's process: a container restarts
// in its Pod, under the same Pod UID. It is "" while the container reports
// no status.
func Session(pod *corev1.Pod) string {
	cs := ServerContainer(pod)
	if cs == nil {
		return ""
	}
	return string(pod.UID) + "/" + strconv.Itoa(int(cs.RestartCount))
}

func CrashLooping(pod *corev1.Pod) bool {
	cs := ServerContainer(pod)
	return cs != nil && cs.RestartCount >= crashLoopRestarts &&
		cs.State.Waiting != nil && cs.State.Waiting.Reason == "CrashLoopBackOff"
}
