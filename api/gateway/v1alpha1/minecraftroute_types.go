package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// ProxyProtocol selects whether the gateway sends a PROXY protocol header to
// the backend so the server sees the player's real address.
// +kubebuilder:validation:Enum=None;V2
type ProxyProtocol string

const (
	// ProxyProtocolNone sends no header. The server sees the gateway's address.
	ProxyProtocolNone ProxyProtocol = "None"
	// ProxyProtocolV2 sends a PROXY protocol v2 header. The server must be
	// configured to expect it (Paper: proxies.proxy-protocol), otherwise
	// every connection fails.
	ProxyProtocolV2 ProxyProtocol = "V2"
)

// MOTD is a server list message: at most two lines separated by a single
// newline, without other control characters. Legacy section-sign (§)
// formatting codes are supported.
// +kubebuilder:validation:MaxLength=512
// +kubebuilder:validation:XValidation:rule=`!self.matches('[\\x00-\\x09\\x0b-\\x1f\\x7f]') && self.indexOf('\n') == self.lastIndexOf('\n')`,message="must be at most two lines and must not contain other control characters"
type MOTD string

// Message is text shown on the client's disconnect screen. Newlines are
// allowed; other control characters are not.
// +kubebuilder:validation:MaxLength=512
// +kubebuilder:validation:XValidation:rule=`!self.matches('[\\x00-\\x09\\x0b-\\x1f\\x7f]')`,message="must not contain control characters other than newlines"
type Message string

// MinecraftRoute routes Minecraft: Java Edition connections for a set of
// hostnames to a backend Service, and Bedrock Edition connections too when
// it sets bedrockPort.
//
// The gateway matches the hostname from the client's handshake, normalized
// (lowercase, without trailing dot, port or mod-loader markers such as
// "\x00FML\x00"), against the most specific route hostname. It connects to
// the ready endpoints of the backend Service directly, so it can answer
// status pings itself while there are none.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=mcroute,categories=qumine;minecraft
// +kubebuilder:printcolumn:name="Hostnames",type=string,JSONPath=`.spec.hostnames`
// +kubebuilder:printcolumn:name="Backend",type=string,JSONPath=`.spec.backendRef.name`
// +kubebuilder:printcolumn:name="Java",type=string,JSONPath=`.status.parents[*].conditions[?(@.type=="JavaBackendAvailable")].reason`
// +kubebuilder:printcolumn:name="Bedrock",type=string,JSONPath=`.status.parents[*].conditions[?(@.type=="BedrockBackendAvailable")].reason`
// +kubebuilder:printcolumn:name="Voice",type=string,JSONPath=`.status.parents[*].conditions[?(@.type=="VoiceBackendAvailable")].reason`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule=`!has(oldSelf.status) || !has(oldSelf.status.wakeRequests) || oldSelf.status.wakeRequests == 0 || (has(self.status) && has(self.status.wakeRequests) && self.status.wakeRequests >= oldSelf.status.wakeRequests)`,message="status.wakeRequests must not decrease"
type MinecraftRoute struct {
	metav1.TypeMeta `json:",inline"`
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// spec is the desired state of the route.
	// +required
	Spec MinecraftRouteSpec `json:"spec"`

	// status is the observed state of the route.
	// +optional
	Status MinecraftRouteStatus `json:"status,omitempty"`
}

