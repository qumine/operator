package server

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	gatewayv1alpha1 "github.com/qumine/operator/api/gateway/v1alpha1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
	runtimev1 "github.com/qumine/operator/api/runtime/v1"

	"github.com/qumine/operator/kube"
	"github.com/qumine/operator/resolve"
)

func (b *statusBuilder) routable(hostnames []string, port int32) {
	b.next.Addresses = nil
	set := func(status metav1.ConditionStatus, reason, msg string) {
		b.setCondition(v1alpha1.ServerConditionRoutable, status, reason, msg)
	}
	switch {
	case b.obs.svcNameTaken:
		set(metav1.ConditionFalse, v1alpha1.ServerReasonAddressPending, "the server has no Service: "+nameTaken(ServiceName(b.srv)))
		return
	case resolve.ServiceExposure(b.obs.class) != nil:
		b.serviceRoutable(set)
		return
	case resolve.Gateway(b.obs.class) == nil:
		set(metav1.ConditionFalse, v1alpha1.ServerReasonNotExposed, fmt.Sprintf(
			"the class does not expose servers; Pods in namespace %s reach it at %s.%s.svc:%d",
			b.srv.Namespace, ServiceName(b.srv), b.srv.Namespace, gamePort(b.srv)))
		return
	}
	if len(hostnames) == 0 {
		set(metav1.ConditionFalse, v1alpha1.ServerReasonNoHostnames, "the server has no hostnames")
		return
	}
	addresses, conflicts, failure := b.listenerAddresses(nativeBedrock(b.srv), port)
	b.next.Addresses = addresses
	if failure != nil {
		reason := v1alpha1.ServerReasonRouteNotAccepted
		if failure.Reason == gatewayv1alpha1.RouteReasonHostnameConflict {
			reason = v1alpha1.ServerReasonHostnameConflict
		}
		set(metav1.ConditionFalse, reason, cmp.Or(failure.Message, "waiting for the gateway to serve the route"))
		return
	}
	if len(conflicts) > 0 {
		set(metav1.ConditionFalse, v1alpha1.ServerReasonHostnameConflict, "another route already serves "+strings.Join(conflicts, ", "))
		return
	}
	set(metav1.ConditionTrue, reasonRoutable, "the gateway serves every hostname")
}

// bedrock reports a dedicated Bedrock server or the optional Bedrock
// listener for a Java server. The gateway listener port is 0 when unknown.
func (b *statusBuilder) bedrock(hostnames []string, port int32) {
	b.next.BedrockAddresses = nil
	if b.srv.Spec.Bedrock == nil && !nativeBedrock(b.srv) {
		meta.RemoveStatusCondition(&b.next.Conditions, v1alpha1.ServerConditionBedrockPublished)
		return
	}
	set := func(status metav1.ConditionStatus, reason, msg string) {
		b.setCondition(v1alpha1.ServerConditionBedrockPublished, status, reason, msg)
	}
	if b.obs.svcNameTaken {
		set(metav1.ConditionFalse, v1alpha1.ServerReasonNoAddress, "the server has no Service: "+nameTaken(ServiceName(b.srv)))
		return
	}
	if e := resolve.ServiceExposure(b.obs.class); e != nil {
		b.serviceBedrock(e, set)
		return
	}
	gw := resolve.Gateway(b.obs.class)
	switch {
	case gw == nil:
		set(metav1.ConditionFalse, v1alpha1.ServerReasonUnsupportedExposure, fmt.Sprintf(
			"the class does not expose servers; Pods in namespace %s reach Bedrock at %s.%s.svc:%d",
			b.srv.Namespace, ServiceName(b.srv), b.srv.Namespace, runtimev1.BedrockPort))
		return
	case gw.BedrockListener() == nil:
		set(metav1.ConditionFalse, v1alpha1.ServerReasonNoBedrockListener,
			"the class's gateway has no Bedrock listener (set bedrockSectionName or bedrockParentRef)")
		return
	case len(hostnames) == 0:
		set(metav1.ConditionFalse, v1alpha1.ServerReasonNoHostnames, "the server has no hostnames")
		return
	}
	addresses, conflicted, failure := b.listenerAddresses(true, port)
	b.next.BedrockAddresses = addresses
	if failure != nil {
		set(metav1.ConditionFalse, v1alpha1.ServerReasonNoBedrockListener, cmp.Or(failure.Message, "waiting for the gateway's Bedrock listener to serve the route"))
		return
	}
	if len(addresses) == 0 {
		set(metav1.ConditionFalse, v1alpha1.ServerReasonHostnameConflict, "no Bedrock hostname is available")
		return
	}
	msg := "Bedrock players join with the server's hostnames on the gateway"
	if len(conflicted) > 0 {
		msg += "; another route already serves " + strings.Join(conflicted, ", ")
	}
	set(metav1.ConditionTrue, reasonPublished, msg)
}

