package server

import (
	"cmp"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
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
	RouteProvisioning RouteState = "Provisioning"
	RouteUpdating     RouteState = "Updating"
	RouteRestoring    RouteState = "Restoring"
	RouteFailed       RouteState = "Failed"
	RouteStarting     RouteState = "Starting"
	RouteSleeping     RouteState = "Sleeping"
	RouteStopped      RouteState = "Stopped"
)

var (
	defaultProvisioning = v1alpha1.StateMessage{MOTD: "Preparing the server", DisconnectMessage: "The server is being prepared. Try again in a few minutes."}
	defaultUpdating     = v1alpha1.StateMessage{MOTD: "Updating the server", DisconnectMessage: "The server is updating. Try again in a few minutes."}
	defaultRestoring    = v1alpha1.StateMessage{MOTD: "Restoring the world", DisconnectMessage: "The world is being restored. Try again later."}
	defaultFailed       = v1alpha1.StateMessage{MOTD: "Server failed to start", DisconnectMessage: "The server could not start. Try again later or contact the server owner."}
	defaultStarting     = v1alpha1.StateMessage{MOTD: "Starting - try again in a moment", DisconnectMessage: "The server is starting. Try again in a moment."}
	defaultSleeping     = v1alpha1.StateMessage{MOTD: "Sleeping - join to wake it up", DisconnectMessage: "The server is starting. Try again in about a minute."}
	defaultAsleep       = v1alpha1.StateMessage{MOTD: "Sleeping", DisconnectMessage: "This server is asleep, and joining does not wake it. Ask its owner to start it."}
	defaultStopped      = v1alpha1.StateMessage{MOTD: "Offline", DisconnectMessage: "This server is offline."}
)

