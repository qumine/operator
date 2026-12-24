package server

import (
	"cmp"
	"maps"
	"slices"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
	runtimev1 "github.com/qumine/operator/api/runtime/v1"

	"github.com/qumine/operator/resolve"
	"github.com/qumine/operator/workload"
)

// Names of the Bedrock ports: signaling over TCP and NetherNet media over
// UDP share runtimev1.BedrockPort.
const (
	bedrockPortName    = "bedrock"
	bedrockRTCPortName = "bedrock-rtc"
	javaPortName       = "minecraft"
)

// The cluster's default node port range. A NodePort Service uses a port's
// own number as its node port inside it; elsewhere the cluster allocates one.
const (
	nodePortMin = 30000
	nodePortMax = 32767
)

func PortsServiceName(srv *v1alpha1.MinecraftServer) string { return srv.Name + "-ports" }

// publishedPorts are the spec.ports exposure publishes: every port but those
// with appProtocol http, which only the operator's proxy reaches.
func publishedPorts(srv *v1alpha1.MinecraftServer) []v1alpha1.ServerPort {
	var out []v1alpha1.ServerPort
	for _, p := range srv.Spec.Ports {
		if p.AppProtocol == "" {
			out = append(out, p)
		}
	}
	return out
}

// portsExposure is the class's exposure.ports when it applies: with gateway
// exposure only, since Service exposure adds the ports to the server's own
// Service.
func portsExposure(class *v1alpha1.MinecraftServerClass) *v1alpha1.ExposurePorts {
	if resolve.Gateway(class) == nil {
		return nil
	}
	return class.Spec.Exposure.Ports
}

func portsExposed(class *v1alpha1.MinecraftServerClass) bool {
	return resolve.ServiceExposure(class) != nil || portsExposure(class) != nil
}

// PortsService publishes srv's ports beside a gateway; nil when the server
// needs none (no published ports, or the class does not publish them).
// live is the Service as it is, nil when there is none: node ports it holds
// are kept (see servicePorts).
func PortsService(srv *v1alpha1.MinecraftServer, class *v1alpha1.MinecraftServerClass, live *corev1.Service, keepOnly bool) *corev1.Service {
	e := portsExposure(class)
	ports := publishedPorts(srv)
	if e == nil || len(ports) == 0 {
		return nil
	}
	typ := serviceType(e.Type)
	svc := &corev1.Service{
		APIVersion: "v1", Kind: "Service",
		ObjectMeta: workload.ObjectMeta(srv, PortsServiceName(srv), "ports", true),
		Spec: corev1.ServiceSpec{
			Type:     typ,
			Selector: workload.Selector(srv),
			Ports:    servicePorts(ports, typ, live, keepOnly),
		},
	}
	svc.Annotations = maps.Clone(e.Annotations)
	return svc
}

// servicePorts are ports on a Service of type typ. A NodePort Service asks
// for each port's own number as its node port, inside the default range; a
// node port live already holds for the same port is kept, so one the
// cluster allocated (the number was taken, or outside a custom range) stays
// stable. keepOnly asks for no new node port: after the API server refused
// one.
func servicePorts(ports []v1alpha1.ServerPort, typ corev1.ServiceType, live *corev1.Service, keepOnly bool) []corev1.ServicePort {
	out := make([]corev1.ServicePort, 0, len(ports))
	for _, p := range ports {
		sp := corev1.ServicePort{Name: p.Name, Protocol: corev1.Protocol(p.Protocol), Port: p.Port, TargetPort: intstr.FromInt32(p.Port)}
		if typ == corev1.ServiceTypeNodePort {
			sp.NodePort = liveNodePort(live, sp)
			if sp.NodePort == 0 && !keepOnly && p.Port >= nodePortMin && p.Port <= nodePortMax {
				sp.NodePort = p.Port
			}
		}
		out = append(out, sp)
	}
	return out
}

func liveNodePort(live *corev1.Service, want corev1.ServicePort) int32 {
	if live == nil || live.Spec.Type != corev1.ServiceTypeNodePort {
		return 0
	}
	for _, p := range live.Spec.Ports {
		if p.Name == want.Name && p.Protocol == want.Protocol && p.Port == want.Port {
			return p.NodePort
		}
	}
	return 0
}

