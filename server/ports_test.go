package server

import (
	"context"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	gatewayv1alpha1 "github.com/qumine/operator/api/gateway/v1alpha1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
	runtimev1 "github.com/qumine/operator/api/runtime/v1"

	"github.com/qumine/operator/kube"
	"github.com/qumine/operator/optest"
	"github.com/qumine/operator/sandbox"
)

var (
	voicePort = v1alpha1.ServerPort{Name: "voice", Protocol: v1alpha1.PortProtocolUDP, Port: 31000}
	mapPort   = v1alpha1.ServerPort{Name: "map", Protocol: v1alpha1.PortProtocolTCP, Port: 31001, AppProtocol: v1alpha1.AppProtocolHTTP}
	highPort  = v1alpha1.ServerPort{Name: "high", Protocol: v1alpha1.PortProtocolTCP, Port: 40000}
)

func portsClass(typ corev1.ServiceType) *v1alpha1.MinecraftServerClass {
	class := optest.Class()
	class.Spec.Exposure.Ports = &v1alpha1.ExposurePorts{Type: typ, Annotations: map[string]string{"metallb.io/allow-shared-ip": "qumine"}}
	return class
}

func serviceClass(typ corev1.ServiceType) *v1alpha1.MinecraftServerClass {
	class := optest.Class()
	class.Spec.Exposure = &v1alpha1.Exposure{Service: &v1alpha1.ExposureService{Type: typ}}
	return class
}

func bedrockClass() *v1alpha1.MinecraftServerClass {
	class := optest.Class()
	class.Spec.Exposure.Gateway.BedrockSectionName = "bedrock"
	return class
}

func withPorts(ports ...v1alpha1.ServerPort) *v1alpha1.MinecraftServer {
	srv := optest.Server()
	srv.Spec.Ports = ports
	return srv
}

func withBedrock() *v1alpha1.MinecraftServer {
	srv := optest.Server()
	srv.Spec.Bedrock = &v1alpha1.Bedrock{}
	return srv
}

func envOf(env []corev1.EnvVar) map[string]string {
	m := map[string]string{}
	for _, e := range env {
		m[e.Name] = e.Value
	}
	return m
}

// The container opens the applied configuration's ports, which apply at the
// next start, and the Bedrock ports with Geyser's environment.
func TestContainerPorts(t *testing.T) {
	a := optest.Applied()
	a.Server.Ports = []runtimev1.Port{{Name: "voice", Protocol: runtimev1.PortProtocolUDP, Port: 31000}}
	env := bedrockPodFor(withBedrock(), optest.Class(), nil).env
	pod := StatefulSet(optest.Server(), StatefulSetInput{Applied: a, Hash: "h", Replicas: 1, BedrockEnv: env}).Spec.Template.Spec
	if len(pod.Containers) != 2 {
		t.Fatal("missing translator")
	}
	c, side := pod.Containers[0], pod.Containers[1]
	want := []corev1.ContainerPort{
		{Name: "minecraft", ContainerPort: 25565, Protocol: corev1.ProtocolTCP},
		{Name: "agent", ContainerPort: 8080, Protocol: corev1.ProtocolTCP},
		{Name: "voice", ContainerPort: 31000, Protocol: corev1.ProtocolUDP},
		{Name: "bedrock", ContainerPort: 19132, Protocol: corev1.ProtocolTCP},
		{Name: "bedrock-rtc", ContainerPort: 19132, Protocol: corev1.ProtocolUDP},
	}
	if !reflect.DeepEqual(c.Ports, want[:3]) || !reflect.DeepEqual(side.Ports, want[3:]) {
		t.Errorf("container ports = %+v and %+v, want %+v", c.Ports, side.Ports, want)
	}
	if envOf(c.Env)["GEYSER_BEDROCK_PORT"] != "" || side.Name != "geyser" || envOf(side.Env)["GEYSER_BEDROCK_PORT"] != "19132" || envOf(side.Env)["GEYSER_JAVA_AUTH_TYPE"] != "online" || len(side.VolumeMounts) != 1 {
		t.Errorf("server environment %+v; sidecar %s with %+v and mounts %+v", c.Env, side.Name, side.Env, side.VolumeMounts)
	}
	plain := StatefulSet(optest.Server(), StatefulSetInput{Applied: optest.Applied(), Hash: "h", Replicas: 1}).Spec.Template.Spec.Containers[0]
	if len(plain.Ports) != 2 || len(templateBedrockEnv(StatefulSet(optest.Server(), StatefulSetInput{Applied: optest.Applied(), Hash: "h"}))) != 0 {
		t.Errorf("a server without extra ports or Bedrock keeps its Pod: %+v %+v", plain.Ports, plain.Env)
	}
}

func servicePortNames(svc *corev1.Service) []string {
	var names []string
	for _, p := range svc.Spec.Ports {
		names = append(names, p.Name+"/"+string(p.Protocol))
	}
	return names
}

func TestServicePorts(t *testing.T) {
	srv := withPorts(voicePort, mapPort)
	srv.Spec.Bedrock = &v1alpha1.Bedrock{}
	tests := []struct {
		name  string
		class *v1alpha1.MinecraftServerClass
		want  []string
	}{
		{"gateway", portsClass(corev1.ServiceTypeLoadBalancer), []string{"minecraft/TCP", "bedrock/TCP", "bedrock-rtc/UDP"}},
		{"LoadBalancer Service", serviceClass(corev1.ServiceTypeLoadBalancer), []string{"minecraft/TCP", "voice/UDP", "bedrock/TCP", "bedrock-rtc/UDP"}},
		{"NodePort Service", serviceClass(corev1.ServiceTypeNodePort), []string{"minecraft/TCP", "voice/UDP"}},
		{"no exposure", &v1alpha1.MinecraftServerClass{}, []string{"minecraft/TCP", "bedrock/TCP", "bedrock-rtc/UDP"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := Service(srv, tt.class, nil, false)
			if exp := tt.class.Spec.Exposure; exp != nil && exp.Service != nil {
				if IsHeadless(svc) || svc.Spec.Type != exp.Service.Type {
					t.Fatalf("direct service: %+v", svc.Spec)
				}
			} else if !IsHeadless(svc) {
				t.Fatal("a private or gateway Service must be headless")
			}
			if got := servicePortNames(svc); !slices.Equal(got, tt.want) {
				t.Errorf("ports = %v, want %v", got, tt.want)
			}
			for _, p := range svc.Spec.Ports {
				if p.Name == "voice" && (p.Port != 31000 || p.TargetPort.IntVal != 31000) {
					t.Errorf("an extra port keeps its number: %+v", p)
				}
				if p.Name == "voice" && svc.Spec.Type == corev1.ServiceTypeNodePort && p.NodePort != 31000 {
					t.Errorf("a NodePort Service asks for the port's own number: %+v", p)
				}
			}
		})
	}
}

func TestPortsService(t *testing.T) {
	srv := withPorts(voicePort, mapPort, highPort)
	if PortsService(srv, optest.Class(), nil, false) != nil {
		t.Error("a gateway without exposure.ports publishes no ports")
	}
	if PortsService(srv, serviceClass(""), nil, false) != nil {
		t.Error("Service exposure adds the ports to the server's own Service")
	}
	if PortsService(withPorts(mapPort), portsClass(""), nil, false) != nil {
		t.Error("http ports are reached through the operator's proxy only")
	}

	lb := PortsService(srv, portsClass(""), nil, false)
	if lb.Name != "srv-ports" || lb.Spec.Type != corev1.ServiceTypeLoadBalancer || lb.Annotations["metallb.io/allow-shared-ip"] != "qumine" ||
		len(lb.OwnerReferences) != 1 || lb.Spec.Selector[v1alpha1.LabelServerUID] != string(srv.UID) {
		t.Fatalf("ports Service = %+v", lb)
	}
	if got := servicePortNames(lb); !slices.Equal(got, []string{"voice/UDP", "high/TCP"}) {
		t.Errorf("ports = %v; http ports are never published", got)
	}
	for _, p := range lb.Spec.Ports {
		if p.NodePort != 0 {
			t.Errorf("a LoadBalancer asks for no node port: %+v", p)
		}
	}

	nodePorts := func(svc *corev1.Service) []int32 {
		var out []int32
		for _, p := range svc.Spec.Ports {
			out = append(out, p.NodePort)
		}
		return out
	}
	np := PortsService(srv, portsClass(corev1.ServiceTypeNodePort), nil, false)
	if got := nodePorts(np); !slices.Equal(got, []int32{31000, 0}) {
		t.Errorf("node ports = %v: the port's own number inside the node port range, allocated outside it", got)
	}
	live := np.DeepCopy()
	live.Spec.Ports[0].NodePort, live.Spec.Ports[1].NodePort = 30123, 30124
	if got := nodePorts(PortsService(srv, portsClass(corev1.ServiceTypeNodePort), live, false)); !slices.Equal(got, []int32{30123, 30124}) {
		t.Errorf("node ports = %v: the ones the cluster allocated stay", got)
	}
	if got := nodePorts(PortsService(srv, portsClass(corev1.ServiceTypeNodePort), nil, true)); !slices.Equal(got, []int32{0, 0}) {
		t.Errorf("node ports = %v: after a refusal no new one is asked for", got)
	}
}

