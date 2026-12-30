package server

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
	runtimev1 "github.com/qumine/operator/api/runtime/v1"
	"github.com/qumine/operator/resolve"
	"github.com/qumine/operator/sandbox"
)

// blueMapScript stays up when the launcher exits. Server images before v0.4.0
// do not know the command, and an exited container makes the Pod unready.
const blueMapScript = `pid=
trap '[ -z "$pid" ] || { kill -TERM "$pid"; wait "$pid"; }; exit 0' TERM INT
/usr/local/bin/qumine-agent bluemap &
pid=$!
wait "$pid"
echo "BlueMap cannot run (exit $?). It needs a Server runtime from v0.4.0. Java players are not affected." >&2
pid=
while :; do sleep 3600 & wait $!; done`

// addBlueMap renders the world beside a Vanilla server, from the same image:
// a second image that cannot be pulled would keep the Pod unready and take
// the game offline. Like Geyser it has no readiness probe, agent token or
// writable world. The map lives in the cache directory, which backups skip.
func addBlueMap(pod *corev1.PodSpec, a *resolve.Applied) {
	env := []corev1.EnvVar{
		{Name: "QUMINE_BLUEMAP_ACCEPT_DOWNLOAD", Value: "true"},
		{Name: "QUMINE_BLUEMAP_MINECRAFT_VERSION", Value: a.Runtime.Version},
	}
	if a.Pod.DownloadProxy != "" {
		env = append(env, corev1.EnvVar{Name: runtimev1.EnvDownloadProxy, Value: a.Pod.DownloadProxy})
	}
	if a.Pod.DownloadCache != "" {
		env = append(env, corev1.EnvVar{Name: runtimev1.EnvDownloadCache, Value: a.Pod.DownloadCache})
	}
	pod.Volumes = append(pod.Volumes, corev1.Volume{Name: "bluemap-tmp", EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: new(resource.MustParse("1Gi"))}})
	pod.Containers = append(pod.Containers, corev1.Container{
		Name: "bluemap", Image: a.Runtime.Image, Command: []string{"/bin/sh", "-c", blueMapScript}, WorkingDir: "/tmp", Env: env,
		Ports: []corev1.ContainerPort{{Name: resolve.BlueMapPortName, ContainerPort: resolve.BlueMapPort, Protocol: corev1.ProtocolTCP}},
		// A large first render levels off near 720Mi. Requesting less would
		// make the whole Pod a candidate for eviction, game included.
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("768Mi")},
			Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("1Gi")},
		},
		SecurityContext: sandbox.RestrictedContainerSecurity(),
		VolumeMounts: []corev1.VolumeMount{
			{Name: "bluemap-tmp", MountPath: "/tmp"},
			{Name: "data", MountPath: "/bluemap/world", SubPath: "world", ReadOnly: true},
			{Name: "data", MountPath: "/bluemap/cache", SubPath: "cache/bluemap"},
		},
	})
}

func blueMapURL(pod *corev1.Pod) string {
	return sidecarURL(pod, "bluemap", resolve.BlueMapPort, "/settings.json")
}

func (b *statusBuilder) blueMapReady() {
	const typ = v1alpha1.ServerConditionBlueMapReady
	if b.srv.Spec.BlueMap == nil {
		meta.RemoveStatusCondition(&b.next.Conditions, typ)
		return
	}
	ready := meta.FindStatusCondition(b.next.Conditions, v1alpha1.ServerConditionReady)
	switch {
	case ready.Status != metav1.ConditionTrue:
		b.setCondition(typ, metav1.ConditionFalse, ready.Reason, ready.Message)
	case b.obs.pod != nil && blueMapURL(b.obs.pod) == "":
		b.setCondition(typ, metav1.ConditionFalse, "RestartRequired", "the running server has no map. It starts with the server's next start")
	case !b.blueMap.checked:
		b.setCondition(typ, metav1.ConditionUnknown, "BlueMapCheckPending", "waiting for the first check of the map")
	case !b.blueMap.ready:
		b.setCondition(typ, metav1.ConditionFalse, "BlueMapUnavailable", "the map does not answer; players are not affected. Check the bluemap container's log")
	default:
		b.setCondition(typ, metav1.ConditionTrue, reasonReady, "the map answers on port 8100")
	}
}
