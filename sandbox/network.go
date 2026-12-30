package sandbox

import (
	"cmp"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"

	runtimev1 "github.com/qumine/operator/api/runtime/v1"
)

type NetworkOptions struct {
	ServerMetricsNamespace         string
	OperatorNamespace              string
	MirrorService, MirrorNamespace string
	CacheService, CacheNamespace   string
	OperatorPodLabels              map[string]string
	DNSNamespace                   string
	DNSPodLabels                   map[string]string
	// DNSPort is the port the DNS Pods listen on. Network plugins check it
	// after the Service's own port 53 is translated. Zero means 53.
	DNSPort         int
	EgressDenyCIDRs []string
	// EgressAllowCIDRs are reachable despite EgressDenyCIDRs, for a
	// self-hosted object store on a private network.
	EgressAllowCIDRs []string
}

// SetMirror restricts in-cluster cache access to one service and namespace.
func (o *NetworkOptions) SetMirror(value string) error {
	svc, ns, err := serviceRef(value)
	if err == nil {
		o.MirrorService, o.MirrorNamespace = svc, ns
	}
	return err
}

// SetCache restricts access to the download cache to one service and namespace.
func (o *NetworkOptions) SetCache(value string) error {
	svc, ns, err := serviceRef(value)
	if err == nil {
		o.CacheService, o.CacheNamespace = svc, ns
	}
	return err
}

func serviceRef(value string) (name, namespace string, err error) {
	if value == "" {
		return "", "", nil
	}
	svc, ns, ok := strings.Cut(value, ".")
	if !ok || len(validation.IsDNS1035Label(svc)) != 0 || len(validation.IsDNS1123Label(ns)) != 0 {
		return "", "", errors.New("expected a service as name.namespace")
	}
	return svc, ns, nil
}

// CacheURL is the download cache's address, or "" without one.
func (o NetworkOptions) CacheURL() string {
	if o.CacheService == "" {
		return ""
	}
	return "http://" + o.CacheService + "." + o.CacheNamespace + ".svc:8090"
}

// CacheEgress lets Pods reach the cache's Pods on their one port.
func CacheEgress(o NetworkOptions) networkingv1.NetworkPolicyEgressRule {
	return networkingv1.NetworkPolicyEgressRule{
		To: []networkingv1.NetworkPolicyPeer{{
			NamespaceSelector: NamespaceSelector(o.CacheNamespace),
			PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{
				"app.kubernetes.io/name":     "qumine-cache",
				"app.kubernetes.io/instance": o.CacheService,
			}},
		}},
		Ports: []networkingv1.NetworkPolicyPort{Port(8090, corev1.ProtocolTCP)},
	}
}

func (o NetworkOptions) MirrorURL() string {
	if o.MirrorService == "" {
		return ""
	}
	return "http://" + o.MirrorService + "." + o.MirrorNamespace + ".svc:8090"
}

// DownloadEgress adds only the selected cache Pods and their HTTP port.
// Storage endpoints, the rest of the namespace and other ports stay private.
func DownloadEgress(o NetworkOptions) []networkingv1.NetworkPolicyEgressRule {
	rules := []networkingv1.NetworkPolicyEgressRule{DNSEgress(o), PublicEgress(o)}
	if o.MirrorService != "" {
		rules = append(rules, networkingv1.NetworkPolicyEgressRule{
			To: []networkingv1.NetworkPolicyPeer{{
				NamespaceSelector: NamespaceSelector(o.MirrorNamespace),
				PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{
					"app.kubernetes.io/name":     "qumine-mirror",
					"app.kubernetes.io/instance": o.MirrorService,
				}},
			}},
			Ports: []networkingv1.NetworkPolicyPort{Port(8090, corev1.ProtocolTCP)},
		})
	}
	return rules
}

// DefaultEgressDenyCIDRs covers private, shared, loopback and link-local
// ranges, which include cloud metadata endpoints and, on most clusters, the
// Pod and Service ranges.
var DefaultEgressDenyCIDRs = []string{
	"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16",
	"172.16.0.0/12", "192.168.0.0/16", "224.0.0.0/4", "240.0.0.0/4",
	"::1/128", "fc00::/7", "fe80::/10", "ff00::/8",
}