// bedrockServicePorts publish runtimev1.BedrockPort on the server's
// Service: headless (the gateway's backend, or in-namespace without
// exposure) or a LoadBalancer. A NodePort Service would hand out different
// numbers for TCP and UDP, which Bedrock clients cannot use.
func bedrockServicePorts() []corev1.ServicePort {
	return []corev1.ServicePort{
		{Name: bedrockPortName, Port: runtimev1.BedrockPort, TargetPort: intstr.FromInt32(runtimev1.BedrockPort), Protocol: corev1.ProtocolTCP},
		{Name: bedrockRTCPortName, Port: runtimev1.BedrockPort, TargetPort: intstr.FromInt32(runtimev1.BedrockPort), Protocol: corev1.ProtocolUDP},
	}
}

// Geyser's settings, as environment overrides of its config keys, that one
// place writes and another looks for.
const (
	envGeyserAuthType = "GEYSER_JAVA_AUTH_TYPE"
	envGeyserHAProxy  = "GEYSER_ADVANCED_JAVA_USE_HAPROXY_PROTOCOL"
)

// bedrockPod is the networking configuration for BDS, Pumpkin or Geyser.
type bedrockPod struct {
	// env is nil when the game does not need address overrides.
	env []corev1.EnvVar
	// wait explains which public address the server needs to start.
	wait string
}

// Native Bedrock advertises one IP. A provider that assigns a hostname
// only needs an explicit server-public-ip. Never resolve a rotating DNS
// record into an address to bake into a Pod template.
func nativeBedrockPod(cfg runtimev1.ServerConfig, class *v1alpha1.MinecraftServerClass, svc *corev1.Service) bedrockPod {
	e := resolve.ServiceExposure(class)
	if e == nil || serviceType(e.Type) != corev1.ServiceTypeLoadBalancer || slices.ContainsFunc(cfg.Properties, func(p runtimev1.Property) bool { return p.Name == "server-public-ip" && p.Value != "" }) {
		return bedrockPod{}
	}
	ips, found := loadBalancerIPs(svc)
	if !found {
		return bedrockPod{wait: "waiting for a load balancer address to advertise to Bedrock players"}
	}
	if len(ips) == 0 {
		return bedrockPod{wait: "the load balancer reports only a hostname. Set server-public-ip to the reachable Bedrock IP in spec.properties"}
	}
	return bedrockPod{env: []corev1.EnvVar{{Name: runtimev1.EnvBedrockPublicIP, Value: ips[0]}}}
}

// pumpkinBedrockPod gives Pumpkin's own listener the load balancer's address.
// Behind a gateway it needs none: the gateway puts its own into the answer.
func pumpkinBedrockPod(bedrock bool, class *v1alpha1.MinecraftServerClass, svc *corev1.Service) bedrockPod {
	e := resolve.ServiceExposure(class)
	if !bedrock || e == nil || serviceType(e.Type) != corev1.ServiceTypeLoadBalancer {
		return bedrockPod{}
	}
	ips, found := loadBalancerIPs(svc)
	if !found {
		return bedrockPod{wait: "waiting for the load balancer's address, which Pumpkin advertises to Bedrock players"}
	}
	if len(ips) == 0 {
		return bedrockPod{} // Java players can join; BedrockPublished says why Bedrock can't
	}
	return bedrockPod{env: []corev1.EnvVar{{Name: runtimev1.EnvBedrockPublicIP, Value: ips[0]}}}
}