// serviceBedrock reports Bedrock on the class's own Service, without a
// gateway.
func (b *statusBuilder) serviceBedrock(e *v1alpha1.ExposureService, set func(metav1.ConditionStatus, string, string)) {
	if serviceType(e.Type) != corev1.ServiceTypeLoadBalancer {
		set(metav1.ConditionFalse, v1alpha1.ServerReasonUnsupportedExposure,
			"a NodePort Service gives TCP and UDP different node ports, which Bedrock clients cannot use; Bedrock needs a LoadBalancer Service or a gateway")
		return
	}
	native := nativeBedrock(b.srv)
	ips, found := loadBalancerIPs(b.obs.svc)
	switch {
	case !found && native:
		set(metav1.ConditionFalse, v1alpha1.ServerReasonNoAddress, "waiting for the load balancer's address")
		return
	case !found:
		set(metav1.ConditionFalse, v1alpha1.ServerReasonNoAddress, "waiting for the load balancer's address to advertise to Bedrock players before startup")
		return
	case len(ips) == 0 && !native:
		set(metav1.ConditionFalse, v1alpha1.ServerReasonNoAddress, "the load balancer has no IP address to advertise to Bedrock players, only a hostname")
		return
	case len(ips) == 0:
		var cfg runtimev1.ServerConfig
		if b.obs.applied != nil {
			cfg = b.obs.applied.Server
		}
		if wait := nativeBedrockPod(cfg, b.obs.class, b.obs.svc).wait; wait != "" {
			set(metav1.ConditionFalse, v1alpha1.ServerReasonNoAddress, wait)
			return
		}
	}
	for _, in := range b.obs.svc.Status.LoadBalancer.Ingress {
		addr := v1alpha1.ServerAddress{Hostname: cmp.Or(in.Hostname, in.IP), Port: runtimev1.BedrockPort}
		if addr.Hostname != "" && !slices.Contains(b.next.BedrockAddresses, addr) && len(b.next.BedrockAddresses) < maxBedrockAddresses {
			b.next.BedrockAddresses = append(b.next.BedrockAddresses, addr)
		}
	}
	set(metav1.ConditionTrue, reasonPublished, "Bedrock players join on the load balancer's address, port 19132")
}

func nameTaken(service string) string {
	return fmt.Sprintf("a Service named %s exists that does not belong to this server", service)
}

