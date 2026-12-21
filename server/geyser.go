package server

import (
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/intstr"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
	runtimev1 "github.com/qumine/operator/api/runtime/v1"
	"github.com/qumine/operator/resolve"
	"github.com/qumine/operator/sandbox"
)

func managedFloodgate(addons []v1alpha1.Addon) bool {
	return slices.ContainsFunc(addons, func(a v1alpha1.Addon) bool {
		return a.Kind == v1alpha1.AddonPlugin && a.Name == "geysermc-floodgate" ||
			a.Kind == v1alpha1.AddonMod && strings.EqualFold(a.Name, "mr-bWrNNfkb")
	})
}

// The translator uses the runtime's launcher in a different container.
// It has no agent token, Kubernetes credentials or writable world mount.
func addGeyser(pod *corev1.PodSpec, a *resolve.Applied, env []corev1.EnvVar) {
	c := corev1.Container{
		Name: "geyser", Image: a.Runtime.Image, Args: []string{"geyser"}, WorkingDir: "/tmp",
		Env: slices.Clone(env),
		Ports: []corev1.ContainerPort{
			{Name: bedrockPortName, ContainerPort: runtimev1.BedrockPort, Protocol: corev1.ProtocolTCP},
			{Name: bedrockRTCPortName, ContainerPort: runtimev1.BedrockPort, Protocol: corev1.ProtocolUDP},
		},
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("512Mi")},
			Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("768Mi")},
		},
		SecurityContext: sandbox.RestrictedContainerSecurity(),
		ReadinessProbe:  &corev1.Probe{HTTPGet: &corev1.HTTPGetAction{Path: "/v1/join", Port: intstr.FromString(bedrockPortName)}, PeriodSeconds: 10, TimeoutSeconds: 3},
		VolumeMounts:    []corev1.VolumeMount{{Name: "geyser-tmp", MountPath: "/tmp"}},
	}
	if slices.ContainsFunc(env, func(v corev1.EnvVar) bool { return v.Name == "GEYSER_JAVA_AUTH_TYPE" && v.Value == "floodgate" }) {
		dir := "plugins/floodgate"
		if a.Runtime.Type.ModLoader() {
			dir = "config/floodgate"
		}
		c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: "data", MountPath: "/floodgate", SubPath: dir, ReadOnly: true})
	}
	if a.Server.ProxyProtocol == runtimev1.ProxyProtocolV2 {
		c.Env = append(c.Env, corev1.EnvVar{Name: "GEYSER_ADVANCED_JAVA_USE_HAPROXY_PROTOCOL", Value: "true"})
	}
	pod.Volumes = append(pod.Volumes, corev1.Volume{Name: "geyser-tmp", EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: new(resource.MustParse("1Gi"))}})
	pod.Containers = append(pod.Containers, c)
}
