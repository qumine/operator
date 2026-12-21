package workload

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	agentv1 "github.com/qumine/operator/api/agent/v1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
	runtimev1 "github.com/qumine/operator/api/runtime/v1"

	"github.com/qumine/operator/kube"
	"github.com/qumine/operator/sandbox"
)

const AnnotationLastUsed = "qumine.io/last-used"

func FilesPodName(srv *v1alpha1.MinecraftServer) string { return srv.Name + "-files" }

// filesPodLabels leave out the server's selector, so neither its Service
// nor its StatefulSet ever claims the files Pod.
func filesPodLabels(srv *v1alpha1.MinecraftServer) map[string]string {
	return map[string]string{
		kube.LabelManagedBy: kube.ManagedBy, kube.LabelComponent: "files",
		v1alpha1.LabelServerUID: string(srv.UID), kube.LabelJobServer: srv.Name,
	}
}

// FilesPod runs in the sandbox of the server's Pod template, server: its
// RuntimeClass, image pull secrets and placement, so it reaches a volume
// bound to the server's node or zone.
func FilesPod(srv *v1alpha1.MinecraftServer, claim string, server *corev1.PodSpec) *corev1.Pod {
	return &corev1.Pod{
		Name: FilesPodName(srv), Namespace: srv.Namespace, Labels: filesPodLabels(srv),
		OwnerReferences: OwnerReferences(srv),
		Spec: corev1.PodSpec{
			AutomountServiceAccountToken: new(false),
			EnableServiceLinks:           new(false),
			SecurityContext:              sandbox.RestrictedPodSecurity(),
			RuntimeClassName:             server.RuntimeClassName,
			ImagePullSecrets:             server.ImagePullSecrets,
			NodeSelector:                 server.NodeSelector,
			Tolerations:                  server.Tolerations,
			Affinity:                     server.Affinity,
			Containers: []corev1.Container{{
				Name: "files", Image: srv.Status.Runtime.Image, Args: []string{"serve", "--no-server"},
				Ports: []corev1.ContainerPort{{Name: "agent", ContainerPort: runtimev1.AgentPort}},
				Env: []corev1.EnvVar{
					{Name: runtimev1.EnvData, Value: runtimev1.DataPath},
					{Name: runtimev1.EnvAgentTokenFile, Value: runtimev1.AgentTokenPath},
				},
				ReadinessProbe: &corev1.Probe{HTTPGet: &corev1.HTTPGetAction{
					Path: agentv1.PathHealthz, Port: intstr.FromString("agent")}, PeriodSeconds: 2},
				SecurityContext: sandbox.RestrictedContainerSecurity(),
				VolumeMounts: []corev1.VolumeMount{
					{Name: "data", MountPath: runtimev1.DataPath},
					{Name: "agent-token", MountPath: runtimev1.AgentTokenDir, ReadOnly: true},
					{Name: "tmp", MountPath: "/tmp"},
				},
			}},
			Volumes: []corev1.Volume{
				{Name: "data", PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim}},
				{Name: "agent-token", Secret: &corev1.SecretVolumeSource{SecretName: AgentTokenName(srv)}},
				{Name: "tmp", EmptyDir: &corev1.EmptyDirVolumeSource{}},
			},
		},
	}
}