// MinecraftRouteSpec is the desired state of a MinecraftRoute.
type MinecraftRouteSpec struct {
	// parentRefs are the Gateways (and optionally listeners, via
	// sectionName) this route attaches to; their listeners must allow the
	// MinecraftRoute kind and the route's namespace. Unlike Gateway API,
	// namespace is required and listeners are selected by sectionName only,
	// never port, so duplicate attachments can be recognized. Several
	// references to one Gateway must each set sectionName.
	// +required
	// +listType=atomic
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:XValidation:rule=`self.all(p, p.group == 'gateway.networking.k8s.io' && p.kind == 'Gateway')`,message="parentRefs must reference Gateways"
	// +kubebuilder:validation:XValidation:rule=`self.all(p, has(p.__namespace__) && size(p.__namespace__) > 0)`,message="parentRefs must set namespace"
	// +kubebuilder:validation:XValidation:rule=`self.all(p, !has(p.port))`,message="parentRefs must select listeners by sectionName, not port"
	// +kubebuilder:validation:XValidation:rule=`self.all(p1, !has(p1.__namespace__) || has(p1.sectionName) || self.filter(p2, p2.name == p1.name && has(p2.__namespace__) && p2.__namespace__ == p1.__namespace__).size() == 1)`,message="several parentRefs to the same Gateway must each set sectionName"
	// +kubebuilder:validation:XValidation:rule=`self.all(p1, !has(p1.__namespace__) || self.exists_one(p2, p1.name == p2.name && has(p2.__namespace__) && p1.__namespace__ == p2.__namespace__ && ((!has(p1.sectionName) && !has(p2.sectionName)) || (has(p1.sectionName) && has(p2.sectionName) && p1.sectionName == p2.sectionName))))`,message="parentRefs must be unique"
	ParentRefs []gwapiv1.ParentReference `json:"parentRefs"`

	// hostnames this route serves: DNS names, not IP addresses, with labels
	// of at most 63 characters. A leading "*." matches any hostname with that
	// suffix and at least one more label; an exact hostname wins over a
	// wildcard. When routes on a Gateway claim the same hostname, the oldest
	// route keeps it (then namespace/name order); a newer route lists it in
	// that parent's conflictedHostnames, with PartiallyInvalid=True or, when
	// no hostname is left, Accepted=False (reason HostnameConflict).
	// +required
	// +kubebuilder:validation:XValidation:rule=`self.all(h, !h.matches('^(\\*\\.)?[0-9.]+$') && h.split('.').all(l, l.size() <= 63))`,message="hostnames must be DNS names, not IP addresses, with labels of at most 63 characters"
	// +listType=set
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	Hostnames []gwapiv1.Hostname `json:"hostnames"`

	// backendRef is the Service connections are forwarded to.
	// +required
	BackendRef BackendRef `json:"backendRef"`

	// proxyProtocol sent to the backend. Defaults to None.
	// +optional
	// +kubebuilder:default=None
	ProxyProtocol ProxyProtocol `json:"proxyProtocol,omitempty"`

	// unavailable configures how the gateway answers while the backend has
	// no ready endpoint (for example a sleeping or starting server), the
	// route is drained, or connecting fails. Status pings get the client's
	// own protocol version and zero players, so the server list never shows
	// the server as incompatible. Without it, the gateway closes the
	// connection.
	// +optional
	Unavailable *UnavailableResponse `json:"unavailable,omitempty"`

	// drain makes the gateway treat the backend as unavailable whatever its
	// endpoints say: new connections get the unavailable response (and count
	// as wake requests with unavailable.wakeOnJoin); open connections are
	// left alone. A parent's Programmed condition (True or False) at the
	// generation that set drain means no gateway replica forwards new
	// connections anymore. A deleted Gateway or an unattached route never
	// acknowledges, so bound the wait.
	// +optional
	Drain bool `json:"drain,omitempty"`

	// activityReportInterval asks the gateway to maintain status.activity at
	// this interval. When omitted, no activity is reported, which saves the
	// status writes on routes nobody needs idle detection for.
	// +optional
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:XValidation:rule=`duration(self) >= duration('30s') && duration(self) <= duration('1h')`,message="activityReportInterval must be between 30s and 1h"
	ActivityReportInterval *metav1.Duration `json:"activityReportInterval,omitempty"`

	// voiceChatPort is the private QuMine voice bridge on the same Service.
	// TCP carries registrations, UDP carries opaque datagrams. Select the
	// SimpleVoiceChat listener in parentRefs to opt into shared voice.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	VoiceChatPort int32 `json:"voiceChatPort,omitempty"`

	// bedrockPort is the port of backendRef's Service, over TCP (signaling)
	// and UDP (NetherNet media) with the same number, that
	// gateway.qumine.io/Bedrock listeners forward to. A route without it
	// does not attach to Bedrock listeners.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	BedrockPort *int32 `json:"bedrockPort,omitempty"`
}

// BackendRef references a Service port in the route's namespace.
type BackendRef struct {
	// name of the Service.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z]([-a-z0-9]*[a-z0-9])?$`
	Name string `json:"name"`

	// port of the Service (the Service port, not the target port). The
	// gateway reads the Service to map it to the endpoints' target port.
	// +required
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port"`
}