// Who reaches Bedrock and the extra ports.
func TestNetworkPolicyPorts(t *testing.T) {
	opts := optest.Network
	namespace := []networkingv1.NetworkPolicyPeer{{NamespaceSelector: sandbox.NamespaceSelector("games"), PodSelector: &metav1.LabelSelector{}}}
	gatewayPods := []networkingv1.NetworkPolicyPeer{{NamespaceSelector: sandbox.NamespaceSelector("qumine-system"),
		PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{gatewayNameLabel: "minecraft"}}}}
	operator := sandbox.AgentIngress(opts).From
	type rule struct {
		from  []networkingv1.NetworkPolicyPeer
		ports []string
	}
	srv := withPorts(voicePort, mapPort)
	srv.Spec.Bedrock = &v1alpha1.Bedrock{}
	tests := []struct {
		name  string
		class *v1alpha1.MinecraftServerClass
		want  []rule
	}{
		{"gateway without exposure.ports", optest.Class(), []rule{
			{gatewayPods, []string{"TCP/25565", "TCP/19132", "UDP/19132"}}, {namespace, []string{"UDP/31000"}},
			{namespace, []string{"TCP/31001"}}, {operator, []string{"TCP/31001"}}, {operator, []string{"TCP/19132"}}, {operator, []string{"TCP/8080"}}}},
		{"gateway with exposure.ports", portsClass(""), []rule{
			{gatewayPods, []string{"TCP/25565", "TCP/19132", "UDP/19132"}}, {nil, []string{"UDP/31000"}},
			{namespace, []string{"TCP/31001"}}, {operator, []string{"TCP/31001"}}, {operator, []string{"TCP/19132"}}, {operator, []string{"TCP/8080"}}}},
		{"Service exposure", serviceClass(""), []rule{
			{nil, []string{"TCP/25565", "TCP/19132", "UDP/19132"}}, {nil, []string{"UDP/31000"}},
			{namespace, []string{"TCP/31001"}}, {operator, []string{"TCP/31001"}}, {operator, []string{"TCP/19132"}}, {operator, []string{"TCP/8080"}}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []rule
			for _, r := range NetworkPolicy(srv, tt.class, opts).Spec.Ingress {
				var ports []string
				for _, p := range r.Ports {
					ports = append(ports, string(*p.Protocol)+"/"+p.Port.String())
				}
				got = append(got, rule{r.From, ports})
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("ingress =\n%+v\nwant\n%+v", got, tt.want)
			}
		})
	}
	if in := NetworkPolicy(optest.Server(), optest.Class(), opts).Spec.Ingress; len(in) != 2 || len(in[0].Ports) != 1 {
		t.Errorf("a server without ports or Bedrock opens the game port only: %+v", in)
	}
}

func TestRouteAttachesToTheBedrockListener(t *testing.T) {
	route := Route(withBedrock(), bedrockClass(), []string{"a.example.com"}, gatewayv1alpha1.ProxyProtocolNone, RouteOptions{State: RouteStarting})
	refs := route.Spec.ParentRefs
	if len(refs) != 2 || *refs[0].SectionName != "java" || *refs[1].SectionName != "bedrock" || refs[1].Name != "minecraft" ||
		*refs[1].Namespace != "qumine-system" || ptr.Deref(route.Spec.BedrockPort, 0) != 19132 {
		t.Fatalf("parentRefs = %+v, bedrockPort = %v", refs, route.Spec.BedrockPort)
	}
	if *bedrockClass().Spec.Exposure.Gateway.ParentRef.SectionName != "java" {
		t.Error("the class's parentRef must not change")
	}
	route.ResourceVersion = "7"
	if stopped := drainedRoute(withBedrock(), bedrockClass(), route, RouteStopped); len(stopped.Spec.ParentRefs) != 2 || stopped.Spec.BedrockPort == nil {
		t.Errorf("the stopped route keeps the Bedrock listener: %+v", stopped.Spec)
	}
	for name, r := range map[string]*gatewayv1alpha1.MinecraftRoute{
		"no listener": Route(withBedrock(), optest.Class(), []string{"a.example.com"}, gatewayv1alpha1.ProxyProtocolNone, RouteOptions{}),
		"no bedrock":  Route(optest.Server(), bedrockClass(), []string{"a.example.com"}, gatewayv1alpha1.ProxyProtocolNone, RouteOptions{}),
	} {
		if len(r.Spec.ParentRefs) != 1 || r.Spec.BedrockPort != nil {
			t.Errorf("%s: the route attaches to the Java listener only: %+v", name, r.Spec)
		}
	}
}

func parentStatus(section string, accepted bool, conflicted ...string) gatewayv1alpha1.RouteParentStatus {
	status, reason := metav1.ConditionTrue, "Accepted"
	if !accepted {
		status, reason = metav1.ConditionFalse, "NotAllowedByListeners"
	}
	p := gatewayv1alpha1.RouteParentStatus{
		ParentRef:      gwapiv1.ParentReference{Name: "minecraft", Namespace: new(gwapiv1.Namespace("qumine-system")), SectionName: new(gwapiv1.SectionName(section))},
		ControllerName: gatewayv1alpha1.ControllerName,
		Conditions: []metav1.Condition{
			{Type: string(gwapiv1.RouteConditionAccepted), Status: status, Reason: reason, Message: "listener says no"},
			{Type: string(gwapiv1.RouteConditionResolvedRefs), Status: metav1.ConditionTrue, Reason: "ResolvedRefs"},
			{Type: gatewayv1alpha1.RouteConditionProgrammed, Status: metav1.ConditionTrue},
		},
	}
	for _, h := range conflicted {
		p.ConflictedHostnames = append(p.ConflictedHostnames, gwapiv1.Hostname(h))
	}
	return p
}

func routeWith(parents ...gatewayv1alpha1.RouteParentStatus) *gatewayv1alpha1.MinecraftRoute {
	r := Route(withBedrock(), bedrockClass(), []string{"a.example.com", "b.example.com"}, gatewayv1alpha1.ProxyProtocolNone, RouteOptions{})
	r.Status.Parents = parents
	return r
}

// The Bedrock listener's outcome never makes Java players' server
// unroutable: it is BedrockPublished's.
func TestRoutableCountsTheJavaListenerOnly(t *testing.T) {
	hosts := []string{"a.example.com", "b.example.com"}
	tests := []struct {
		name            string
		route           *gatewayv1alpha1.MinecraftRoute
		routable        metav1.ConditionStatus
		published       metav1.ConditionStatus
		publishedReason string
		bedrock         []v1alpha1.ServerAddress
	}{
		{"both accepted", routeWith(parentStatus("java", true), parentStatus("bedrock", true, "b.example.com")),
			metav1.ConditionTrue, metav1.ConditionTrue, reasonPublished, []v1alpha1.ServerAddress{{Hostname: "a.example.com", Port: 19132}}},
		{"Bedrock refused", routeWith(parentStatus("java", true), parentStatus("bedrock", false)),
			metav1.ConditionTrue, metav1.ConditionFalse, v1alpha1.ServerReasonNoBedrockListener, nil},
		{"Bedrock pending", routeWith(parentStatus("java", true)),
			metav1.ConditionTrue, metav1.ConditionFalse, v1alpha1.ServerReasonNoBedrockListener, nil},
		{"Java pending", routeWith(parentStatus("bedrock", true)),
			metav1.ConditionFalse, metav1.ConditionTrue, reasonPublished, []v1alpha1.ServerAddress{{Hostname: "a.example.com", Port: 19132}, {Hostname: "b.example.com", Port: 19132}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := newStatusBuilder(withBedrock(), &observed{class: bedrockClass(), route: tt.route}, time.Now())
			st.routable(hosts, 25565)
			st.bedrock(hosts, 19132)
			if c := meta.FindStatusCondition(st.next.Conditions, v1alpha1.ServerConditionRoutable); c.Status != tt.routable {
				t.Errorf("Routable = %+v, want %s", c, tt.routable)
			}
			c := meta.FindStatusCondition(st.next.Conditions, v1alpha1.ServerConditionBedrockPublished)
			if c.Status != tt.published || c.Reason != tt.publishedReason {
				t.Errorf("BedrockPublished = %+v, want %s %s", c, tt.published, tt.publishedReason)
			}
			if tt.publishedReason == v1alpha1.ServerReasonNoBedrockListener && len(tt.route.Status.Parents) == 2 && !strings.Contains(c.Message, "listener says no") {
				t.Errorf("the listener's message is passed on: %q", c.Message)
			}
			if !reflect.DeepEqual(st.next.BedrockAddresses, tt.bedrock) {
				t.Errorf("bedrockAddresses = %+v, want %+v", st.next.BedrockAddresses, tt.bedrock)
			}
			for _, a := range st.next.Addresses {
				if a.Port != 25565 {
					t.Errorf("addresses are Java addresses only: %+v", st.next.Addresses)
				}
			}
		})
	}
}

