package server

import (
	"slices"
	"testing"
	"time"

	agentv1 "github.com/qumine/operator/api/agent/v1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
	"github.com/qumine/operator/workload"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	gatewayv1alpha1 "github.com/qumine/operator/api/gateway/v1alpha1"
	"github.com/qumine/operator/optest"
	"github.com/qumine/operator/sandbox"
	corev1 "k8s.io/api/core/v1"
	gw "sigs.k8s.io/gateway-api/apis/v1"
)

// A shared port belongs only on the headless Service and is restricted
// to Gateway Pods. The plugin's loopback port is never published.
func TestVoiceNetwork(t *testing.T) {
	srv, c := optest.Server(), optest.Class()
	srv.Spec.VoiceChat = true
	c.Spec.Exposure.Gateway.ParentRef.SectionName = new(gw.SectionName("java"))
	route := Route(srv, c, []string{"a.example"}, gatewayv1alpha1.ProxyProtocolNone, RouteOptions{})
	if route.Spec.VoiceChatPort != 24455 || len(route.Spec.ParentRefs) != 2 || *route.Spec.ParentRefs[1].SectionName != "voice" {
		t.Fatalf("route %+v", route.Spec)
	}
	service := Service(srv, c, nil, false)
	rule := NetworkPolicy(srv, c, sandbox.NetworkOptions{}).Spec.Ingress[0]
	if len(rule.From) != 1 || rule.From[0].PodSelector == nil || rule.From[0].NamespaceSelector == nil || !IsHeadless(service) {
		t.Fatal("voice requires private, scoped ingress")
	}
	for _, proto := range []corev1.Protocol{corev1.ProtocolUDP, corev1.ProtocolTCP} {
		if !slices.ContainsFunc(service.Spec.Ports, func(p corev1.ServicePort) bool { return p.Port == 24455 && p.Protocol == proto }) {
			t.Fatal(proto)
		}
		found := false
		for _, port := range rule.Ports {
			if port.Port.IntVal == 24455 && *port.Protocol == proto {
				found = true
			}
		}
		if !found {
			t.Fatal("missing private voice rule", proto)
		}
	}
	applied := optest.Applied()
	applied.Pod.VoiceChat = true
	container := StatefulSet(srv, StatefulSetInput{Applied: applied, Hash: "abc123", Replicas: 1}).Spec.Template.Spec.Containers[0]
	if !slices.ContainsFunc(container.Env, func(v corev1.EnvVar) bool { return v.Name == "QUMINE_VOICE_RELAY" && v.Value == "true" }) {
		t.Fatal("probe disabled")
	}
}

// A broken voice listener must never withdraw the working Java address.
func TestVoiceChatReady(t *testing.T) {
	srv, c := optest.Server(), optest.Class()
	srv.Spec.VoiceChat = true
	c.Spec.Exposure.Gateway.VoiceSectionName = "chat"
	hosts := []string{"a.example.com"}
	route := Route(srv, c, hosts, gatewayv1alpha1.ProxyProtocolNone, RouteOptions{})
	p := parentStatus("chat", true)
	p.Conditions = append(p.Conditions, metav1.Condition{Type: gatewayv1alpha1.RouteConditionVoiceBackendAvailable, Status: metav1.ConditionTrue, Reason: "Ready"})
	route.Status.Parents = []gatewayv1alpha1.RouteParentStatus{parentStatus("java", true), p}
	pod := &corev1.Pod{Status: corev1.PodStatus{
		Phase:      corev1.PodRunning,
		Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		ContainerStatuses: []corev1.ContainerStatus{{
			Name: "server", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
		}},
	}}
	obs := &observed{class: c, route: route, pod: pod}
	now := time.Now()
	reading := agentReading{session: workload.Session(pod), readAt: now, voice: voiceReport(&agentv1.VoiceStatus{Probe: true, Gateways: 1})}
	check := func(status metav1.ConditionStatus, reason string) {
		t.Helper()
		b := newStatusBuilder(srv, obs, now)
		b.replicas = new(int32(1))
		b.routable(hosts, 25565)
		if reading.current(pod, now) {
			b.voice = reading.voice
		}
		srv.Status = b.build()
		got := meta.FindStatusCondition(srv.Status.Conditions, v1alpha1.ServerConditionVoiceChatReady)
		if got == nil || got.Status != status || got.Reason != reason || !meta.IsStatusConditionTrue(srv.Status.Conditions, v1alpha1.ServerConditionReady) || len(srv.Status.Addresses) != 1 {
			t.Fatalf("want %s/%s with Java ready, got %+v", status, reason, srv.Status)
		}
	}
	check(metav1.ConditionTrue, reasonReady)
	p.Conditions[2].ObservedGeneration--
	check(metav1.ConditionUnknown, "VoiceListenerPending")
	p.Conditions[2].ObservedGeneration++
	p.Conditions[3].ObservedGeneration--
	check(metav1.ConditionUnknown, "VoiceBackendPending")
	p.Conditions[3].ObservedGeneration++
	p.Conditions[3].Status = metav1.ConditionFalse
	check(metav1.ConditionFalse, "VoiceBackendUnavailable")
	refs := p.Conditions[1]
	p.Conditions[1].Status = metav1.ConditionFalse
	p.Conditions[1].Reason = "UnsupportedProtocol"
	p.Conditions[1].Message = "voiceChatPort: missing UDP port"
	p.Conditions[3].Reason = "Unresolved"
	check(metav1.ConditionFalse, "VoiceBackendUnavailable")
	if got := meta.FindStatusCondition(srv.Status.Conditions, v1alpha1.ServerConditionVoiceChatReady); got.Message != p.Conditions[1].Message {
		t.Fatalf("missing port diagnostic: %s", got.Message)
	}
	p.Conditions[0].Status = metav1.ConditionFalse
	check(metav1.ConditionFalse, "VoiceListenerRejected")
	p.Conditions[0].Status = metav1.ConditionTrue
	p.Conditions[1] = refs
	p.Conditions[3].Status = metav1.ConditionTrue
	p.Conditions[3].Reason = "Ready"
	reading.session = "previous"
	check(metav1.ConditionUnknown, "VoiceTelemetryMissing")
	reading.session = workload.Session(pod)
	reading.readAt = now.Add(-2 * playersPollPeriod)
	check(metav1.ConditionUnknown, "VoiceTelemetryMissing")
	reading.readAt = now
	reading.voice = voiceReport(nil)
	check(metav1.ConditionUnknown, "VoiceTelemetryMissing")
	reading.voice = voiceReport(&agentv1.VoiceStatus{})
	check(metav1.ConditionFalse, "VoiceProbeDisconnected")
	reading.voice = voiceReport(&agentv1.VoiceStatus{Probe: true})
	check(metav1.ConditionFalse, "VoiceGatewayDisconnected")
	obs.pod = nil
	b := newStatusBuilder(srv, obs, now)
	b.sleeping = true
	srv.Status = b.build()
	if got := meta.FindStatusCondition(srv.Status.Conditions, v1alpha1.ServerConditionVoiceChatReady); got == nil || got.Reason != "Sleeping" || got.Status != metav1.ConditionFalse {
		t.Fatal(got)
	}
	srv.Spec.VoiceChat = false
	obs.class = nil
	if got := meta.FindStatusCondition(newStatusBuilder(srv, obs, now).build().Conditions, v1alpha1.ServerConditionVoiceChatReady); got != nil {
		t.Fatal(got)
	}
}