// UnavailableResponse is how the gateway answers while the backend is
// unavailable.
// +kubebuilder:validation:XValidation:rule=`has(self.bedrockVersion) == has(self.bedrockProtocol)`,message="set bedrockVersion and bedrockProtocol together"
type UnavailableResponse struct {
	// motd is shown in the multiplayer server list in place of the server's
	// own message.
	// +optional
	MOTD MOTD `json:"motd,omitempty"`

	// disconnectMessage is shown to a player who tries to join.
	// +optional
	DisconnectMessage Message `json:"disconnectMessage,omitempty"`

	// sleepingMOTD overrides motd while joins can request a wake.
	// +optional
	SleepingMOTD MOTD `json:"sleepingMOTD,omitempty"`

	// startupMessage overrides disconnectMessage while joins can request a wake.
	// +optional
	StartupMessage Message `json:"startupMessage,omitempty"`

	// javaIcon is a 64x64 PNG data URI for modern Java status. Invalid images are omitted.
	// +optional
	// +kubebuilder:validation:MaxLength=24598
	// +kubebuilder:validation:Pattern="^data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAEAAAABA[A-Za-z0-9+/]+={0,2}$"
	JavaIcon string `json:"javaIcon,omitempty"`

	// javaMaxPlayers is the capacity shown in modern Java status. Defaults to zero.
	// +optional
	// +kubebuilder:validation:Minimum=0
	JavaMaxPlayers int32 `json:"javaMaxPlayers,omitempty"`

	// bedrockVersion and bedrockProtocol supply the game version and protocol
	// until this replica has a status from the backend.
	// +optional
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:Pattern="^[0-9]+([.][0-9]+)+$"
	BedrockVersion string `json:"bedrockVersion,omitempty"`

	// bedrockProtocol is the protocol number corresponding to bedrockVersion.
	// +optional
	// +kubebuilder:validation:Minimum=1
	BedrockProtocol int32 `json:"bedrockProtocol,omitempty"`

	// wakeOnJoin makes the gateway increment status.wakeRequests when a
	// player tries to join (never for Java status pings) and gets the unavailable
	// response. Each replica counts at most once per route every 10 seconds.
	// The gateway cannot verify who joins, so anyone who knows a hostname can
	// wake its server, at the cost of one idle timeout of runtime; joins that
	// never complete a login are not activity, so they cannot keep it awake.
	// +optional
	WakeOnJoin bool `json:"wakeOnJoin,omitempty"`

	// bedrockWakePolicy restricts the gateway's Bedrock wake policy.
	// Omit to inherit it. All Bedrock wakes require wakeOnJoin.
	// +optional
	// +kubebuilder:validation:Enum=Disabled;OnJoin;OnDiscovery
	BedrockWakePolicy string `json:"bedrockWakePolicy,omitempty"`

	// bedrockJoinWaitTimeout lets a valid Bedrock join POST wait for a
	// ready backend after requesting a wake, subject to the gateway cap.
	// Omit for an immediate unavailable response.
	// +optional
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:XValidation:rule=`duration(self) > duration('0s') && duration(self) <= duration('30s')`,message="bedrockJoinWaitTimeout must be positive and at most 30s"
	BedrockJoinWaitTimeout *metav1.Duration `json:"bedrockJoinWaitTimeout,omitempty"`

	// holdTimeout keeps a joining client on a loading screen instead of
	// showing disconnectMessage, until the backend is available or this
	// duration (at most 10m) passes or the route stops asking for holds. An
	// available backend gets the client by transfer and authenticates it as
	// usual, so it must accept transfers (accepts-transfers=true); otherwise
	// the client gets disconnectMessage. Clients older than 1.20.5 and joins
	// beyond the gateway's hold capacity get disconnectMessage at once. Set
	// it only while the backend is starting or will be woken.
	// +optional
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:XValidation:rule=`duration(self) > duration('0s') && duration(self) <= duration('10m')`,message="holdTimeout must be positive and at most 10m"
	HoldTimeout *metav1.Duration `json:"holdTimeout,omitempty"`
}

// Identifiers infrastructure uses to wire Gateways to this gateway
// implementation.
const (
	// ControllerName is the GatewayClass spec.controllerName this gateway
	// implements, and the controllerName it writes into route status parents.
	ControllerName = "gateway.qumine.io/minecraft"
	// ListenerProtocol is the Gateway listener protocol that accepts
	// MinecraftRoutes (Minecraft: Java Edition over TCP).
	ListenerProtocol = "gateway.qumine.io/Minecraft"
	// ListenerProtocolBedrock is the Gateway listener protocol that accepts
	// MinecraftRoutes with spec.bedrockPort: Bedrock Edition over NetherNet,
	// HTTP signaling over TCP and WebRTC media over UDP on the listener's
	// port. Players are routed by the hostname of the signaling request.
	ListenerProtocolBedrock = "gateway.qumine.io/Bedrock"
	// ListenerProtocolVoice routes UDP by IDs registered through the voice bridge.
	ListenerProtocolVoice = "gateway.qumine.io/SimpleVoiceChat"
)