// Pumpkin listens for Bedrock players itself, on the ports its Service,
// NetworkPolicy and route have for Geyser. A Pod started before spec.bedrock
// was set doesn't listen yet.
func TestPumpkinBedrock(t *testing.T) {
	srv := withBedrock()
	srv.Spec.Software = v1alpha1.Software{Type: v1alpha1.SoftwarePumpkin, Version: "26.4"}
	a := optest.Applied()
	a.Runtime.Type, a.Server.Software.Type = runtimev1.SoftwarePumpkin, runtimev1.SoftwarePumpkin
	class := serviceClass("")
	svc := Service(srv, class, nil, false)
	if !slices.ContainsFunc(svc.Spec.Ports, func(p corev1.ServicePort) bool {
		return p.Name == bedrockRTCPortName && p.Protocol == corev1.ProtocolUDP
	}) {
		t.Errorf("the Service has no Bedrock ports: %+v", svc.Spec.Ports)
	}
	if got := templateBedrockPod(srv, &observed{class: class, svc: svc}, &updatePlan{}, appliedTemplate{applied: a}); got.wait != "" || got.env != nil {
		t.Errorf("a Pod without Bedrock waits for its address: %+v", got)
	}
	a.Server.Bedrock = true
	if got := templateBedrockPod(srv, &observed{class: class, svc: svc}, &updatePlan{}, appliedTemplate{applied: a}); got.wait == "" {
		t.Error("starts without the address to advertise")
	}
	svc.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: "203.0.113.7"}}
	env := templateBedrockPod(srv, &observed{class: class, svc: svc}, &updatePlan{}, appliedTemplate{applied: a}).env
	sts := StatefulSet(srv, StatefulSetInput{Applied: a, Hash: "h", Replicas: 1, BedrockEnv: env})
	pod := &corev1.Pod{Spec: sts.Spec.Template.Spec, Status: corev1.PodStatus{PodIP: "10.0.0.1"}}
	if len(pod.Spec.Containers) != 1 || envOf(pod.Spec.Containers[0].Env)[runtimev1.EnvBedrockPublicIP] != "203.0.113.7" || !sameEnv(templateBedrockEnv(sts), env) {
		t.Errorf("containers = %+v", pod.Spec.Containers)
	}
	if got := geyserURL(pod); got != "http://10.0.0.1:19132/v1/join" {
		t.Errorf("BedrockReady checks %q", got)
	}
	route := Route(srv, bedrockClass(), []string{"a.example.com"}, gatewayv1alpha1.ProxyProtocolV2, RouteOptions{})
	if len(route.Spec.ParentRefs) != 2 || route.Spec.BedrockPort == nil || route.Spec.BackendRef.Port != runtimev1.GamePort || route.Spec.ProxyProtocol != gatewayv1alpha1.ProxyProtocolV2 {
		t.Errorf("route = %+v", route.Spec)
	}
}

// The addresses published to Bedrock players and the environment Geyser
// starts with must agree, including while a load balancer has no IP.
func TestBedrockPublished(t *testing.T) {
	dedicated := optest.Server()
	dedicated.Spec.Software.Type = v1alpha1.SoftwareBedrock
	lb := func(ingress ...corev1.LoadBalancerIngress) *observed {
		class := serviceClass("") // defaults to LoadBalancer
		svc := Service(withBedrock(), class, nil, false)
		svc.Status.LoadBalancer.Ingress = ingress
		return &observed{class: class, svc: svc}
	}
	tests := []struct {
		name    string
		srv     *v1alpha1.MinecraftServer
		obs     *observed
		reason  string // "" removes the condition
		wait    bool
		env     map[string]string
		bedrock []v1alpha1.ServerAddress
	}{
		{"without bedrock", optest.Server(), &observed{class: bedrockClass()}, "", false, nil, nil},
		{"gateway without a Bedrock listener", withBedrock(), &observed{class: optest.Class()}, v1alpha1.ServerReasonNoBedrockListener, false,
			map[string]string{"GEYSER_ADVANCED_BEDROCK_SIGNALING_TRUSTED_PROXIES": "0.0.0.0/0,::/0",
				"GEYSER_ADVANCED_BEDROCK_PREFER_SIGNALING_PROXY_ADDRESS": "true"}, nil},
		{"no exposure", withBedrock(), &observed{class: &v1alpha1.MinecraftServerClass{}}, v1alpha1.ServerReasonUnsupportedExposure, false, nil, nil},
		{"NodePort Service", withBedrock(), &observed{class: serviceClass(corev1.ServiceTypeNodePort)}, v1alpha1.ServerReasonUnsupportedExposure, false, nil, nil},
		{"load balancer without an address", withBedrock(), lb(), v1alpha1.ServerReasonNoAddress, true, nil, nil},
		{"dedicated server with a hostname only", dedicated, lb(corev1.LoadBalancerIngress{Hostname: "lb.example.com"}), v1alpha1.ServerReasonNoAddress, true, nil, nil},
		{"load balancer with a hostname only", withBedrock(), lb(corev1.LoadBalancerIngress{Hostname: "lb.example.com"}),
			v1alpha1.ServerReasonNoAddress, false, nil, nil},
		{"load balancer", withBedrock(), lb(corev1.LoadBalancerIngress{IP: "203.0.113.7"}, corev1.LoadBalancerIngress{IP: "203.0.113.8"}),
			reasonPublished, false, map[string]string{"GEYSER_BEDROCK_SIGNALING_ADVERTISE_ADDRESSES": "203.0.113.7"},
			[]v1alpha1.ServerAddress{{Hostname: "203.0.113.7", Port: 19132}, {Hostname: "203.0.113.8", Port: 19132}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pod := bedrockPodFor(tt.srv, tt.obs.class, tt.obs.svc)
			if nativeBedrock(tt.srv) {
				pod = nativeBedrockPod(runtimev1.ServerConfig{}, tt.obs.class, tt.obs.svc)
			}
			if (pod.wait != "") != tt.wait {
				t.Errorf("wait = %q, want %v", pod.wait, tt.wait)
			}
			want := map[string]string{}
			if tt.srv.Spec.Bedrock != nil {
				want = map[string]string{"GEYSER_JAVA_ADDRESS": "127.0.0.1", "GEYSER_JAVA_PORT": "25565", "GEYSER_JAVA_AUTH_TYPE": "online", "GEYSER_BEDROCK_PORT": "19132", "GEYSER_BEDROCK_SIGNALING_MODE": "builtin",
					"GEYSER_BEDROCK_SIGNALING_STUN_DISCOVERY": "false"}
				maps.Copy(want, tt.env)
			}
			if got := envOf(pod.env); !maps.Equal(got, want) {
				t.Errorf("Geyser environment = %v, want %v", got, want)
			}

			status := metav1.ConditionFalse
			if tt.reason == reasonPublished {
				status = metav1.ConditionTrue
			}
			tt.srv.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ServerConditionBedrockPublished, Status: metav1.ConditionTrue, Reason: reasonPublished}}
			tt.srv.Status.BedrockAddresses = []v1alpha1.ServerAddress{{Hostname: "old.example.com", Port: 19132}}
			st := newStatusBuilder(tt.srv, tt.obs, time.Now())
			st.bedrock([]string{"a.example.com"}, 19132)
			c := meta.FindStatusCondition(st.next.Conditions, v1alpha1.ServerConditionBedrockPublished)
			switch {
			case tt.reason == "" && c != nil:
				t.Errorf("the condition stays without spec.bedrock: %+v", c)
			case tt.reason != "" && (c == nil || c.Reason != tt.reason || c.Status != status):
				t.Errorf("BedrockPublished = %+v, want %s %s", c, status, tt.reason)
			}
			if !reflect.DeepEqual(st.next.BedrockAddresses, tt.bedrock) {
				t.Errorf("bedrockAddresses = %+v, want %+v", st.next.BedrockAddresses, tt.bedrock)
			}
		})
	}
}

