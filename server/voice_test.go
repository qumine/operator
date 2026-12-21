package server

import (
	"slices"
	"testing"

	api "github.com/qumine/operator/api/gateway/v1alpha1"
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
	route := Route(srv, c, []string{"a.example"}, api.ProxyProtocolNone, RouteOptions{})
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