// Condition reasons for route parent conditions, in addition to the Gateway
// API reasons.
const (
	// RouteReasonHostnameConflict: another route on the same parent already
	// claims one of this route's hostnames.
	RouteReasonHostnameConflict = "HostnameConflict"
)

// Condition types for route parent conditions, in addition to the Gateway
// API types (Accepted, ResolvedRefs, PartiallyInvalid).
const (
	// RouteConditionProgrammed is written with observedGeneration N once
	// every live replica serving the parent has applied generation N of the
	// route: True when it serves the route, False when it does not (for
	// example because the route is not accepted). See spec.drain.
	RouteConditionProgrammed = "Programmed"

	// Backend availability reflects the writer's local endpoints and drain state
	// for each protocol served by this parent. Only Programmed acknowledges drain.
	RouteConditionJavaBackendAvailable    = "JavaBackendAvailable"
	RouteConditionBedrockBackendAvailable = "BedrockBackendAvailable"
	RouteConditionVoiceBackendAvailable   = "VoiceBackendAvailable"
)

// MinecraftRouteStatus is the observed state of a MinecraftRoute, written
// only by gateways. It holds counters, not timestamps, so no consumer
// compares clocks across components.
type MinecraftRouteStatus struct {
	// parents reports, per parent Gateway, whether the route was accepted,
	// its references resolved, whether the data plane applied it
	// (Programmed) and which hostnames it lost, using Gateway API
	// conditions. Each gateway controller only writes the entries for its
	// own parents, and always sets the conditions' observedGeneration.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=32
	Parents []RouteParentStatus `json:"parents,omitempty"`

	// wakeRequests counts join attempts that got the unavailable response
	// while unavailable.wakeOnJoin was set. Consumers compare it with the
	// value they last acted on, so no clock is involved.
	// +optional
	// +kubebuilder:validation:Minimum=0
	WakeRequests int64 `json:"wakeRequests,omitempty"`

	// activity is maintained only while spec.activityReportInterval is set,
	// and may be removed when it is not. Consumers only look at whether a
	// counter changed, timed with their own clock, so a reset is harmless.
	// Use gatewayReports to check each Gateway when the route has more
	// than one parent Gateway.
	// +optional
	Activity *RouteActivity `json:"activity,omitempty"`
}

// RouteParentStatus is the Gateway API route status for one parent, plus the
// hostnames the route lost on that parent.
type RouteParentStatus struct {
	gwapiv1.RouteParentStatus `json:",inline"`

	// conflictedHostnames are hostnames of this route that another, older
	// route keeps on a listener this parent selects. Without sectionName,
	// another selected listener may still serve them.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=16
	ConflictedHostnames []gwapiv1.Hostname `json:"conflictedHostnames,omitempty"`
}

// RouteActivity is the gateway's view of player activity on a route.
type RouteActivity struct {
	// reportSequence tracks reports across all Gateways. At least one
	// replica increments it every spec.activityReportInterval, whether or
	// not players are connected. For multiple Gateways check gatewayReports
	// for each instead. Consumers must not treat missing activity
	// as idleness unless they saw it change within the last two intervals.
	// +required
	// +kubebuilder:validation:Minimum=0
	ReportSequence int64 `json:"reportSequence"`

	// activeSequence advances when a replica counts its first connection,
	// every spec.activityReportInterval while it holds counted connections,
	// and when its last one closes. Java logins count 60 seconds after the
	// Encryption Response. Bedrock media sessions count after 60 seconds.
	// Status pings do not count.
	// +required
	// +kubebuilder:validation:Minimum=0
	ActiveSequence int64 `json:"activeSequence"`

	// gatewayReports records the last report from each reporting Gateway
	// when parentRefs name multiple distinct Gateways. Sections share one
	// entry. Check for progress within two intervals on every expected
	// Gateway before inferring idleness.
	// +optional
	// +listType=map
	// +listMapKey=namespace
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=8
	GatewayReports []GatewayReport `json:"gatewayReports,omitempty"`
}

// GatewayReport identifies the last heartbeat for one parent Gateway.
type GatewayReport struct {
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	Namespace string `json:"namespace"`
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
	// ReportSequence is the route's aggregate sequence at this Gateway's last report.
	// +required
	// +kubebuilder:validation:Minimum=0
	ReportSequence int64 `json:"reportSequence"`
}

// MinecraftRouteList is a list of MinecraftRoute.
// +kubebuilder:object:root=true
type MinecraftRouteList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []MinecraftRoute `json:"items"`
}