func Port(p int, proto corev1.Protocol) networkingv1.NetworkPolicyPort {
	return networkingv1.NetworkPolicyPort{Protocol: &proto, Port: new(intstr.FromInt32(int32(p)))}
}

func NamespaceSelector(ns string) *metav1.LabelSelector {
	return &metav1.LabelSelector{MatchLabels: map[string]string{corev1.LabelMetadataName: ns}}
}

func AgentIngress(opts NetworkOptions) networkingv1.NetworkPolicyIngressRule {
	return OperatorIngress(opts, Port(runtimev1.AgentPort, corev1.ProtocolTCP))
}

func OperatorIngress(opts NetworkOptions, ports ...networkingv1.NetworkPolicyPort) networkingv1.NetworkPolicyIngressRule {
	return networkingv1.NetworkPolicyIngressRule{
		From: []networkingv1.NetworkPolicyPeer{{
			NamespaceSelector: NamespaceSelector(opts.OperatorNamespace),
			PodSelector:       &metav1.LabelSelector{MatchLabels: opts.OperatorPodLabels},
		}},
		Ports: ports,
	}
}

func DNSEgress(opts NetworkOptions) networkingv1.NetworkPolicyEgressRule {
	port := cmp.Or(opts.DNSPort, 53)
	return networkingv1.NetworkPolicyEgressRule{
		To: []networkingv1.NetworkPolicyPeer{{
			NamespaceSelector: NamespaceSelector(opts.DNSNamespace),
			PodSelector:       &metav1.LabelSelector{MatchLabels: opts.DNSPodLabels},
		}},
		Ports: []networkingv1.NetworkPolicyPort{Port(port, corev1.ProtocolUDP), Port(port, corev1.ProtocolTCP)},
	}
}

func PublicEgress(opts NetworkOptions) networkingv1.NetworkPolicyEgressRule {
	var v4Except, v6Except []string
	for _, c := range opts.EgressDenyCIDRs {
		if strings.Contains(c, ":") {
			v6Except = append(v6Except, c)
		} else {
			v4Except = append(v4Except, c)
		}
	}
	to := []networkingv1.NetworkPolicyPeer{
		{IPBlock: &networkingv1.IPBlock{CIDR: "0.0.0.0/0", Except: v4Except}},
		{IPBlock: &networkingv1.IPBlock{CIDR: "::/0", Except: v6Except}},
	}
	for _, c := range opts.EgressAllowCIDRs {
		to = append(to, networkingv1.NetworkPolicyPeer{IPBlock: &networkingv1.IPBlock{CIDR: c}})
	}
	return networkingv1.NetworkPolicyEgressRule{To: to}
}

// ParseNetwork reads the network flags: the labels of the operator's and
// the DNS Pods as selectors (key=value,...), and comma-separated CIDRs. A
// bad CIDR would only fail later, in every server's NetworkPolicy.
func ParseNetwork(operatorNamespace, operatorPodLabels, dnsNamespace, dnsPodLabels, egressDeny, egressAllow string) (NetworkOptions, error) {
	opLabels, err := labels.ConvertSelectorToLabelsMap(operatorPodLabels)
	if err != nil {
		return NetworkOptions{}, fmt.Errorf("parsing --operator-pod-labels: %w", err)
	}
	dnsLabels, err := labels.ConvertSelectorToLabelsMap(dnsPodLabels)
	if err != nil {
		return NetworkOptions{}, fmt.Errorf("parsing --dns-pod-labels: %w", err)
	}
	deny, allow := splitList(egressDeny), splitList(egressAllow)
	for _, c := range slices.Concat(deny, allow) {
		if _, err := netip.ParsePrefix(c); err != nil {
			return NetworkOptions{}, fmt.Errorf("parsing --egress-deny-cidrs or --egress-allow-cidrs: %w", err)
		}
	}
	return NetworkOptions{OperatorNamespace: operatorNamespace, OperatorPodLabels: opLabels, DNSNamespace: dnsNamespace,
		DNSPodLabels: dnsLabels, EgressDenyCIDRs: deny, EgressAllowCIDRs: allow}, nil
}

func splitList(s string) []string {
	var out []string
	for part := range strings.SplitSeq(s, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}
