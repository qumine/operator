package server

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
	runtimev1 "github.com/qumine/operator/api/runtime/v1"

	"github.com/qumine/operator/kube"
	"github.com/qumine/operator/resolve"
	"github.com/qumine/operator/sandbox"
	"github.com/qumine/operator/workload"
)

// gatewayNameLabel is the Gateway API's label on a Gateway's Pods.
const gatewayNameLabel = "gateway.networking.k8s.io/gateway-name"

// NetworkPolicy admits the game port and spec.bedrock's ports from the
// gateway's Pods (gateway exposure), from anywhere (Service exposure) or
// from the server's namespace (no exposure); the published spec.ports from
// anywhere when the class publishes them and from the namespace otherwise;
// ports with appProtocol http from the namespace and the operator, whose
// proxy forwards to them; the voice bridge from the gateway's Pods, with
// spec.voiceChat; the metrics port from the scraping Pods of
// ServerMetricsNamespace, when set; Geyser's port from the operator too, for
// BedrockReady; and the agent port from the operator only.
func NetworkPolicy(srv *v1alpha1.MinecraftServer, class *v1alpha1.MinecraftServerClass, opts sandbox.NetworkOptions) *networkingv1.NetworkPolicy {
	game := networkingv1.NetworkPolicyIngressRule{Ports: []networkingv1.NetworkPolicyPort{sandbox.Port(runtimev1.GamePort, corev1.ProtocolTCP)}}
	if nativeBedrock(srv) {
		game.Ports = nil
	}
	gw := resolve.Gateway(class)
	var extra *networkingv1.NetworkPolicyIngressRule
	if nativeBedrock(srv) || srv.Spec.Bedrock != nil {
		ports := []networkingv1.NetworkPolicyPort{sandbox.Port(runtimev1.BedrockPort, corev1.ProtocolTCP), sandbox.Port(runtimev1.BedrockPort, corev1.ProtocolUDP)}
		if gw != nil && gw.BedrockParentRef != nil && !nativeBedrock(srv) {
			extra = &networkingv1.NetworkPolicyIngressRule{Ports: ports, From: gatewayPeers(*gw.BedrockParentRef)}
		} else {
			game.Ports = append(game.Ports, ports...)
		}
	}
	namespace := []networkingv1.NetworkPolicyPeer{{NamespaceSelector: sandbox.NamespaceSelector(srv.Namespace), PodSelector: &metav1.LabelSelector{}}}
	switch {
	case gw != nil:
		if srv.Spec.VoiceChat && !nativeBedrock(srv) {
			game.Ports = append(game.Ports, sandbox.Port(voiceBridgePort, corev1.ProtocolTCP), sandbox.Port(voiceBridgePort, corev1.ProtocolUDP))
		}
		ref := gw.ParentRef
		if nativeBedrock(srv) && gw.BedrockParentRef != nil {
			ref = *gw.BedrockParentRef
		}
		game.From = gatewayPeers(ref)
	case resolve.ServiceExposure(class) != nil:
		// Load balancers and node ports reach the Pod from addresses the
		// cluster does not know in advance.
	default:
		game.From = namespace
	}
	ingress := []networkingv1.NetworkPolicyIngressRule{game}
	if extra != nil {
		ingress = append(ingress, *extra)
	}
	if ns := opts.ServerMetricsNamespace; ns != "" {
		ingress = append(ingress, networkingv1.NetworkPolicyIngressRule{
			From:  []networkingv1.NetworkPolicyPeer{{NamespaceSelector: sandbox.NamespaceSelector(ns), PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"qumine.io/scrape": "true"}}}},
			Ports: []networkingv1.NetworkPolicyPort{sandbox.Port(resolve.ServerMetricsPort, corev1.ProtocolTCP)},
		})
	}
	policyPorts := func(ports []v1alpha1.ServerPort) []networkingv1.NetworkPolicyPort {
		var out []networkingv1.NetworkPolicyPort
		for _, p := range ports {
			// Never widen access while a port change waits for a new Pod.
			if opts.ServerMetricsNamespace != "" && p.Port == resolve.ServerMetricsPort {
				continue
			}
			out = append(out, sandbox.Port(int(p.Port), corev1.Protocol(p.Protocol)))
		}
		return out
	}
	published, http := policyPorts(publishedPorts(srv)), policyPorts(resolve.HTTPPorts(srv))
	if len(published) > 0 {
		rule := networkingv1.NetworkPolicyIngressRule{Ports: published}
		if !portsExposed(class) {
			rule.From = namespace
		}
		ingress = append(ingress, rule)
	}
	if len(http) > 0 {
		ingress = append(ingress, networkingv1.NetworkPolicyIngressRule{From: namespace, Ports: http}, sandbox.OperatorIngress(opts, http...))
	}
	if srv.Spec.Bedrock != nil && !nativeBedrock(srv) {
		// For the operator's BedrockReady check.
		ingress = append(ingress, sandbox.OperatorIngress(opts, sandbox.Port(runtimev1.BedrockPort, corev1.ProtocolTCP)))
	}
	egress := []networkingv1.NetworkPolicyEgressRule{{}}
	if class.Spec.Network == nil || class.Spec.Network.Egress != v1alpha1.EgressUnrestricted {
		egress = sandbox.DownloadEgress(opts)
	}
	return networkPolicy(srv, PolicyName(srv, "server"), "server", workload.Selector(srv), append(ingress, sandbox.AgentIngress(opts)), egress)
}