// ports sets PortsExposed and status.ports while spec.ports is set, and
// removes them otherwise. Ports with appProtocol http are never published:
// the operator's proxy reaches them.
func (b *statusBuilder) ports() {
	b.next.Ports = nil
	if len(b.srv.Spec.Ports) == 0 {
		meta.RemoveStatusCondition(&b.next.Conditions, v1alpha1.ServerConditionPortsExposed)
		return
	}
	set := func(status metav1.ConditionStatus, reason, msg string) {
		b.setCondition(v1alpha1.ServerConditionPortsExposed, status, reason, msg)
	}
	want := publishedPorts(b.srv)
	switch {
	case len(want) == 0:
		set(metav1.ConditionTrue, reasonExposed, "the ports have appProtocol http: the operator's proxy reaches them")
		return
	case !portsExposed(b.obs.class):
		set(metav1.ConditionFalse, v1alpha1.ServerReasonNotExposed, fmt.Sprintf(
			"the class does not publish extra ports; Pods in namespace %s reach them on the server's Pod", b.srv.Namespace))
		return
	}
	svc, name, taken := b.obs.portsSvc, PortsServiceName(b.srv), b.obs.portsNameTaken
	if resolve.ServiceExposure(b.obs.class) != nil {
		svc, name, taken = b.obs.svc, ServiceName(b.srv), b.obs.svcNameTaken
	}
	if taken {
		set(metav1.ConditionFalse, v1alpha1.ServerReasonAddressPending, "the ports are not published: "+nameTaken(name))
		return
	}
	if svc == nil || IsHeadless(svc) {
		set(metav1.ConditionFalse, v1alpha1.ServerReasonAddressPending, "creating the Service")
		return
	}
	nodePorts := svc.Spec.Type == corev1.ServiceTypeNodePort
	address := ""
	if !nodePorts {
		if address = loadBalancerAddress(svc); address == "" {
			set(metav1.ConditionFalse, v1alpha1.ServerReasonAddressPending, "waiting for the load balancer to assign an address")
			return
		}
	}
	var statuses []v1alpha1.PortStatus
	var changed []string
	for _, p := range want {
		i := slices.IndexFunc(svc.Spec.Ports, func(sp corev1.ServicePort) bool {
			return sp.Name == p.Name && sp.Port == p.Port && sp.Protocol == corev1.Protocol(p.Protocol)
		})
		if i < 0 {
			set(metav1.ConditionFalse, v1alpha1.ServerReasonAddressPending, "updating the Service")
			return
		}
		public := p.Port
		if nodePorts {
			if public = svc.Spec.Ports[i].NodePort; public == 0 {
				set(metav1.ConditionFalse, v1alpha1.ServerReasonAddressPending, "waiting for node ports")
				return
			}
			if public != p.Port {
				changed = append(changed, fmt.Sprintf("%s on %d", p.Name, public))
			}
		}
		statuses = append(statuses, v1alpha1.PortStatus{Name: p.Name, Protocol: p.Protocol, Address: address, Port: public})
	}
	b.next.Ports = statuses
	if len(changed) > 0 {
		set(metav1.ConditionFalse, v1alpha1.ServerReasonNodePortChanged,
			"the cluster gave node ports other than the ports' own numbers, which the server's software advertises: "+strings.Join(changed, ", "))
		return
	}
	if address == "" {
		set(metav1.ConditionTrue, reasonExposed, "every port is published with its own number on any node's address")
		return
	}
	set(metav1.ConditionTrue, reasonExposed, "every port is published with its own number on the load balancer's address")
}

func (b *statusBuilder) serviceRoutable(set func(metav1.ConditionStatus, string, string)) {
	svc := b.obs.svc
	if svc == nil || IsHeadless(svc) {
		set(metav1.ConditionFalse, v1alpha1.ServerReasonAddressPending, "creating the Service")
		return
	}
	if svc.Spec.Type == corev1.ServiceTypeNodePort {
		for _, p := range svc.Spec.Ports {
			if p.NodePort != 0 {
				set(metav1.ConditionTrue, reasonRoutable, fmt.Sprintf("players join on port %d of any node's address", p.NodePort))
				return
			}
		}
		set(metav1.ConditionFalse, v1alpha1.ServerReasonAddressPending, "waiting for a node port")
		return
	}
	for _, in := range svc.Status.LoadBalancer.Ingress {
		host := cmp.Or(in.Hostname, in.IP)
		if addr := (v1alpha1.ServerAddress{Hostname: host, Port: gamePort(b.srv)}); host != "" && !slices.Contains(b.next.Addresses, addr) {
			b.next.Addresses = append(b.next.Addresses, addr)
		}
	}
	if len(b.next.Addresses) == 0 {
		set(metav1.ConditionFalse, v1alpha1.ServerReasonAddressPending, "waiting for the load balancer to assign an address")
		return
	}
	set(metav1.ConditionTrue, reasonRoutable, "the load balancer has an address")
}

// loadBalancerAddress is the first address svc's load balancer reports, ""
// while it has none.
func loadBalancerAddress(svc *corev1.Service) string {
	for _, in := range svc.Status.LoadBalancer.Ingress {
		if address := cmp.Or(in.IP, in.Hostname); address != "" {
			return address
		}
	}
	return ""
}

// listenerPorts are the ports of the class's Java and Bedrock listeners,
// 0 when unknown. The Gateway API is optional, so a missing kind counts as
// no Gateway.
func (r *Reconciler) listenerPorts(ctx context.Context, class *v1alpha1.MinecraftServerClass) (java, bedrock int32, err error) {
	gw := resolve.Gateway(class)
	if gw == nil || r.gatewayProblem != "" {
		return 0, 0, nil
	}
	java, err = r.listenerPort(ctx, &gw.ParentRef)
	if err != nil {
		return 0, 0, err
	}
	bedrock, err = r.listenerPort(ctx, gw.BedrockListener())
	return java, bedrock, err
}