func TestPortsExposed(t *testing.T) {
	published := func(typ corev1.ServiceType, nodePorts []int32, ingress ...corev1.LoadBalancerIngress) *corev1.Service {
		svc := PortsService(withPorts(voicePort, mapPort, highPort), portsClass(typ), nil, false)
		for i := range svc.Spec.Ports {
			if nodePorts != nil {
				svc.Spec.Ports[i].NodePort = nodePorts[i]
			}
		}
		svc.Status.LoadBalancer.Ingress = ingress
		return svc
	}
	statuses := func(address string, voice, high int32) []v1alpha1.PortStatus {
		return []v1alpha1.PortStatus{{Name: "voice", Protocol: v1alpha1.PortProtocolUDP, Address: address, Port: voice},
			{Name: "high", Protocol: v1alpha1.PortProtocolTCP, Address: address, Port: high}}
	}
	srv := withPorts(voicePort, mapPort, highPort)
	tests := []struct {
		name   string
		srv    *v1alpha1.MinecraftServer
		obs    *observed
		reason string // "" removes the condition
		ports  []v1alpha1.PortStatus
	}{
		{"without ports", optest.Server(), &observed{class: portsClass("")}, "", nil},
		{"http ports only", withPorts(mapPort), &observed{class: optest.Class()}, reasonExposed, nil},
		{"gateway without exposure.ports", srv, &observed{class: optest.Class()}, v1alpha1.ServerReasonNotExposed, nil},
		{"no Service yet", srv, &observed{class: portsClass("")}, v1alpha1.ServerReasonAddressPending, nil},
		{"no address yet", srv, &observed{class: portsClass(""), portsSvc: published("", nil)}, v1alpha1.ServerReasonAddressPending, nil},
		{"load balancer", srv, &observed{class: portsClass(""), portsSvc: published("", nil, corev1.LoadBalancerIngress{IP: "203.0.113.7"})},
			reasonExposed, statuses("203.0.113.7", 31000, 40000)},
		{"node ports pending", srv, &observed{class: portsClass(corev1.ServiceTypeNodePort), portsSvc: published(corev1.ServiceTypeNodePort, []int32{31000, 0})},
			v1alpha1.ServerReasonAddressPending, nil},
		{"node ports", srv, &observed{class: portsClass(corev1.ServiceTypeNodePort), portsSvc: published(corev1.ServiceTypeNodePort, []int32{31000, 40000})},
			reasonExposed, statuses("", 31000, 40000)},
		{"node port changed", srv, &observed{class: portsClass(corev1.ServiceTypeNodePort), portsSvc: published(corev1.ServiceTypeNodePort, []int32{31000, 30555})},
			v1alpha1.ServerReasonNodePortChanged, statuses("", 31000, 30555)},
		{"a port the Service lacks", withPorts(voicePort, highPort, v1alpha1.ServerPort{Name: "new", Protocol: v1alpha1.PortProtocolUDP, Port: 31002}),
			&observed{class: portsClass(""), portsSvc: published("", nil, corev1.LoadBalancerIngress{IP: "203.0.113.7"})}, v1alpha1.ServerReasonAddressPending, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.srv.Status.Ports = []v1alpha1.PortStatus{{Name: "old", Protocol: v1alpha1.PortProtocolUDP, Port: 1}}
			tt.srv.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ServerConditionPortsExposed, Status: metav1.ConditionTrue, Reason: reasonExposed}}
			st := newStatusBuilder(tt.srv, tt.obs, time.Now())
			st.ports()
			c := meta.FindStatusCondition(st.next.Conditions, v1alpha1.ServerConditionPortsExposed)
			switch {
			case tt.reason == "" && c != nil:
				t.Errorf("the condition stays without spec.ports: %+v", c)
			case tt.reason != "" && (c == nil || c.Reason != tt.reason || (c.Status == metav1.ConditionTrue) != (tt.reason == reasonExposed)):
				t.Errorf("PortsExposed = %+v, want reason %s", c, tt.reason)
			}
			if !reflect.DeepEqual(st.next.Ports, tt.ports) {
				t.Errorf("status.ports = %+v, want %+v", st.next.Ports, tt.ports)
			}
		})
	}
	// Service exposure publishes the ports on the server's own Service.
	svc := Service(srv, serviceClass(""), nil, false)
	svc.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{Hostname: "lb.example.com"}}
	st := newStatusBuilder(srv, &observed{class: serviceClass(""), svc: svc}, time.Now())
	st.ports()
	if want := statuses("lb.example.com", 31000, 40000); !reflect.DeepEqual(st.next.Ports, want) {
		t.Errorf("status.ports = %+v, want %+v", st.next.Ports, want)
	}
}

// A Service named like the ports Service that the server does not own is
// left alone. A user's own lacks the operator's label, so the manager's
// cache does not hold it.
func TestPortsServiceNameTaken(t *testing.T) {
	srv := withPorts(voicePort)
	other := &corev1.Service{Namespace: "games", Name: "srv-ports",
		Spec: corev1.ServiceSpec{Selector: map[string]string{"app": "mine"}, Ports: []corev1.ServicePort{{Name: "web", Port: 80}}}}
	api := fakeClient(srv, other)
	r := &Reconciler{Client: managedServicesOnly(api), APIReader: api}
	if err := r.reconcilePortsService(t.Context(), srv, &observed{class: portsClass("")}); err != nil {
		t.Fatal(err)
	}
	got := &corev1.Service{}
	if err := api.Get(t.Context(), client.ObjectKeyFromObject(other), got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Spec, other.Spec) || len(got.OwnerReferences) != 0 {
		t.Errorf("another Service was taken over: %+v", got)
	}
}

// The cache may not show the server's own ports Service yet. It is still the
// server's, and keeps the node port the cluster allocated.
func TestPortsServiceMissingFromTheCache(t *testing.T) {
	srv, class := withPorts(voicePort), portsClass(corev1.ServiceTypeNodePort)
	own := PortsService(srv, class, nil, false)
	own.Spec.Ports[0].NodePort = 30555
	api := fakeClient(srv, own)
	stale := interceptor.NewClient(api.(client.WithWatch), interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return apierrors.NewNotFound(corev1.Resource("services"), own.Name)
		},
	})
	srv.Spec.Ports = append(srv.Spec.Ports, highPort)
	r := &Reconciler{Client: stale, APIReader: api}
	if err := r.reconcilePortsService(t.Context(), srv, &observed{class: class}); err != nil {
		t.Fatal(err)
	}
	got := &corev1.Service{}
	if err := api.Get(t.Context(), client.ObjectKeyFromObject(own), got); err != nil {
		t.Fatal(err)
	}
	if len(got.Spec.Ports) != 2 || got.Spec.Ports[0].NodePort != 30555 {
		t.Errorf("ports = %+v, want the allocated node port kept and the new port added", got.Spec.Ports)
	}
}

// PortsExposed names the Service that holds the name, and the ports are
// published once it is gone.
func TestTakenPortsServiceNameIsReported(t *testing.T) {
	t.Parallel()
	c := optest.NewCluster(t, indexes)
	r := scenarioReconciler(c, &events.FakeRecorder{})
	r.Client = managedServicesOnly(c.Client)
	c.Run(&v1alpha1.MinecraftServerList{}, r)
	c.Fixtures("ports-class", false)
	optest.Edit(c, &v1alpha1.MinecraftServerClass{Name: "ports-class"}, func(cl *v1alpha1.MinecraftServerClass) {
		cl.Spec.Exposure.Ports = &v1alpha1.ExposurePorts{Type: corev1.ServiceTypeLoadBalancer}
	})
	other := &corev1.Service{Namespace: "games", Name: "pv-ports", Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Name: "web", Port: 80}}}}
	c.MustCreate(other)
	c.RunningServer("pv", "ports-class", func(s *v1alpha1.MinecraftServer) { s.Spec.Ports = []v1alpha1.ServerPort{voicePort} })
	s := c.Server("pv")
	if err := optest.ExpectCondition(s, v1alpha1.ServerConditionPortsExposed, metav1.ConditionFalse, v1alpha1.ServerReasonAddressPending); err != nil {
		t.Fatal(err)
	}
	if msg := optest.Condition(s, v1alpha1.ServerConditionPortsExposed).Message; !strings.Contains(msg, "pv-ports") {
		t.Errorf("PortsExposed does not name the Service: %q", msg)
	}
	res, err := r.Reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key("pv")})
	if err != nil || res.RequeueAfter <= 0 || res.RequeueAfter > time.Minute {
		t.Errorf("requeue after %s, %v; no event tells that the name is free", res.RequeueAfter, err)
	}
	c.MustDelete(other)
	c.Settle()
	if msg := optest.Condition(c.Server("pv"), v1alpha1.ServerConditionPortsExposed).Message; !strings.Contains(msg, "load balancer") {
		t.Errorf("PortsExposed after the name is free: %q", msg)
	}
}