func gatewayPeers(ref gwapiv1.ParentReference) []networkingv1.NetworkPolicyPeer {
	return []networkingv1.NetworkPolicyPeer{{
		NamespaceSelector: sandbox.NamespaceSelector(string(ptr.Deref(ref.Namespace, ""))),
		PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{gatewayNameLabel: string(ref.Name)}},
	}}
}

func networkPolicy(srv *v1alpha1.MinecraftServer, name, component string, pods map[string]string,
	ingress []networkingv1.NetworkPolicyIngressRule, egress []networkingv1.NetworkPolicyEgressRule) *networkingv1.NetworkPolicy {
	return &networkingv1.NetworkPolicy{
		APIVersion: "networking.k8s.io/v1", Kind: "NetworkPolicy",
		ObjectMeta: workload.ObjectMeta(srv, name, component, true),
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: pods},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
			Ingress:     ingress,
			Egress:      egress,
		},
	}
}

func FilesNetworkPolicy(srv *v1alpha1.MinecraftServer, opts sandbox.NetworkOptions) *networkingv1.NetworkPolicy {
	pods := map[string]string{v1alpha1.LabelServerUID: string(srv.UID), kube.LabelComponent: "files"}
	return networkPolicy(srv, PolicyName(srv, "files"), "files", pods,
		[]networkingv1.NetworkPolicyIngressRule{sandbox.AgentIngress(opts)}, []networkingv1.NetworkPolicyEgressRule{sandbox.DNSEgress(opts)})
}

// CacheNetworkPolicy lets the server's Pods with LabelDownloads reach the
// download cache: the game, and the Jobs that check a change. Backups, restores
// and the file manager don't have the label. It only adds to the Pods' own
// policies.
func CacheNetworkPolicy(srv *v1alpha1.MinecraftServer, opts sandbox.NetworkOptions) *networkingv1.NetworkPolicy {
	pods := map[string]string{v1alpha1.LabelServerUID: string(srv.UID), kube.LabelDownloads: kube.DownloadsCache}
	np := networkPolicy(srv, PolicyName(srv, "cache"), "cache", pods, nil, []networkingv1.NetworkPolicyEgressRule{sandbox.CacheEgress(opts)})
	np.Spec.PolicyTypes = []networkingv1.PolicyType{networkingv1.PolicyTypeEgress}
	return np
}

// PolicyName is a name that nobody else's policy has. An apply would take that
// over, and the server and its Jobs must never run without theirs. No server's
// name has a dot, so it is none that an older operator gave (olderPolicyName).
func PolicyName(srv *v1alpha1.MinecraftServer, component string) string {
	return srv.Name + "." + component + "." + string(srv.UID)
}

// olderPolicyName is the name older operators gave the policy, which
// the policies of existing servers keep.
func olderPolicyName(srv *v1alpha1.MinecraftServer, component string) string {
	switch component {
	case "job":
		return srv.Name + "-jobs"
	case "files":
		return srv.Name + "-files"
	}
	return srv.Name
}

// HasPolicy reports whether a policy of srv's selects its Pods of component,
// job or files, and no others. Whoever starts one checks this first, uncached:
// without a policy, such a Pod can reach and be reached by everything. It only
// checks: the server controller, which also records restores on the policy,
// applies it.
func HasPolicy(ctx context.Context, c client.Reader, srv *v1alpha1.MinecraftServer, component string) (bool, error) {
	pods := metav1.LabelSelector{MatchLabels: map[string]string{v1alpha1.LabelServerUID: string(srv.UID), kube.LabelComponent: component}}
	for _, name := range []string{PolicyName(srv, component), olderPolicyName(srv, component)} {
		np := &networkingv1.NetworkPolicy{}
		found, err := kube.Get(ctx, c, types.NamespacedName{Namespace: srv.Namespace, Name: name}, np)
		if err != nil {
			return false, err
		}
		if found && np.DeletionTimestamp.IsZero() && equality.Semantic.DeepEqual(np.Spec.PodSelector, pods) {
			return true, nil
		}
	}
	return false, nil
}

// JobNetworkPolicy gives Job Pods public egress: restores download archives.
func JobNetworkPolicy(srv *v1alpha1.MinecraftServer, opts sandbox.NetworkOptions) *networkingv1.NetworkPolicy {
	pods := map[string]string{v1alpha1.LabelServerUID: string(srv.UID), kube.LabelComponent: "job"}
	return networkPolicy(srv, PolicyName(srv, "job"), "job", pods, nil, sandbox.DownloadEgress(opts))
}
