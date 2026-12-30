package server

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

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
		Env:   slices.Clone(env),
		Ports: bedrockContainerPorts(),
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("512Mi")},
			Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("768Mi")},
		},
		// A readiness probe here would take Java players offline with Geyser.
		// The poller checks it instead, for BedrockReady.
		SecurityContext: sandbox.RestrictedContainerSecurity(),
		VolumeMounts:    []corev1.VolumeMount{{Name: "geyser-tmp", MountPath: "/tmp"}},
	}
	if slices.ContainsFunc(env, func(v corev1.EnvVar) bool { return v.Name == envGeyserAuthType && v.Value == "floodgate" }) {
		dir := "plugins/floodgate"
		if a.Runtime.Type.ModLoader() {
			dir = "config/floodgate"
		}
		c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: "data", MountPath: "/floodgate", SubPath: dir, ReadOnly: true})
	}
	if a.Server.ProxyProtocol == runtimev1.ProxyProtocolV2 {
		c.Env = append(c.Env, corev1.EnvVar{Name: envGeyserHAProxy, Value: "true"})
	}
	// From the applied settings, so that it waits for the next start as they do.
	if a.Pod.DownloadCache != "" {
		c.Env = append(c.Env, corev1.EnvVar{Name: runtimev1.EnvDownloadCache, Value: a.Pod.DownloadCache})
	}
	pod.Volumes = append(pod.Volumes, corev1.Volume{Name: "geyser-tmp", EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: new(resource.MustParse("1Gi"))}})
	pod.Containers = append(pod.Containers, c)
}

// sidecarHealth is the last check of a sidecar that game readiness ignores.
type sidecarHealth struct{ checked, ready bool }

// sidecarURL is path on the named container of the running Pod, empty when
// the Pod has none.
func sidecarURL(pod *corev1.Pod, container string, port int, path string) string {
	if pod.Status.PodIP == "" || !slices.ContainsFunc(pod.Spec.Containers, func(c corev1.Container) bool { return c.Name == container }) {
		return ""
	}
	return "http://" + net.JoinHostPort(pod.Status.PodIP, strconv.Itoa(port)) + path
}

// geyserURL is the server card, which a Bedrock client's list asks for: from
// the Geyser sidecar, or from Pumpkin itself.
func geyserURL(pod *corev1.Pod) string {
	container := "geyser"
	if slices.ContainsFunc(pod.Spec.Containers, func(c corev1.Container) bool {
		has := func(name string) bool {
			return slices.ContainsFunc(c.Ports, func(p corev1.ContainerPort) bool { return p.Name == name })
		}
		return c.Name == "server" && has(javaPortName) && has(bedrockPortName)
	}) {
		container = "server"
	}
	return sidecarURL(pod, container, runtimev1.BedrockPort, "/v1/join")
}

var sidecarClient = &http.Client{
	Timeout:       5 * time.Second,
	Transport:     &http.Transport{DisableKeepAlives: true},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func checkHTTP(ctx context.Context, url string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := sidecarClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected response %s", resp.Status)
	}
	return nil
}

// checkSidecar checks a sidecar of t at url, which is empty without it.
func (p *poller) checkSidecar(ctx context.Context, t pollTarget, url string) sidecarHealth {
	if url == "" {
		return sidecarHealth{}
	}
	err := p.check(ctx, url)
	if err != nil {
		logf.FromContext(ctx).V(1).Info("checking a sidecar", "server", t.server, "url", url, "err", err.Error())
	}
	return sidecarHealth{checked: true, ready: err == nil}
}

func (b *statusBuilder) bedrockReady() {
	const typ = v1alpha1.ServerConditionBedrockReady
	if b.srv.Spec.Bedrock == nil || nativeBedrock(b.srv) {
		meta.RemoveStatusCondition(&b.next.Conditions, typ)
		return
	}
	ready := meta.FindStatusCondition(b.next.Conditions, v1alpha1.ServerConditionReady)
	pumpkin := b.srv.Spec.Software.Type == v1alpha1.SoftwarePumpkin
	switch {
	case ready.Status != metav1.ConditionTrue:
		b.setCondition(typ, metav1.ConditionFalse, ready.Reason, ready.Message)
	case !b.geyser.checked && pumpkin:
		b.setCondition(typ, metav1.ConditionUnknown, "BedrockCheckPending", "waiting for the first check of Pumpkin's Bedrock listener")
	case !b.geyser.ready && pumpkin:
		b.setCondition(typ, metav1.ConditionFalse, "BedrockUnavailable", "Pumpkin does not answer Bedrock clients; Java players are not affected. Restart the server if spec.bedrock was just set, else check its log")
	case pumpkin:
		b.setCondition(typ, metav1.ConditionTrue, reasonReady, "Pumpkin answers Bedrock clients")
	case !b.geyser.checked:
		b.setCondition(typ, metav1.ConditionUnknown, "GeyserCheckPending", "waiting for the first check of Geyser")
	case !b.geyser.ready:
		b.setCondition(typ, metav1.ConditionFalse, "GeyserUnavailable", "Geyser does not answer, so Bedrock players cannot join; Java players are not affected. Check the geyser container's log")
	default:
		b.setCondition(typ, metav1.ConditionTrue, reasonReady, "Geyser answers Bedrock clients")
	}
}