// A user's Service with the server's own name keeps its selector and ports.
// Players would reach the wrong Pods through it, so Routable names it, and
// the server is published once the name is free.
func TestTakenServiceNameIsReported(t *testing.T) {
	t.Parallel()
	for name, gateway := range map[string]bool{"gateway": true, "load balancer": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := optest.NewCluster(t, indexes)
			r := scenarioReconciler(c, &events.FakeRecorder{})
			r.Client = managedServicesOnly(c.Client)
			c.Run(&v1alpha1.MinecraftServerList{}, r)
			c.Fixtures("taken-class", false)
			if !gateway {
				optest.Edit(c, &v1alpha1.MinecraftServerClass{Name: "taken-class"}, func(cl *v1alpha1.MinecraftServerClass) {
					cl.Spec.Exposure = serviceClass(corev1.ServiceTypeLoadBalancer).Spec.Exposure
				})
			}
			other := &corev1.Service{Namespace: "games", Name: "sv", Spec: corev1.ServiceSpec{
				Selector: map[string]string{"app": "mine"}, Ports: []corev1.ServicePort{{Name: "web", Port: 80}}}}
			c.MustCreate(other)
			c.RunningServer("sv", "taken-class", func(*v1alpha1.MinecraftServer) {})

			got := &corev1.Service{Namespace: "games", Name: "sv"}
			c.Read(got)
			if !reflect.DeepEqual(got.Spec, other.Spec) || len(got.OwnerReferences) != 0 {
				t.Errorf("a user's Service was taken over: %+v", got)
			}
			s := c.Server("sv")
			if err := optest.ExpectCondition(s, v1alpha1.ServerConditionRoutable, metav1.ConditionFalse, v1alpha1.ServerReasonAddressPending); err != nil {
				t.Fatal(err)
			}
			if msg := optest.Condition(s, v1alpha1.ServerConditionRoutable).Message; !strings.Contains(msg, "a Service named sv exists") {
				t.Errorf("Routable does not name the Service: %q", msg)
			}
			res, err := r.Reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key("sv")})
			if err != nil || res.RequeueAfter <= 0 || res.RequeueAfter > time.Minute {
				t.Errorf("requeue after %s, %v; no event tells that the name is free", res.RequeueAfter, err)
			}
			c.MustDelete(other)
			c.Settle()
			own := &corev1.Service{Namespace: "games", Name: "sv"}
			c.Read(own)
			if !metav1.IsControlledBy(own, c.Server("sv")) {
				t.Errorf("the server did not create its Service: %+v", own)
			}
			if msg := optest.Condition(c.Server("sv"), v1alpha1.ServerConditionRoutable).Message; strings.Contains(msg, "a Service named") {
				t.Errorf("Routable after the name is free: %q", msg)
			}
		})
	}
}

// managedServicesOnly reads Services like the manager's cache, which holds
// only those with the operator's label.
func managedServicesOnly(c client.Client) client.Client {
	return interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			err := c.Get(ctx, key, obj, opts...)
			if svc, ok := obj.(*corev1.Service); err == nil && ok && svc.Labels[kube.LabelManagedBy] != kube.ManagedBy {
				return apierrors.NewNotFound(corev1.Resource("services"), key.Name)
			}
			return err
		},
	})
}

func geyserEnv(c *optest.Cluster, name string) map[string]string {
	return envOf(templateBedrockEnv(c.StatefulSet(name)))
}

// With a LoadBalancer Service, a Bedrock server starts once the load
// balancer has the address Geyser advertises.
func TestBedrockWaitsForTheLoadBalancer(t *testing.T) {
	t.Parallel()
	c := scenario(t)
	c.Fixtures("lb-class", false)
	optest.Edit(c, &v1alpha1.MinecraftServerClass{Name: "lb-class"}, func(cl *v1alpha1.MinecraftServerClass) {
		cl.Spec.Exposure = &v1alpha1.Exposure{Service: &v1alpha1.ExposureService{Type: corev1.ServiceTypeLoadBalancer}}
	})
	srv := optest.NewServer("geyser", "lb-class")
	srv.Spec.Bedrock = &v1alpha1.Bedrock{}
	c.MustCreate(srv)
	c.Settle()
	if r := *c.StatefulSet("geyser").Spec.Replicas; r != 0 {
		t.Fatalf("replicas = %d; the server waits for the load balancer's address", r)
	}
	s := c.Server("geyser")
	if s.Status.Phase != v1alpha1.ServerProvisioning {
		t.Errorf("phase while waiting for the load balancer = %s, want Provisioning", s.Status.Phase)
	}
	if err := optest.ExpectCondition(s, v1alpha1.ServerConditionBedrockPublished, metav1.ConditionFalse, v1alpha1.ServerReasonNoAddress); err != nil {
		t.Fatal(err)
	}
	if c := optest.Condition(s, v1alpha1.ServerConditionReady); !strings.Contains(c.Message, "load balancer") {
		t.Errorf("Ready says why the server waits: %+v", c)
	}

	svc := &corev1.Service{Namespace: "games", Name: "geyser"}
	c.Read(svc)
	if got := servicePortNames(svc); !slices.Equal(got, []string{"minecraft/TCP", "bedrock/TCP", "bedrock-rtc/UDP"}) {
		t.Errorf("Service ports = %v", got)
	}
	svc.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: "203.0.113.7"}}
	if err := c.Status().Update(t.Context(), svc); err != nil {
		t.Fatal(err)
	}
	c.Settle()
	if r := *c.StatefulSet("geyser").Spec.Replicas; r != 1 {
		t.Fatalf("replicas = %d; the server starts once the address exists", r)
	}
	if env := geyserEnv(c, "geyser"); env["GEYSER_BEDROCK_SIGNALING_ADVERTISE_ADDRESSES"] != "203.0.113.7" {
		t.Errorf("Geyser advertises the load balancer's address: %v", env)
	}
	s = c.Server("geyser")
	if err := optest.ExpectCondition(s, v1alpha1.ServerConditionBedrockPublished, metav1.ConditionTrue, reasonPublished); err != nil {
		t.Fatal(err)
	}
	if want := []v1alpha1.ServerAddress{{Hostname: "203.0.113.7", Port: 19132}}; !reflect.DeepEqual(s.Status.BedrockAddresses, want) {
		t.Errorf("bedrockAddresses = %+v", s.Status.BedrockAddresses)
	}
}

// Turning Bedrock on or off changes a running server's Pod at once, with the
// configuration it runs.
func TestBedrockRestartsARunningServer(t *testing.T) {
	t.Parallel()
	c := scenario(t)
	c.Fixtures("gw-class", false)
	optest.Edit(c, &v1alpha1.MinecraftServerClass{Name: "gw-class"}, func(cl *v1alpha1.MinecraftServerClass) {
		cl.Spec.Exposure.Gateway.BedrockSectionName = "bedrock"
	})
	srv := c.RunningServer("gb", "gw-class", nil)
	hash := c.StatefulSet("gb").Spec.Template.Annotations[AnnotationConfigHash]
	if len(geyserEnv(c, "gb")) != 0 {
		t.Fatal("Geyser's environment without spec.bedrock")
	}

	optest.Edit(c, srv, func(s *v1alpha1.MinecraftServer) { s.Spec.Bedrock = &v1alpha1.Bedrock{} })
	c.Settle()
	sts := c.StatefulSet("gb")
	if env := geyserEnv(c, "gb"); env["GEYSER_ADVANCED_BEDROCK_PREFER_SIGNALING_PROXY_ADDRESS"] != "true" {
		t.Fatalf("turning Bedrock on sets Geyser's environment: %v", env)
	}
	if sts.Spec.Template.Annotations[AnnotationConfigHash] != hash || *sts.Spec.Replicas != 1 {
		t.Errorf("the server keeps its configuration and runs: hash %s, replicas %d", sts.Spec.Template.Annotations[AnnotationConfigHash], *sts.Spec.Replicas)
	}
	route := &gatewayv1alpha1.MinecraftRoute{Namespace: "games", Name: "gb"}
	c.Read(route)
	if len(route.Spec.ParentRefs) != 2 || route.Spec.BedrockPort == nil {
		t.Errorf("the route attaches to the Bedrock listener: %+v", route.Spec)
	}
	np := &networkingv1.NetworkPolicy{Namespace: "games", Name: PolicyName(c.Server("gb"), "server")}
	c.Read(np)
	if len(np.Spec.Ingress[0].Ports) != 3 {
		t.Errorf("the gateway reaches the Bedrock ports: %+v", np.Spec.Ingress[0])
	}

	optest.Edit(c, c.Server("gb"), func(s *v1alpha1.MinecraftServer) { s.Spec.Bedrock = nil })
	c.Settle()
	if env := geyserEnv(c, "gb"); len(env) != 0 {
		t.Errorf("turning Bedrock off removes Geyser's environment: %v", env)
	}
	if meta.FindStatusCondition(c.Server("gb").Status.Conditions, v1alpha1.ServerConditionBedrockPublished) != nil {
		t.Error("BedrockPublished is set only while spec.bedrock is")
	}
}

