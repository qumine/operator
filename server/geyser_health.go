package server

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	api "github.com/qumine/operator/api/qumine/v1alpha1"
	runtimev1 "github.com/qumine/operator/api/runtime/v1"
	"github.com/qumine/operator/workload"
)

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

// currentSidecars are a's Geyser and BlueMap checks while they describe pod.
func (a agentReading) currentSidecars(pod *corev1.Pod, now time.Time) (geyser, blueMap sidecarHealth) {
	if !workload.Started(pod) || a.session != workload.Session(pod) || now.Sub(a.readAt) >= 2*playersPollPeriod {
		return sidecarHealth{}, sidecarHealth{}
	}
	return a.geyser, a.blueMap
}

func (b *statusBuilder) bedrockReady() {
	const typ = api.ServerConditionBedrockReady
	if b.srv.Spec.Bedrock == nil || nativeBedrock(b.srv) {
		meta.RemoveStatusCondition(&b.next.Conditions, typ)
		return
	}
	ready := meta.FindStatusCondition(b.next.Conditions, api.ServerConditionReady)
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
