package server

import (
	"cmp"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	gatewayv1alpha1 "github.com/qumine/operator/api/gateway/v1alpha1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
	runtimev1 "github.com/qumine/operator/api/runtime/v1"

	"github.com/qumine/operator/resolve"
	"github.com/qumine/operator/workload"
)

type RouteState string

const (
	RouteStarting RouteState = "Starting"
	RouteSleeping RouteState = "Sleeping"
	RouteStopped  RouteState = "Stopped"
)

var (
	defaultStarting = v1alpha1.StateMessage{MOTD: "Starting - try again in a moment", DisconnectMessage: "The server is starting. Try again in a moment."}
	defaultSleeping = v1alpha1.StateMessage{MOTD: "Sleeping - join to wake it up", DisconnectMessage: "The server is starting. Try again in about a minute."}
	defaultStopped  = v1alpha1.StateMessage{MOTD: "Offline", DisconnectMessage: "This server is offline."}
)

type RouteOptions struct {
	State RouteState
	// HoldTimeout applies only while the server starts or sleeps, never
	// while it is stopped.
	HoldTimeout      time.Duration
	Drain            bool
	WakeOnJoin       bool
	ActivityInterval *metav1.Duration
	// ResourceVersion, when set, makes the apply fail if the route changed.
	ResourceVersion string
}

// Route needs a class with gateway exposure. A server with spec.bedrock
// attaches to the class's Bedrock listener too, with a second parentRef, and
// names its Bedrock Service port. A dedicated Bedrock server attaches
// only to the Bedrock listener. Its signaling port is the primary port.
func Route(srv *v1alpha1.MinecraftServer, class *v1alpha1.MinecraftServerClass, hostnames []string,
	proxy gatewayv1alpha1.ProxyProtocol, opts RouteOptions) *gatewayv1alpha1.MinecraftRoute {
	hs := make([]gwapiv1.Hostname, 0, len(hostnames))
	for _, h := range hostnames {
		hs = append(hs, gwapiv1.Hostname(h))
	}
	m := workload.ObjectMeta(srv, RouteName(srv), "route", true)
	m.ResourceVersion = opts.ResourceVersion
	gw := resolve.Gateway(class)
	parents := []gwapiv1.ParentReference{gw.ParentRef}
	var bedrockPort *int32
	port := gamePort(srv)
	if nativeBedrock(srv) {
		parents[0].SectionName = new(gw.BedrockSectionName)
		bedrockPort = &port
		proxy = gatewayv1alpha1.ProxyProtocolNone
		opts.HoldTimeout = 0
	} else if srv.Spec.Bedrock != nil && gw.BedrockSectionName != "" {
		ref := *gw.ParentRef.DeepCopy()
		ref.SectionName = new(gw.BedrockSectionName)
		parents = append(parents, ref)
		bedrockPort = new(int32(runtimev1.BedrockPort))
	}
	var voice int32
	if srv.Spec.VoiceChat && !nativeBedrock(srv) {
		voice = voiceBridgePort
		// An unsectioned parent already selects every listener.
		if gw.ParentRef.SectionName != nil && *gw.ParentRef.SectionName != "voice" {
			ref := *gw.ParentRef.DeepCopy()
			ref.SectionName = new(gwapiv1.SectionName("voice"))
			parents = append(parents, ref)
		}
	}
	return &gatewayv1alpha1.MinecraftRoute{
		APIVersion: gatewayv1alpha1.SchemeGroupVersion.String(), Kind: "MinecraftRoute",
		ObjectMeta: m,
		Spec: gatewayv1alpha1.MinecraftRouteSpec{
			ParentRefs:             parents,
			VoiceChatPort:          voice,
			BedrockPort:            bedrockPort,
			Hostnames:              hs,
			BackendRef:             gatewayv1alpha1.BackendRef{Name: ServiceName(srv), Port: port},
			ProxyProtocol:          proxy,
			Unavailable:            unavailable(srv, class, opts, bedrockPort != nil),
			Drain:                  opts.Drain,
			ActivityReportInterval: opts.ActivityInterval,
		},
	}
}

// StoppedRoute is route with the stopped response. It keeps the route's
// references and proxy protocol, so it needs no class.
func StoppedRoute(srv *v1alpha1.MinecraftServer, class *v1alpha1.MinecraftServerClass, route *gatewayv1alpha1.MinecraftRoute) *gatewayv1alpha1.MinecraftRoute {
	m := workload.ObjectMeta(srv, RouteName(srv), "route", true)
	m.ResourceVersion = route.ResourceVersion
	spec := *route.Spec.DeepCopy()
	spec.Unavailable = unavailable(srv, class, RouteOptions{State: RouteStopped}, spec.BedrockPort != nil)
	spec.Drain, spec.ActivityReportInterval = true, nil
	return &gatewayv1alpha1.MinecraftRoute{
		APIVersion: gatewayv1alpha1.SchemeGroupVersion.String(), Kind: "MinecraftRoute",
		ObjectMeta: m,
		Spec:       spec,
	}
}

func unavailable(srv *v1alpha1.MinecraftServer, class *v1alpha1.MinecraftServerClass, opts RouteOptions, bedrock bool) *gatewayv1alpha1.UnavailableResponse {
	msg := message(srv, class, opts.State)
	u := &gatewayv1alpha1.UnavailableResponse{
		MOTD:              gatewayv1alpha1.MOTD(msg.MOTD),
		DisconnectMessage: gatewayv1alpha1.Message(msg.DisconnectMessage),
		WakeOnJoin:        opts.WakeOnJoin,
		HoldTimeout:       routeHoldTimeout(opts),
	}
	var defaults *v1alpha1.ServerList
	if class != nil {
		defaults = class.Spec.ServerList
	}
	for _, list := range []*v1alpha1.ServerList{defaults, srv.Spec.ServerList} {
		if list == nil {
			continue
		}
		if !nativeBedrock(srv) {
			u.JavaIcon = cmp.Or(list.JavaIcon, u.JavaIcon)
			if list.JavaMaxPlayers != nil {
				u.JavaMaxPlayers = *list.JavaMaxPlayers
			}
		}
		if bedrock && list.BedrockVersion != "" {
			u.BedrockVersion, u.BedrockProtocol = list.BedrockVersion, list.BedrockProtocol
		}
	}
	return u
}

func routeHoldTimeout(opts RouteOptions) *metav1.Duration {
	if opts.State == RouteStopped || opts.HoldTimeout <= 0 {
		return nil
	}
	return &metav1.Duration{Duration: opts.HoldTimeout}
}

func message(srv *v1alpha1.MinecraftServer, class *v1alpha1.MinecraftServerClass, state RouteState) v1alpha1.StateMessage {
	var msgs v1alpha1.ClassMessages
	if class != nil && class.Spec.Messages != nil {
		msgs = *class.Spec.Messages
	}
	def, set := defaultStarting, msgs.Starting
	switch state {
	case RouteSleeping:
		def, set = defaultSleeping, msgs.Sleeping
	case RouteStopped:
		def, set = defaultStopped, cmp.Or(srv.Spec.StoppedMessage, msgs.Stopped)
	}
	if set == nil {
		return def
	}
	return v1alpha1.StateMessage{MOTD: cmp.Or(set.MOTD, def.MOTD), DisconnectMessage: cmp.Or(set.DisconnectMessage, def.DisconnectMessage)}
}