type RouteOptions struct {
	State RouteState
	// HoldTimeout applies to sleep and startup, including updates.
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
// only to the Bedrock listener, which the class must have. Its signaling port
// is the primary port.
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
	bedrock := gw.BedrockListener()
	if nativeBedrock(srv) {
		parents[0] = *bedrock
		bedrockPort = &port
		proxy = gatewayv1alpha1.ProxyProtocolNone
		opts.HoldTimeout = 0
	} else if srv.Spec.Bedrock != nil && bedrock != nil {
		parents = append(parents, *bedrock)
		bedrockPort = new(int32(runtimev1.BedrockPort))
	}
	var voice int32
	if srv.Spec.VoiceChat && !nativeBedrock(srv) {
		voice = voiceBridgePort
		// An unsectioned parent already selects every listener.
		ref := gw.ParentRef
		ref.SectionName = new(voiceSection(gw))
		if gw.ParentRef.SectionName != nil && !slices.ContainsFunc(parents, func(p gwapiv1.ParentReference) bool { return matchesListener(p, ref) }) {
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

func voiceSection(gw *v1alpha1.ExposureGateway) gwapiv1.SectionName {
	return cmp.Or(gw.VoiceSectionName, "voice")
}

// drainedRoute is route with state's response. It keeps the route's
// references and proxy protocol, so class can be nil.
func drainedRoute(srv *v1alpha1.MinecraftServer, class *v1alpha1.MinecraftServerClass, route *gatewayv1alpha1.MinecraftRoute, state RouteState) *gatewayv1alpha1.MinecraftRoute {
	m := workload.ObjectMeta(srv, RouteName(srv), "route", true)
	m.ResourceVersion = route.ResourceVersion
	spec := *route.Spec.DeepCopy()
	spec.Unavailable = unavailable(srv, class, RouteOptions{State: state}, spec.BedrockPort != nil)
	spec.Drain, spec.ActivityReportInterval = true, nil
	return &gatewayv1alpha1.MinecraftRoute{
		APIVersion: gatewayv1alpha1.SchemeGroupVersion.String(), Kind: "MinecraftRoute",
		ObjectMeta: m,
		Spec:       spec,
	}
}

func unavailable(srv *v1alpha1.MinecraftServer, class *v1alpha1.MinecraftServerClass, opts RouteOptions, bedrock bool) *gatewayv1alpha1.UnavailableResponse {
	msg := message(srv, class, opts)
	u := &gatewayv1alpha1.UnavailableResponse{
		MOTD:              gatewayv1alpha1.MOTD(msg.MOTD),
		DisconnectMessage: gatewayv1alpha1.Message(msg.DisconnectMessage),
		WakeOnJoin:        opts.WakeOnJoin,
		HoldTimeout:       routeHoldTimeout(opts),
	}
	if gw := resolve.Gateway(class); bedrock && gw != nil && acceptsJoins(opts) {
		u.BedrockWakePolicy = gw.BedrockWakePolicy
		u.BedrockJoinWaitTimeout = gw.BedrockJoinWaitTimeout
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

func acceptsJoins(opts RouteOptions) bool {
	return opts.State != RouteStopped && opts.State != RouteFailed && opts.State != RouteRestoring &&
		(opts.State != RouteSleeping || opts.WakeOnJoin)
}

func routeHoldTimeout(opts RouteOptions) *metav1.Duration {
	if !acceptsJoins(opts) || opts.HoldTimeout <= 0 {
		return nil
	}
	return &metav1.Duration{Duration: opts.HoldTimeout}
}

func message(srv *v1alpha1.MinecraftServer, class *v1alpha1.MinecraftServerClass, opts RouteOptions) v1alpha1.StateMessage {
	state := opts.State
	var defaults *v1alpha1.ClassMessages
	if class != nil {
		defaults = class.Spec.Messages
	}
	msg, set := stateText(defaults, state)
	if state == RouteSleeping && !opts.WakeOnJoin {
		msg = defaultAsleep
	}
	if state == RouteStopped && srv.Spec.StoppedMessage != nil {
		// The legacy field replaces the whole class message.
		set = srv.Spec.StoppedMessage
	}
	_, override := stateText(srv.Spec.Messages, state)
	for _, layer := range []*v1alpha1.StateMessage{set, override} {
		if layer != nil {
			msg.MOTD = cmp.Or(layer.MOTD, msg.MOTD)
			msg.DisconnectMessage = cmp.Or(layer.DisconnectMessage, msg.DisconnectMessage)
		}
	}
	return msg
}

func stateText(m *v1alpha1.ClassMessages, state RouteState) (v1alpha1.StateMessage, *v1alpha1.StateMessage) {
	if m == nil {
		m = &v1alpha1.ClassMessages{}
	}
	switch state {
	case RouteProvisioning:
		return defaultProvisioning, m.Provisioning
	case RouteUpdating:
		return defaultUpdating, m.Updating
	case RouteRestoring:
		return defaultRestoring, m.Restoring
	case RouteFailed:
		return defaultFailed, m.Failed
	case RouteSleeping:
		return defaultSleeping, m.Sleeping
	case RouteStopped:
		return defaultStopped, m.Stopped
	default:
		return defaultStarting, m.Starting
	}
}

// startupState only refines the unavailable response for an awake route.
// Ignore exits from an old template and previous attempts once a retry runs.
func startupState(obs *observed, tmpl appliedTemplate, plan updatePlan) RouteState {
	pod := obs.pod
	if obs.sts != nil && tmpl.hash != obs.appliedHash ||
		pod != nil && (pod.Annotations[AnnotationConfigHash] != "" && pod.Annotations[AnnotationConfigHash] != tmpl.hash ||
			pod.Annotations[AnnotationRestartRequest] != tmpl.token) {
		return RouteUpdating
	}
	if pod != nil && pod.DeletionTimestamp == nil && !workload.Ready(pod) {
		if pod.Status.Phase == corev1.PodFailed || startupFailed(workload.ServerContainer(pod)) {
			return RouteFailed
		}
	}
	if plan.backupGate == gateRunning || plan.checkReason == v1alpha1.ServerReasonCheckingContent {
		return RouteUpdating
	}
	if obs.sts != nil && obs.sts.Status.CurrentRevision != "" && obs.sts.Status.UpdateRevision != "" &&
		obs.sts.Status.CurrentRevision != obs.sts.Status.UpdateRevision {
		return RouteUpdating
	}
	if waitingForContainer(pod) {
		return RouteProvisioning
	}
	return RouteStarting
}

func startupFailed(cs *corev1.ContainerStatus) bool {
	if cs == nil || cs.State.Running != nil {
		return false
	}
	if w := cs.State.Waiting; w != nil {
		switch w.Reason {
		case "CrashLoopBackOff", "ImagePullBackOff", "ErrImagePull", "InvalidImageName", "CreateContainerConfigError", "CreateContainerError":
			return true
		}
	}
	t := cmp.Or(cs.State.Terminated, cs.LastTerminationState.Terminated)
	return t != nil && t.ExitCode != 0
}