func gatewayKey(ref *gwapiv1.ParentReference) types.NamespacedName {
	if ref == nil || ref.Namespace == nil {
		return types.NamespacedName{}
	}
	return types.NamespacedName{Namespace: string(*ref.Namespace), Name: string(ref.Name)}
}

func (r *Reconciler) listenerPort(ctx context.Context, ref *gwapiv1.ParentReference) (int32, error) {
	if ref == nil || ref.Namespace == nil || ref.SectionName == nil {
		return 0, nil
	}
	obj := &gwapiv1.Gateway{}
	found, err := kube.Get(ctx, r.Client, gatewayKey(ref), obj)
	if meta.IsNoMatchError(err) {
		return 0, nil
	}
	if err != nil || !found {
		return 0, err
	}
	return listenerPortOf(obj, string(*ref.SectionName)), nil
}

func matchesListener(ref, want gwapiv1.ParentReference) bool {
	return ref.Name == want.Name && ptr.Equal(ref.Namespace, want.Namespace) && ptr.Equal(ref.SectionName, want.SectionName) &&
		ptr.Deref(ref.Group, "gateway.networking.k8s.io") == "gateway.networking.k8s.io" && ptr.Deref(ref.Kind, "Gateway") == "Gateway" && ref.Port == nil
}

func (b *statusBuilder) listenerAddresses(bedrock bool, port int32) ([]v1alpha1.ServerAddress, []string, *metav1.Condition) {
	gw := resolve.Gateway(b.obs.class)
	ref := gw.ParentRef
	protocol := gatewayv1alpha1.RouteConditionJavaBackendAvailable
	if bedrock {
		listener := gw.BedrockListener()
		if listener == nil {
			return nil, nil, &metav1.Condition{}
		}
		ref = *listener
		protocol = gatewayv1alpha1.RouteConditionBedrockBackendAvailable
	}
	route := b.obs.route
	if route == nil || port == 0 || len(route.Spec.Hostnames) == 0 || !slices.ContainsFunc(route.Spec.ParentRefs, func(r gwapiv1.ParentReference) bool { return matchesListener(r, ref) }) {
		return nil, nil, &metav1.Condition{}
	}
	for _, p := range route.Status.Parents {
		if string(p.ControllerName) != gatewayv1alpha1.ControllerName || !matchesListener(p.ParentRef, ref) {
			continue
		}
		if failure := listenerFailure(p.Conditions, route.Generation, protocol); failure != nil {
			return nil, nil, failure
		}
		var addresses []v1alpha1.ServerAddress
		var conflicts []string
		for _, h := range route.Spec.Hostnames {
			if slices.Contains(p.ConflictedHostnames, h) {
				conflicts = append(conflicts, string(h))
				continue
			}
			addresses = append(addresses, v1alpha1.ServerAddress{Hostname: string(h), Port: port})
		}
		return addresses, conflicts, nil
	}
	return nil, nil, &metav1.Condition{}
}

// listenerFailure returns the rejecting condition, an empty condition
// while evidence is pending, or nil when the listener can publish.
func listenerFailure(conditions []metav1.Condition, generation int64, protocol string) *metav1.Condition {
	for _, typ := range []string{string(gwapiv1.RouteConditionAccepted), gatewayv1alpha1.RouteConditionProgrammed, string(gwapiv1.RouteConditionResolvedRefs)} {
		c := meta.FindStatusCondition(conditions, typ)
		if c == nil || c.ObservedGeneration != generation {
			return &metav1.Condition{}
		}
		if c.Status == metav1.ConditionTrue {
			continue
		}
		// ResolvedRefs covers every port. Gateway v0.2 and later can prove this
		// protocol resolved even when another port failed. Drained masks
		// reference errors and older gateways only report the aggregate.
		if typ == string(gwapiv1.RouteConditionResolvedRefs) && c.Status == metav1.ConditionFalse {
			backend := meta.FindStatusCondition(conditions, protocol)
			if backend != nil && backend.ObservedGeneration == generation &&
				(backend.Status == metav1.ConditionTrue && backend.Reason == "Ready" || backend.Status == metav1.ConditionFalse && backend.Reason == "NoReadyEndpoints") {
				continue
			}
		}
		return c
	}
	return nil
}

func listenerPortOf(gw *gwapiv1.Gateway, section string) int32 {
	for _, l := range gw.Spec.Listeners {
		if string(l.Name) == section {
			return l.Port
		}
	}
	return 0
}