// The ports Service follows spec.ports at once, and goes with the last
// published port.
func TestPortsServiceFollowsTheSpec(t *testing.T) {
	t.Parallel()
	c := scenario(t)
	c.Fixtures("ports-class", false)
	optest.Edit(c, &v1alpha1.MinecraftServerClass{Name: "ports-class"}, func(cl *v1alpha1.MinecraftServerClass) {
		cl.Spec.Exposure.Ports = &v1alpha1.ExposurePorts{Type: corev1.ServiceTypeLoadBalancer}
	})
	srv := c.RunningServer("pv", "ports-class", func(s *v1alpha1.MinecraftServer) { s.Spec.Ports = []v1alpha1.ServerPort{voicePort, highPort} })
	key := optest.Key("pv-ports")
	svc := &corev1.Service{}
	if !c.Exists(key, svc) || !slices.Equal(servicePortNames(svc), []string{"voice/UDP", "high/TCP"}) {
		t.Fatalf("ports Service = %+v", svc.Spec)
	}
	if err := optest.ExpectCondition(c.Server("pv"), v1alpha1.ServerConditionPortsExposed, metav1.ConditionFalse, v1alpha1.ServerReasonAddressPending); err != nil {
		t.Fatal(err)
	}
	svc.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: "203.0.113.9"}}
	if err := c.Status().Update(t.Context(), svc); err != nil {
		t.Fatal(err)
	}
	c.Settle()
	s := c.Server("pv")
	if err := optest.ExpectCondition(s, v1alpha1.ServerConditionPortsExposed, metav1.ConditionTrue, reasonExposed); err != nil {
		t.Fatal(err)
	}
	if len(s.Status.Ports) != 2 || s.Status.Ports[0].Address != "203.0.113.9" {
		t.Errorf("status.ports = %+v", s.Status.Ports)
	}

	optest.Edit(c, srv, func(s *v1alpha1.MinecraftServer) { s.Spec.Ports = []v1alpha1.ServerPort{voicePort} })
	c.Settle()
	c.Read(svc)
	if !slices.Equal(servicePortNames(svc), []string{"voice/UDP"}) {
		t.Errorf("a removed port leaves the Service at once: %v", servicePortNames(svc))
	}
	optest.Edit(c, c.Server("pv"), func(s *v1alpha1.MinecraftServer) { s.Spec.Ports = nil })
	c.Settle()
	if c.Exists(key, &corev1.Service{}) {
		t.Error("the ports Service goes with the last port")
	}
	if s := c.Server("pv"); s.Status.Ports != nil || meta.FindStatusCondition(s.Status.Conditions, v1alpha1.ServerConditionPortsExposed) != nil {
		t.Errorf("status.ports and PortsExposed go with spec.ports: %+v", s.Status)
	}
}

func TestNativeBedrockPorts(t *testing.T) {
	srv := optest.Server()
	srv.Spec.Software.Type = v1alpha1.SoftwareBedrock
	class := serviceClass(corev1.ServiceTypeLoadBalancer)
	svc := Service(srv, class, nil, false)
	if !reflect.DeepEqual(svc.Spec.Ports, bedrockServicePorts()) {
		t.Fatalf("dedicated ports: %+v", svc.Spec.Ports)
	}
	a := optest.Applied()
	a.Runtime.Type = runtimev1.SoftwareBedrock
	if v := nativeBedrockPod(a.Server, class, svc); v.wait == "" {
		t.Fatal("started before the load balancer had an address")
	}
	svc.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: "192.0.2.8"}}
	bds := nativeBedrockPod(a.Server, class, svc)
	env := templateBedrockEnv(StatefulSet(srv, StatefulSetInput{Applied: a, Hash: "h", Replicas: 1, BedrockEnv: bds.env}))
	if bds.wait != "" || len(env) != 1 || env[0].Name != runtimev1.EnvBedrockPublicIP || env[0].Value != "192.0.2.8" {
		t.Fatalf("BDS must advertise the LB IP without Geyser: %+v", bds)
	}
	svc.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{Hostname: "bds.example.net"}}
	if v := nativeBedrockPod(a.Server, class, svc); v.wait == "" {
		t.Fatal("advertised a hostname instead of an IP")
	}
	a.Server.Properties = []runtimev1.Property{{Name: "server-public-ip", Value: "192.0.2.9"}}
	if v := nativeBedrockPod(a.Server, class, svc); v.wait != "" || len(v.env) > 0 {
		t.Fatal("overrode an explicit public address")
	}
	a.Pod.DownloadProxy = "https://mirror.example.net/games"
	container := StatefulSet(srv, StatefulSetInput{Applied: a, Hash: "h", Replicas: 1}).Spec.Template.Spec.Containers[0]
	if envOf(container.Env)[runtimev1.EnvDownloadProxy] != a.Pod.DownloadProxy {
		t.Fatalf("Pod missing download proxy: %v", container.Env)
	}
	ports := container.Ports
	if len(ports) != 3 || ports[0].Name != "agent" || ports[1].ContainerPort != 19132 || ports[2].ContainerPort != 19132 || ports[1].Protocol != corev1.ProtocolTCP || ports[2].Protocol != corev1.ProtocolUDP {
		t.Fatalf("Bedrock Pod ports: %+v", ports)
	}
	policy := NetworkPolicy(srv, class, sandbox.NetworkOptions{})
	if game := policy.Spec.Ingress[0].Ports; len(game) != 2 || game[0].Port.IntVal != 19132 || game[1].Port.IntVal != 19132 {
		t.Fatalf("Bedrock traffic policy: %+v", game)
	}
}

func TestListenerPublication(t *testing.T) {
	const java = gatewayv1alpha1.RouteConditionJavaBackendAvailable
	const bedrock = gatewayv1alpha1.RouteConditionBedrockBackendAvailable
	hosts := []string{"a.example.com", "b.example.com"}
	for _, tt := range []struct {
		name   string
		change func(*gatewayv1alpha1.RouteParentStatus)
		want   bool
	}{
		{"older Gateway", func(*gatewayv1alpha1.RouteParentStatus) {}, true},
		{"drained with resolved ports", func(p *gatewayv1alpha1.RouteParentStatus) {
			protocol := java
			if *p.ParentRef.SectionName == "bedrock" {
				protocol = bedrock
			}
			p.Conditions = append(p.Conditions, metav1.Condition{Type: protocol, Status: metav1.ConditionFalse, Reason: "Drained"})
		}, true},
		{"wrong controller", func(p *gatewayv1alpha1.RouteParentStatus) { p.ControllerName = "other.example/controller" }, false},
		{"wrong gateway", func(p *gatewayv1alpha1.RouteParentStatus) { p.ParentRef.Name = "other" }, false},
		{"wrong listener", func(p *gatewayv1alpha1.RouteParentStatus) {
			p.ParentRef.SectionName = new(gwapiv1.SectionName("voice"))
		}, false},
		{"stale acceptance", func(p *gatewayv1alpha1.RouteParentStatus) { p.Conditions[0].ObservedGeneration-- }, false},
		{"missing programming", func(p *gatewayv1alpha1.RouteParentStatus) { p.Conditions = p.Conditions[:2] }, false},
		{"stale programming", func(p *gatewayv1alpha1.RouteParentStatus) { p.Conditions[2].ObservedGeneration-- }, false},
		{"older Gateway unresolved", func(p *gatewayv1alpha1.RouteParentStatus) { p.Conditions[1].Status = metav1.ConditionFalse }, false},
		{"unserved", func(p *gatewayv1alpha1.RouteParentStatus) { p.Conditions[2].Status = metav1.ConditionFalse }, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := routeWith(parentStatus("java", true), parentStatus("bedrock", true))
			for i := range r.Status.Parents {
				tt.change(&r.Status.Parents[i])
			}
			checkPublication(t, r, hosts, tt.want, tt.want)
		})
	}
	for _, tt := range []struct {
		name, javaReason, bedrockReason string
		wantJava, wantBedrock           bool
	}{
		{"broken Bedrock", "Ready", "Unresolved", true, false},
		{"broken Java", "Unresolved", "Ready", false, true},
		{"no ready endpoints with broken voice", "NoReadyEndpoints", "NoReadyEndpoints", true, true},
		{"drain masks port errors", "Drained", "Drained", false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := routeWith(parentStatus("java", true), parentStatus("bedrock", true))
			for i, reason := range []string{tt.javaReason, tt.bedrockReason} {
				p := &r.Status.Parents[i]
				p.Conditions[1].Status = metav1.ConditionFalse
				c := metav1.Condition{Type: []string{java, bedrock}[i], Status: metav1.ConditionFalse, Reason: reason}
				if reason == "Ready" {
					c.Status = metav1.ConditionTrue
				}
				p.Conditions = append(p.Conditions, c)
			}
			checkPublication(t, r, hosts, tt.wantJava, tt.wantBedrock)
			for i := range r.Status.Parents {
				r.Status.Parents[i].Conditions[3].ObservedGeneration--
			}
			checkPublication(t, r, hosts, false, false)
			for i := range r.Status.Parents {
				r.Status.Parents[i].Conditions[3].ObservedGeneration++
				r.Status.Parents[i].Conditions[1].ObservedGeneration--
			}
			checkPublication(t, r, hosts, false, false)
		})
	}
}

