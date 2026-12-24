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

// sidecarHealth is the last check of a sidecar that game readiness ignores.
type sidecarHealth struct{ checked, ready bool }

// sidecarAddress is where the named container of the running Pod listens,
// empty when the Pod has none.
func sidecarAddress(pod *corev1.Pod, container string, port int) string {
	if pod.Status.PodIP == "" || !slices.ContainsFunc(pod.Spec.Containers, func(c corev1.Container) bool { return c.Name == container }) {
		return ""
	}
	return net.JoinHostPort(pod.Status.PodIP, strconv.Itoa(port))
}

func geyserAddress(pod *corev1.Pod) string {
	return sidecarAddress(pod, "geyser", runtimev1.BedrockPort)
}

var sidecarClient = &http.Client{
	Timeout:       5 * time.Second,
	Transport:     &http.Transport{DisableKeepAlives: true},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// checkGeyser asks for the server card, like a Bedrock client's list does.
func checkGeyser(ctx context.Context, address string) error {
	return checkHTTP(ctx, "http://"+address+"/v1/join")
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

// sidecarHealth runs check at address, which is empty without the sidecar.
func (p *poller) sidecarHealth(ctx context.Context, t pollTarget, address string, check func(context.Context, string) error) sidecarHealth {
	if address == "" {
		return sidecarHealth{}
	}
	err := check(ctx, address)
	if err != nil {
		logf.FromContext(ctx).V(1).Info("checking a sidecar", "server", t.server, "address", address, "err", err.Error())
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
	switch {
	case ready.Status != metav1.ConditionTrue:
		b.setCondition(typ, metav1.ConditionFalse, ready.Reason, ready.Message)
	case !b.geyser.checked:
		b.setCondition(typ, metav1.ConditionUnknown, "GeyserCheckPending", "waiting for the first check of Geyser")
	case !b.geyser.ready:
		b.setCondition(typ, metav1.ConditionFalse, "GeyserUnavailable", "Geyser does not answer, so Bedrock players cannot join; Java players are not affected. Check the geyser container's log")
	default:
		b.setCondition(typ, metav1.ConditionTrue, reasonReady, "Geyser answers Bedrock clients")
	}
}
