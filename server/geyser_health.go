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

type geyserHealth struct{ checked, ready bool }

// geyserAddress is where Bedrock clients reach pod's translator, empty when
// the running Pod has none.
func geyserAddress(pod *corev1.Pod) string {
	if pod.Status.PodIP == "" || !slices.ContainsFunc(pod.Spec.Containers, func(c corev1.Container) bool { return c.Name == "geyser" }) {
		return ""
	}
	return net.JoinHostPort(pod.Status.PodIP, strconv.Itoa(runtimev1.BedrockPort))
}

var geyserClient = &http.Client{
	Timeout:       5 * time.Second,
	Transport:     &http.Transport{DisableKeepAlives: true},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// checkGeyser asks for the server card, like a Bedrock client's list does.
func checkGeyser(ctx context.Context, address string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+address+"/v1/join", nil)
	if err != nil {
		return err
	}
	resp, err := geyserClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected Geyser response %s", resp.Status)
	}
	return nil
}

func (p *poller) geyserHealth(ctx context.Context, t pollTarget) geyserHealth {
	if t.geyser == "" {
		return geyserHealth{}
	}
	err := p.translator(ctx, t.geyser)
	if err != nil {
		logf.FromContext(ctx).V(1).Info("checking Geyser", "server", t.server, "err", err.Error())
	}
	return geyserHealth{checked: true, ready: err == nil}
}

func (a agentReading) currentGeyser(pod *corev1.Pod, now time.Time) geyserHealth {
	if !workload.Started(pod) || a.session != workload.Session(pod) || now.Sub(a.readAt) >= 2*playersPollPeriod {
		return geyserHealth{}
	}
	return a.geyser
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