func checkPublication(t *testing.T, r *gatewayv1alpha1.MinecraftRoute, hosts []string, java, bedrock bool) {
	t.Helper()
	st := newStatusBuilder(withBedrock(), &observed{class: bedrockClass(), route: r}, time.Now())
	st.routable(hosts, 25565)
	st.bedrock(hosts, 19132)
	if meta.IsStatusConditionTrue(st.next.Conditions, v1alpha1.ServerConditionRoutable) != java || (len(st.next.Addresses) > 0) != java ||
		meta.IsStatusConditionTrue(st.next.Conditions, v1alpha1.ServerConditionBedrockPublished) != bedrock || (len(st.next.BedrockAddresses) > 0) != bedrock {
		t.Fatalf("want Java %t Bedrock %t, got %+v", java, bedrock, st.next)
	}
}

func TestDedicatedBedrockGateway(t *testing.T) {
	s := optest.Server()
	s.Spec.Software.Type = v1alpha1.SoftwareBedrock
	class := bedrockClass()
	hosts := []string{"birch.example.org", "custom.example.org"}
	r := Route(s, class, hosts, gatewayv1alpha1.ProxyProtocolV2, RouteOptions{State: RouteSleeping, WakeOnJoin: true, HoldTimeout: time.Minute})
	if len(r.Spec.ParentRefs) != 1 || ptr.Deref(r.Spec.ParentRefs[0].SectionName, "") != "bedrock" || r.Spec.BackendRef.Port != 19132 || r.Spec.BedrockPort == nil || *r.Spec.BedrockPort != 19132 ||
		r.Spec.ProxyProtocol != gatewayv1alpha1.ProxyProtocolNone || r.Spec.Unavailable.HoldTimeout != nil || !r.Spec.Unavailable.WakeOnJoin {
		t.Fatalf("native route: %+v", r.Spec)
	}
	svc := Service(s, class, nil, false)
	if !IsHeadless(svc) || !reflect.DeepEqual(svc.Spec.Ports, bedrockServicePorts()) {
		t.Fatalf("backend: %+v", svc.Spec)
	}
	if b := nativeBedrockPod(runtimev1.ServerConfig{}, class, svc); b.wait != "" || len(b.env) != 0 {
		t.Fatal("gateway must advertise its own address")
	}
	r.Status.Parents = []gatewayv1alpha1.RouteParentStatus{parentStatus("bedrock", true)}
	st := newStatusBuilder(s, &observed{class: class, route: r}, time.Now())
	st.routable(hosts, 19132)
	st.bedrock(hosts, 19132)
	if !meta.IsStatusConditionTrue(st.next.Conditions, v1alpha1.ServerConditionRoutable) || !meta.IsStatusConditionTrue(st.next.Conditions, v1alpha1.ServerConditionBedrockPublished) || len(st.next.BedrockAddresses) != 2 || !reflect.DeepEqual(st.next.Addresses, st.next.BedrockAddresses) {
		t.Fatalf("missing Bedrock endpoints: %+v", st.next)
	}
	r.Generation++
	st.bedrock(hosts, 19132)
	if len(st.next.BedrockAddresses) != 0 || meta.IsStatusConditionTrue(st.next.Conditions, v1alpha1.ServerConditionBedrockPublished) {
		t.Fatal("accepted stale publication")
	}
}

// Geyser authenticates through the server's own Floodgate, a plugin or a mod,
// and reads its key. A readiness probe on the sidecar would take Java players
// offline with it.
func TestPrivateGeyserKeyWithoutReadinessGate(t *testing.T) {
	for _, tt := range []struct {
		software runtimev1.SoftwareType
		addon    v1alpha1.Addon
		dir      string
	}{
		{runtimev1.SoftwarePaper, v1alpha1.Addon{Kind: v1alpha1.AddonPlugin, Name: "geysermc-floodgate"}, "plugins/floodgate"},
		{runtimev1.SoftwareFabric, v1alpha1.Addon{Kind: v1alpha1.AddonMod, Name: "mr-bWrNNfkb"}, "config/floodgate"},
	} {
		t.Run(string(tt.software), func(t *testing.T) {
			s := withBedrock()
			s.Spec.Addons = []v1alpha1.Addon{tt.addon}
			a := optest.Applied()
			a.Runtime.Type = tt.software
			a.Server.ProxyProtocol = runtimev1.ProxyProtocolV2
			settings := bedrockPodFor(s, bedrockClass(), nil).env
			sts := StatefulSet(s, StatefulSetInput{Applied: a, Replicas: 1, Hash: "pin", BedrockEnv: settings})
			side := sts.Spec.Template.Spec.Containers[1]
			env := envOf(side.Env)
			if side.ReadinessProbe != nil || len(side.Args) != 1 || side.Args[0] != "geyser" || env["GEYSER_JAVA_AUTH_TYPE"] != "floodgate" ||
				env["GEYSER_ADVANCED_JAVA_USE_HAPROXY_PROTOCOL"] != "true" || !sameEnv(templateBedrockEnv(sts), settings) {
				t.Fatalf("sidecar configuration drift: %+v", side)
			}
			if len(side.VolumeMounts) != 2 || !side.VolumeMounts[1].ReadOnly || side.VolumeMounts[1].SubPath != tt.dir || side.VolumeMounts[0].Name != "geyser-tmp" {
				t.Fatalf("unexpected translator mounts: %+v", side.VolumeMounts)
			}
		})
	}
}

func TestBedrockGatewaySleepWake(t *testing.T) {
	t.Parallel()
	c := scenario(t)
	c.Fixtures("nethernet", false)
	obj := metav1.ObjectMeta{Name: "nethernet"}
	optest.Edit(c, &v1alpha1.MinecraftServerClass{ObjectMeta: obj}, func(cl *v1alpha1.MinecraftServerClass) { cl.Spec.Exposure.Gateway.BedrockSectionName = "bedrock" })
	optest.Edit(c, &v1alpha1.MinecraftRuntimeCatalog{ObjectMeta: obj}, func(cat *v1alpha1.MinecraftRuntimeCatalog) {
		cat.Spec.Images = append(cat.Spec.Images, v1alpha1.RuntimeImage{Type: "Bedrock", Version: "1.26.71.1", Image: optest.PaperImage})
	})
	s := c.RunningServer("native", "nethernet", func(s *v1alpha1.MinecraftServer) {
		s.Spec.Software = v1alpha1.Software{Type: "Bedrock", Version: "1.26.71.1"}
		s.Spec.RunStrategy = "OnDemand"
	})
	optest.Edit(c, s, func(s *v1alpha1.MinecraftServer) { s.Spec.SleepRequest = "2026-12-19T00.00.00Z" })
	c.Settle()
	route := &gatewayv1alpha1.MinecraftRoute{Name: "native", Namespace: "games"}
	c.Read(route)
	if !route.Spec.Drain || len(route.Spec.ParentRefs) != 1 || route.Spec.BedrockPort == nil {
		t.Fatalf("drain: %+v", route.Spec)
	}
	parent := parentStatus("bedrock", true)
	for i := range parent.Conditions {
		parent.Conditions[i].ObservedGeneration = route.Generation
	}
	route.Status.Parents = []gatewayv1alpha1.RouteParentStatus{parent}
	if err := c.Status().Update(t.Context(), route); err != nil {
		t.Fatal(err)
	}
	c.Settle()
	c.StopPodWhenScaledDown("native")
	c.Settle()
	c.Read(route)
	if c.Server("native").Status.Phase != v1alpha1.ServerSleeping || !route.Spec.Unavailable.WakeOnJoin || route.Spec.Unavailable.HoldTimeout != nil {
		t.Fatalf("sleep: %+v", route.Spec)
	}
	route.Status.WakeRequests++
	if err := c.Status().Update(t.Context(), route); err != nil {
		t.Fatal(err)
	}
	c.Settle()
	if *c.StatefulSet("native").Spec.Replicas != 1 || c.Server("native").Status.Phase != v1alpha1.ServerProvisioning {
		t.Fatal("native join did not start provisioning")
	}
}