// bedrockPodFor is Geyser's environment for srv: its port, built-in
// signaling (never Mojang's NXS service, which registers with an outside
// service) and no STUN discovery. Behind a gateway Geyser trusts the
// forwarded client address, safe only because the NetworkPolicy admits the
// Bedrock port from the gateway's Pods alone, and leaves the advertised
// candidates to the gateway, which rewrites them. Behind a LoadBalancer
// Service it advertises the load balancer's IP address.
func bedrockPodFor(srv *v1alpha1.MinecraftServer, class *v1alpha1.MinecraftServerClass, svc *corev1.Service) bedrockPod {
	if srv.Spec.Software.Type == v1alpha1.SoftwarePumpkin {
		return pumpkinBedrockPod(srv.Spec.Bedrock != nil, class, svc)
	}
	if srv.Spec.Bedrock == nil {
		return bedrockPod{}
	}
	env := []corev1.EnvVar{
		{Name: "GEYSER_BEDROCK_PORT", Value: strconv.Itoa(runtimev1.BedrockPort)},
		{Name: "GEYSER_BEDROCK_SIGNALING_MODE", Value: "builtin"},
		{Name: "GEYSER_BEDROCK_SIGNALING_STUN_DISCOVERY", Value: "false"},
	}
	if pin := srv.Spec.Bedrock; pin.GeyserURL != "" || pin.GeyserChecksum != "" {
		env = append(env, corev1.EnvVar{Name: "QUMINE_GEYSER_URL", Value: pin.GeyserURL}, corev1.EnvVar{Name: "QUMINE_GEYSER_CHECKSUM", Value: pin.GeyserChecksum})
	}
	if managedFloodgate(srv.Spec.Addons) {
		env = append(env, corev1.EnvVar{Name: envGeyserAuthType, Value: "floodgate"})
	} else {
		env = append(env, corev1.EnvVar{Name: envGeyserAuthType, Value: "online"})
	}
	env = append(env, corev1.EnvVar{Name: "GEYSER_JAVA_ADDRESS", Value: "127.0.0.1"}, corev1.EnvVar{Name: "GEYSER_JAVA_PORT", Value: "25565"})
	switch e := resolve.ServiceExposure(class); {
	case resolve.Gateway(class) != nil:
		env = append(env, corev1.EnvVar{Name: "GEYSER_ADVANCED_BEDROCK_SIGNALING_TRUSTED_PROXIES", Value: "0.0.0.0/0,::/0"},
			corev1.EnvVar{Name: "GEYSER_ADVANCED_BEDROCK_PREFER_SIGNALING_PROXY_ADDRESS", Value: "true"})
	case e != nil && serviceType(e.Type) == corev1.ServiceTypeLoadBalancer:
		ips, found := loadBalancerIPs(svc)
		if !found {
			return bedrockPod{env: env, wait: "waiting for the load balancer's address, which Geyser advertises to Bedrock players"}
		}
		if len(ips) > 0 {
			env = append(env, corev1.EnvVar{Name: "GEYSER_BEDROCK_SIGNALING_ADVERTISE_ADDRESSES", Value: ips[0]})
		}
	}
	return bedrockPod{env: env}
}

// templateBedrockPod is what the Pod of tmpl needs to serve Bedrock players.
func templateBedrockPod(srv *v1alpha1.MinecraftServer, obs *observed, plan *updatePlan, tmpl appliedTemplate) bedrockPod {
	if tmpl.applied == nil {
		return bedrockPodFor(srv, obs.class, obs.svc)
	}
	if tmpl.applied.Runtime.Type == runtimev1.SoftwareBedrock {
		return nativeBedrockPod(tmpl.applied.Server, obs.class, obs.svc)
	}
	if tmpl.applied.Runtime.Type == runtimev1.SoftwarePumpkin {
		return pumpkinBedrockPod(tmpl.applied.Server.Bedrock, obs.class, obs.svc)
	}
	if srv.Spec.Bedrock != nil && (slices.ContainsFunc(tmpl.applied.Server.Addons, resolve.IsLegacyGeyser) || !plan.full && !plan.same) {
		// The translator, its backend and its authentication settings must
		// roll together, even if a content check or backup delays the update.
		return bedrockPod{env: templateBedrockEnv(obs.sts)}
	}
	return bedrockPodFor(srv, obs.class, obs.svc)
}

func serviceType(typ corev1.ServiceType) corev1.ServiceType {
	return cmp.Or(typ, corev1.ServiceTypeLoadBalancer)
}

// loadBalancerIPs are the IP addresses of svc's load balancer; found reports
// whether it has an address at all, IP or hostname.
func loadBalancerIPs(svc *corev1.Service) (ips []string, found bool) {
	if svc == nil || IsHeadless(svc) {
		return nil, false
	}
	for _, in := range svc.Status.LoadBalancer.Ingress {
		if in.IP != "" {
			ips = append(ips, in.IP)
		}
		found = found || in.IP != "" || in.Hostname != ""
	}
	return ips, found
}

func templateBedrockEnv(sts *appsv1.StatefulSet) []corev1.EnvVar {
	if sts == nil {
		return nil
	}
	var env []corev1.EnvVar
	for _, c := range sts.Spec.Template.Spec.Containers {
		for _, e := range c.Env {
			// Part of the applied Java configuration.
			if e.Name == envGeyserHAProxy {
				continue
			}
			if e.Name == runtimev1.EnvBedrockPublicIP || c.Name == "geyser" && (strings.HasPrefix(e.Name, "GEYSER_") || strings.HasPrefix(e.Name, "QUMINE_GEYSER_")) {
				env = append(env, e)
			}
		}
	}
	return env
}

func sameEnv(a, b []corev1.EnvVar) bool {
	return slices.EqualFunc(a, b, func(x, y corev1.EnvVar) bool {
		return x.Name == y.Name && x.Value == y.Value && x.ValueFrom == nil && y.ValueFrom == nil
	})
}