func TestSeparateBedrockGateway(t *testing.T) {
	class := optest.Class()
	ref := gwapiv1.ParentReference{Name: "mobile", Namespace: new(gwapiv1.Namespace("edge")), SectionName: new(gwapiv1.SectionName("java"))}
	class.Spec.Exposure.Gateway.BedrockParentRef = &ref
	srv := withBedrock()
	edge := &gwapiv1.Gateway{Namespace: "edge", Name: "mobile", Spec: gwapiv1.GatewaySpec{Listeners: []gwapiv1.Listener{{Name: "java", Port: 19135}}}}
	r := &Reconciler{Client: optest.Builder(Indexes, class, srv, edge).Build()}
	if got := r.serversOfGateway(t.Context(), edge); len(got) != 1 || got[0].Name != srv.Name {
		t.Fatalf("watch requests = %v", got)
	}
	java, bed, err := r.listenerPorts(t.Context(), class)
	if err != nil || java != 0 || bed != 19135 {
		t.Fatalf("listener ports = %d, %d, %v", java, bed, err)
	}
	hosts := []string{"play.example.com"}
	route := Route(srv, class, hosts, gatewayv1alpha1.ProxyProtocolNone, RouteOptions{Drain: true})
	if len(route.Spec.ParentRefs) != 2 || !matchesListener(route.Spec.ParentRefs[1], ref) {
		t.Fatal(route.Spec.ParentRefs)
	}
	route.Status.Parents = []gatewayv1alpha1.RouteParentStatus{parentStatus("java", true)}
	if programmed(route) {
		t.Fatal("Java alone acknowledged both parents")
	}
	mobile := parentStatus("java", true)
	mobile.ParentRef = ref
	route.Status.Parents = append(route.Status.Parents, mobile)
	if !programmed(route) {
		t.Fatal("both Gateway parents acknowledged the drain")
	}
	st := newStatusBuilder(srv, &observed{class: class, route: route}, time.Now())
	st.routable(hosts, java)
	st.bedrock(hosts, bed)
	if len(st.next.Addresses) != 0 || len(st.next.BedrockAddresses) != 1 || st.next.BedrockAddresses[0].Port != bed {
		t.Fatalf("addresses = %v / %v", st.next.Addresses, st.next.BedrockAddresses)
	}
	rules := NetworkPolicy(srv, class, optest.Network).Spec.Ingress
	if len(rules) != 4 || len(rules[0].Ports) != 1 || rules[0].Ports[0].Port.IntVal != 25565 ||
		rules[0].From[0].PodSelector.MatchLabels[gatewayNameLabel] != "minecraft" ||
		len(rules[1].Ports) != 2 || rules[1].From[0].PodSelector.MatchLabels[gatewayNameLabel] != "mobile" ||
		!reflect.DeepEqual(rules[1].From[0].NamespaceSelector, sandbox.NamespaceSelector("edge")) {
		t.Fatalf("cross-play ingress = %v", rules)
	}
	srv.Spec.Bedrock = nil
	srv.Spec.Software.Type = v1alpha1.SoftwareBedrock
	native := Route(srv, class, hosts, gatewayv1alpha1.ProxyProtocolNone, RouteOptions{})
	if len(native.Spec.ParentRefs) != 1 || !matchesListener(native.Spec.ParentRefs[0], ref) {
		t.Fatal(native.Spec.ParentRefs)
	}
	if in := NetworkPolicy(srv, class, optest.Network).Spec.Ingress; len(in) != 2 || !reflect.DeepEqual(in[0], rules[1]) {
		t.Fatalf("native ingress = %v", in)
	}
}

func TestSplitIdleRequiresBothGateways(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := scenario(t)
		c.Fixtures("split", false)
		optest.Edit(c, &v1alpha1.MinecraftServerClass{Name: "split"}, func(cl *v1alpha1.MinecraftServerClass) {
			cl.Spec.Exposure.Gateway.BedrockParentRef = &gwapiv1.ParentReference{Name: "mobile", Namespace: new(gwapiv1.Namespace("edge")), SectionName: new(gwapiv1.SectionName("bedrock"))}
		})
		c.RunningServer("cross", "split", func(s *v1alpha1.MinecraftServer) {
			s.Spec.Bedrock = &v1alpha1.Bedrock{}
			s.Spec.RunStrategy = v1alpha1.RunOnDemand
			s.Spec.IdleTimeout = &metav1.Duration{Duration: time.Hour}
		})
		time.Sleep(2 * time.Hour)
		route := &gatewayv1alpha1.MinecraftRoute{Name: "cross", Namespace: "games"}
		c.Read(route)
		route.Status.Activity = &gatewayv1alpha1.RouteActivity{ReportSequence: 1}
		if err := c.Status().Update(t.Context(), route); err != nil {
			t.Fatal(err)
		}
		c.Settle()
		c.Read(route)
		if len(route.Spec.ParentRefs) != 2 || route.Spec.Drain || *c.StatefulSet("cross").Spec.Replicas != 1 {
			t.Fatal("a single route-wide heartbeat cannot confirm idleness across Gateways")
		}
		report := func(java, mobile int64, drain bool) {
			t.Helper()
			a := &gatewayv1alpha1.RouteActivity{ReportSequence: max(java, mobile)}
			for i, seq := range []int64{java, mobile} {
				if seq == 0 {
					continue
				}
				key := gatewayKey(&route.Spec.ParentRefs[i])
				a.GatewayReports = append(a.GatewayReports, gatewayv1alpha1.GatewayReport{Namespace: key.Namespace, Name: key.Name, ReportSequence: seq})
			}
			route.Status.Activity = a
			if err := c.Status().Update(t.Context(), route); err != nil {
				t.Fatal(err)
			}
			c.Settle()
			c.Read(route)
			if route.Spec.Drain != drain {
				t.Fatalf("reports %v drain=%v, want %v", a, route.Spec.Drain, drain)
			}
		}
		report(2, 3, false)
		report(4, 3, false)
		time.Sleep(41 * time.Minute)
		report(4, 5, false) // Java is stale.
		report(6, 0, false) // The mobile report disappeared.
		report(6, 7, false)
		report(1, 8, false) // Java reset.
		report(9, 8, true)
	})
}

func TestManagedBedrockJoins(t *testing.T) {
	class := optest.Class()
	gw := class.Spec.Exposure.Gateway
	gw.BedrockSectionName = "bedrock"
	srv := withBedrock()
	render := func(opts RouteOptions) *gatewayv1alpha1.UnavailableResponse {
		return Route(srv, class, []string{"play.example.com"}, gatewayv1alpha1.ProxyProtocolNone, opts).Spec.Unavailable
	}
	sleep := RouteOptions{State: RouteSleeping, WakeOnJoin: true, Drain: true}
	if u := render(sleep); u.BedrockWakePolicy != "" || u.BedrockJoinWaitTimeout != nil {
		t.Fatal("default route overrode Gateway settings")
	}
	gw.BedrockWakePolicy = "OnJoin"
	gw.BedrockJoinWaitTimeout = &metav1.Duration{Duration: 8 * time.Second}
	for _, native := range []bool{false, true} {
		if native {
			srv.Spec.Bedrock = nil
			srv.Spec.Software.Type = v1alpha1.SoftwareBedrock
		}
		for _, opts := range []RouteOptions{sleep, {State: RouteProvisioning}, {State: RouteStarting}, {State: RouteUpdating}} {
			u := render(opts)
			if u.WakeOnJoin != opts.WakeOnJoin || u.BedrockWakePolicy != "OnJoin" || u.BedrockJoinWaitTimeout == nil || u.BedrockJoinWaitTimeout.Duration != 8*time.Second {
				t.Fatalf("native=%v state=%s response=%+v", native, opts.State, u)
			}
		}
		for _, state := range []RouteState{RouteStopped, RouteRestoring, RouteFailed} {
			if u := render(RouteOptions{State: state, Drain: true}); u.BedrockJoinWaitTimeout != nil || u.WakeOnJoin {
				t.Fatalf("native=%v kept join open on %s", native, state)
			}
		}
	}
	srv = optest.Server()
	if u := render(sleep); u.BedrockWakePolicy != "" || u.BedrockJoinWaitTimeout != nil {
		t.Fatal("Java-only route received Bedrock settings")
	}
}
