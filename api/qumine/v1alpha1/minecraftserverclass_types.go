package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// AnnotationDefaultClass marks the MinecraftServerClass that servers without
// spec.className use, like the default StorageClass. Set it to "true" on
// exactly one class.
const AnnotationDefaultClass = "qumine.io/is-default-class"

// UpdatePolicy decides when class edits and catalog image updates reach
// running servers.
// +kubebuilder:validation:Enum=OnNextStart;Immediate
type UpdatePolicy string

const (
	// UpdateOnNextStart applies the change the next time the server starts
	// (wake from sleep, start after Stopped, restart, crash), or after
	// lifecycle.maxUpdateDelay. Running sessions are not interrupted before.
	UpdateOnNextStart UpdatePolicy = "OnNextStart"
	// UpdateImmediate restarts running servers to apply the change.
	UpdateImmediate UpdatePolicy = "Immediate"
)

// BackupMethod is how backups are stored.
// +kubebuilder:validation:Enum=ObjectStore;VolumeSnapshot
type BackupMethod string

const (
	// BackupObjectStore archives the data directory to S3-compatible object
	// storage. Portable across clusters, and downloadable through the
	// operator's proxy API.
	BackupObjectStore BackupMethod = "ObjectStore"
	// BackupVolumeSnapshot takes a CSI VolumeSnapshot. Fast, but bound to the
	// cluster and storage backend, not downloadable, and deleted with its
	// namespace.
	BackupVolumeSnapshot BackupMethod = "VolumeSnapshot"
)

// EgressPolicy controls outbound traffic from server Pods.
// +kubebuilder:validation:Enum=Internet;Unrestricted
type EgressPolicy string

const (
	// EgressInternet allows public addresses only.
	EgressInternet EgressPolicy = "Internet"
	// EgressUnrestricted allows all outbound traffic.
	EgressUnrestricted EgressPolicy = "Unrestricted"
)

// MinecraftServerClass is an infrastructure profile, like a StorageClass: the
// runtime catalog servers use, how players reach them, where they run, where
// their backups go, and operational defaults. It holds no sizes or limits;
// every server carries its own. A server without spec.className uses the
// class annotated qumine.io/is-default-class: "true".
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=mcsc;mcclass,categories=qumine;minecraft
// +kubebuilder:printcolumn:name="Catalog",type=string,JSONPath=`.spec.catalogName`
// +kubebuilder:printcolumn:name="Gateway",type=string,JSONPath=`.spec.exposure.gateway.parentRef.name`
// +kubebuilder:printcolumn:name="Service",type=string,JSONPath=`.spec.exposure.service.type`
// +kubebuilder:printcolumn:name="Backups",type=string,JSONPath=`.spec.backups.locationName`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type MinecraftServerClass struct {
	metav1.TypeMeta `json:",inline"`
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// spec defines the profile.
	// +required
	Spec MinecraftServerClassSpec `json:"spec"`

	// status is the observed state of the class.
	// +optional
	Status MinecraftServerClassStatus `json:"status,omitempty"`
}

// DownloadCachePolicy decides whether servers use the download cache.
// +kubebuilder:validation:Enum=Disabled;Prefer
type DownloadCachePolicy string

const (
	// DownloadCacheDisabled has servers download from the original sites.
	DownloadCacheDisabled DownloadCachePolicy = "Disabled"
	// DownloadCachePrefer has servers ask the cache first, and download from the
	// original site if it can't deliver a file.
	DownloadCachePrefer DownloadCachePolicy = "Prefer"
)

// ClassDownloads configures how servers get public files.
type ClassDownloads struct {
	// cache decides whether servers of this class and the Jobs that check their
	// changes ask the download cache of the operator's --download-cache-service
	// for public game files first. If the cache is down, slow or doesn't have a
	// file, they download it from its original site. Servers need QuMine Server
	// 0.10.0 or newer for it and ignore it before. Without the operator's flag
	// it has no effect. A download proxy or mirror that applies to a server
	// wins. The change follows lifecycle.updatePolicy.
	// +optional
	// +kubebuilder:default=Disabled
	Cache DownloadCachePolicy `json:"cache,omitempty"`
}

// MinecraftServerClassSpec defines an infrastructure profile.
type MinecraftServerClassSpec struct {
	// catalogName is the MinecraftRuntimeCatalog that resolves software
	// versions to images for servers of this class.
	// +required
	CatalogName ObjectName `json:"catalogName"`

	// packImportClaim is the name of a PVC with local server ZIPs, which an
	// administrator provides in each server namespace. Leave it out to allow
	// only HTTPS downloads. Every game and content check that uses the claim can
	// read all of it.
	// +optional
	PackImportClaim ObjectName `json:"packImportClaim,omitempty"`

	// storageClassName of the servers' data volumes. When omitted, the
	// cluster's default StorageClass is used. Only affects volumes created
	// after the change.
	// +optional
	StorageClassName *ObjectName `json:"storageClassName,omitempty"`

	// exposure is how players reach the servers. Without it, servers are
	// only reachable from Pods in their own namespace (for example a proxy
	// such as Velocity) and with kubectl port-forward.
	// +optional
	Exposure *Exposure `json:"exposure,omitempty"`

	// placement of server Pods.
	// +optional
	Placement *Placement `json:"placement,omitempty"`

	// lifecycle configures shutdown and update behaviour.
	// +optional
	// +kubebuilder:default={}
	Lifecycle *ClassLifecycle `json:"lifecycle,omitempty"`

	// backups configures where backups are stored. Without it, servers of
	// this class cannot be backed up.
	// +optional
	Backups *ClassBackups `json:"backups,omitempty"`

	// network configures the NetworkPolicy of server Pods. Ingress is always
	// restricted to these ports. The game and Bedrock ports are open to the
	// Pods of their gateway with gateway exposure, to everyone with Service
	// exposure, and to Pods in the server's namespace (such as a proxy)
	// without exposure. spec.ports are open to everyone when published and
	// to the server's namespace otherwise. Ports with appProtocol http, and
	// port 8100 with spec.blueMap, are open to the server's namespace and the
	// operator only. With gateway exposure, spec.voiceChat opens port 24455
	// (TCP and UDP) to the gateway's Pods. If the operator is installed with
	// serverMetricsNamespace, TCP port 9090 is open to Pods in that namespace
	// labelled qumine.io/scrape=true. The operator also reaches the agent
	// port 8080 and, with spec.bedrock, the Bedrock port over TCP.
	// +optional
	// +kubebuilder:default={}
	Network *ClassNetwork `json:"network,omitempty"`

	// downloads configures how servers get public files.
	// +optional
	Downloads *ClassDownloads `json:"downloads,omitempty"`

	// serverList sets what the gateway shows in the server list while a server
	// of this class is unavailable. Each server can override it.
	// +optional
	ServerList *ServerList `json:"serverList,omitempty"`

	// messages are what players see while a server of this class cannot
	// take them (with gateway exposure). Unset messages use the operator's
	// built-in text.
	// +optional
	Messages *ClassMessages `json:"messages,omitempty"`
}

// Exposure is how players reach servers: exactly one of gateway or service.
// +kubebuilder:validation:XValidation:rule=`has(self.gateway) != has(self.service)`,message="set exactly one of gateway or service"
type Exposure struct {
	// gateway publishes every server's hostnames on a QuMine gateway, so many
	// servers share one address and port. Required for OnDemand servers
	// (sleep and wake) and for the PROXY protocol.
	// +optional
	Gateway *ExposureGateway `json:"gateway,omitempty"`

	// service gives each server its own Service of this type, without a
	// gateway: one address (LoadBalancer) or node port (NodePort) per
	// server. Hostnames are not used, and OnDemand servers do not sleep.
	// +optional
	Service *ExposureService `json:"service,omitempty"`

	// ports publishes servers' spec.ports. With gateway exposure each server
	// with ports gets a Service "<server>-ports" of this type; with Service
	// exposure the ports are added to the server's own Service and this is
	// ignored. Without it, gateway exposure leaves spec.ports unpublished
	// (PortsExposed=False, reason NotExposed).
	// +optional
	Ports *ExposurePorts `json:"ports,omitempty"`
}

// ExposurePorts publishes servers' extra ports beside a gateway.
type ExposurePorts struct {
	// type of the Service. Defaults to LoadBalancer. A LoadBalancer Service
	// keeps each port's number; a NodePort Service uses it as the node port
	// when it lies in the cluster's node port range and is free, otherwise
	// the cluster allocates one (status.ports, reason NodePortChanged).
	// +optional
	// +kubebuilder:default=LoadBalancer
	// +kubebuilder:validation:Enum=LoadBalancer;NodePort
	Type corev1.ServiceType `json:"type,omitempty"`

	// annotations on the Service, for example MetalLB's
	// metallb.io/allow-shared-ip and metallb.io/loadBalancerIPs, so every
	// server's ports share the gateway's address.
	// +optional
	// +kubebuilder:validation:MaxProperties=32
	Annotations map[string]string `json:"annotations,omitempty"`
}

// ExposureGateway selects the gateway servers are published on.
// +kubebuilder:validation:XValidation:rule=`!has(self.bedrockSectionName) || !has(self.parentRef.sectionName) || self.bedrockSectionName != self.parentRef.sectionName`,message="bedrockSectionName must differ from parentRef.sectionName"
// +kubebuilder:validation:XValidation:rule=`!has(self.bedrockParentRef) || !has(self.bedrockSectionName)`,message="choose only one of bedrockParentRef and bedrockSectionName"
// +kubebuilder:validation:XValidation:rule=`!has(self.bedrockParentRef) || self.bedrockParentRef.name != self.parentRef.name || self.bedrockParentRef.__namespace__ != self.parentRef.__namespace__ || self.bedrockParentRef.sectionName != self.parentRef.sectionName`,message="bedrockParentRef must select a different listener"
type ExposureGateway struct {
	// parentRef is the Java Gateway listener a Java server's MinecraftRoute
	// attaches to: group gateway.networking.k8s.io, kind Gateway, with
	// namespace and sectionName, so each hostname has one address and one
	// conflict outcome. Only Pods in the Gateway's namespace labelled
	// gateway.networking.k8s.io/gateway-name=<Gateway name> reach the game
	// port.
	// +required
	// +kubebuilder:validation:XValidation:rule=`has(self.__namespace__)`,message="parentRef must set namespace"
	// +kubebuilder:validation:XValidation:rule=`self.group == 'gateway.networking.k8s.io' && self.kind == 'Gateway'`,message="parentRef must reference a Gateway"
	// +kubebuilder:validation:XValidation:rule=`has(self.sectionName)`,message="parentRef must select a listener with sectionName"
	// +kubebuilder:validation:XValidation:rule=`!has(self.port)`,message="parentRef must select its listener by sectionName, not port"
	ParentRef gwapiv1.ParentReference `json:"parentRef"`

	// bedrockParentRef selects a Bedrock listener by Gateway namespace,
	// name and sectionName, optionally on a separate Gateway. Set this
	// or bedrockSectionName. Native Bedrock attaches only to this listener.
	// +optional
	// +kubebuilder:validation:XValidation:rule=`has(self.__namespace__)`,message="bedrockParentRef must set namespace"
	// +kubebuilder:validation:XValidation:rule=`self.group == 'gateway.networking.k8s.io' && self.kind == 'Gateway'`,message="bedrockParentRef must reference a Gateway"
	// +kubebuilder:validation:XValidation:rule=`has(self.sectionName)`,message="bedrockParentRef must select a listener with sectionName"
	// +kubebuilder:validation:XValidation:rule=`!has(self.port)`,message="bedrockParentRef must select its listener by sectionName, not port"
	BedrockParentRef *gwapiv1.ParentReference `json:"bedrockParentRef,omitempty"`

	// bedrockWakePolicy limits how Bedrock players wake a sleeping server:
	// Disabled, OnJoin, or OnDiscovery, which also wakes it when a client
	// refreshes its server list. It cannot allow more than the gateway's own
	// policy, which applies when it is omitted.
	// +optional
	// +kubebuilder:validation:Enum=Disabled;OnJoin;OnDiscovery
	BedrockWakePolicy string `json:"bedrockWakePolicy,omitempty"`

	// bedrockJoinWaitTimeout lets a Bedrock join wait this long for the server
	// to be ready. The gateway's bedrock.joinWaitTimeout caps it and defaults to
	// 0s, which disables waiting. Omit it for an immediate response.
	// +optional
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:XValidation:rule=`duration(self) > duration('0s') && duration(self) <= duration('30s')`,message="bedrockJoinWaitTimeout must be positive and at most 30s"
	BedrockJoinWaitTimeout *metav1.Duration `json:"bedrockJoinWaitTimeout,omitempty"`

	// bedrockSectionName names a listener of protocol
	// gateway.qumine.io/Bedrock on parentRef's Gateway. Routes of servers
	// with spec.bedrock attach to both listeners. Native Bedrock servers only
	// attach to this listener. Bedrock players join with
	// the server's hostnames and that listener's port. Without either setting, Bedrock
	// is not published on the gateway (BedrockPublished=False, reason
	// NoBedrockListener). It must differ from parentRef.sectionName.
	// +optional
	BedrockSectionName gwapiv1.SectionName `json:"bedrockSectionName,omitempty"`

	// voiceSectionName selects the SimpleVoiceChat listener on parentRef's
	// Gateway for worlds with spec.voiceChat enabled.
	// +optional
	// +kubebuilder:default=voice
	VoiceSectionName gwapiv1.SectionName `json:"voiceSectionName,omitempty"`

	// proxyProtocol V2 lets servers see players' real addresses, for bans and
	// rate limits. It applies to Paper, Purpur, Leaf and Folia from Minecraft
	// 1.18.2 and to Pumpkin from 26.4, and the operator configures them to expect
	// it. Other software and versions always get None. Defaults to None.
	// +optional
	// +kubebuilder:default=None
	ProxyProtocol ProxyProtocol `json:"proxyProtocol,omitempty"`
}

// ExposureService gives each server its own Service.
type ExposureService struct {
	// type of the Service. Defaults to LoadBalancer.
	// +optional
	// +kubebuilder:default=LoadBalancer
	// +kubebuilder:validation:Enum=LoadBalancer;NodePort
	Type corev1.ServiceType `json:"type,omitempty"`

	// annotations on the Service, for load balancer settings of the cloud
	// or of tools such as MetalLB.
	// +optional
	// +kubebuilder:validation:MaxProperties=32
	Annotations map[string]string `json:"annotations,omitempty"`
}

// Placement constrains where server Pods run.
type Placement struct {
	// nodeSelector of server Pods.
	// +optional
	// +kubebuilder:validation:MaxProperties=16
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`

	// tolerations of server Pods.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=16
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`

	// runtimeClassName of server Pods, for example a gVisor or Kata runtime
	// for stronger isolation of plugin and mod code.
	// +optional
	RuntimeClassName *ObjectName `json:"runtimeClassName,omitempty"`

	// priorityClassName of server Pods.
	// +optional
	PriorityClassName *ObjectName `json:"priorityClassName,omitempty"`
}

// ClassLifecycle configures shutdown and update behaviour.
type ClassLifecycle struct {
	// startupTimeout is how long a server may take from start until it
	// accepts players before it is restarted; repeated failures make it
	// Failed (Ready=False, reason CrashLooping). Large modpacks need more than
	// the default of 10m.
	// +optional
	// +kubebuilder:default="10m0s"
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:XValidation:rule=`duration(self) >= duration('1m') && duration(self) <= duration('2h')`,message="startupTimeout must be between 1m and 2h"
	StartupTimeout *metav1.Duration `json:"startupTimeout,omitempty"`

	// stopGracePeriod is how long a server may take to save the world and
	// stop before it is killed. Defaults to 2m.
	// +optional
	// +kubebuilder:default="2m0s"
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:XValidation:rule=`duration(self) >= duration('30s') && duration(self) <= duration('30m')`,message="stopGracePeriod must be between 30s and 30m"
	StopGracePeriod *metav1.Duration `json:"stopGracePeriod,omitempty"`

	// updatePolicy decides when class edits and catalog image updates reach
	// running servers: at their next start (OnNextStart) or at once, with a
	// restart (Immediate). Defaults to OnNextStart.
	// +optional
	// +kubebuilder:default=OnNextStart
	UpdatePolicy UpdatePolicy `json:"updatePolicy,omitempty"`

	// maxUpdateDelay bounds how long an OnNextStart update may wait on a
	// server that keeps running, for example a security fix in the catalog
	// for an Always server. After it, the operator restarts the server,
	// preferring a moment without players. Unset waits for the next start
	// indefinitely.
	// +optional
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:XValidation:rule=`duration(self) >= duration('1h') && duration(self) <= duration('2160h')`,message="maxUpdateDelay must be between 1h and 2160h"
	MaxUpdateDelay *metav1.Duration `json:"maxUpdateDelay,omitempty"`
}

// ClassBackups configures where backups are stored and how long the
// operator's own backups are kept.
type ClassBackups struct {
	// locationName is the MinecraftBackupLocation new backups are stored
	// in. Changing it only affects new backups: every backup records the
	// location it was stored in.
	// +required
	LocationName ObjectName `json:"locationName"`

	// finalBackupRetention is how long the backup taken when a server is
	// deleted is kept, and how long any backup of a deleted server is kept
	// at most. Defaults to 720h (30 days).
	// +optional
	// +kubebuilder:default="720h0m0s"
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:XValidation:rule=`duration(self) >= duration('1h') && duration(self) <= duration('8760h')`,message="finalBackupRetention must be between 1h and 8760h"
	FinalBackupRetention *metav1.Duration `json:"finalBackupRetention,omitempty"`

	// automaticBackupRetention is how long backups the operator takes on its
	// own (triggers BeforeUpdate and BeforeRestore) are kept, so a catalog
	// rebuild that touches every server cannot grow storage without bound.
	// Defaults to 168h (7 days).
	// +optional
	// +kubebuilder:default="168h0m0s"
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:XValidation:rule=`duration(self) >= duration('1h') && duration(self) <= duration('8760h')`,message="automaticBackupRetention must be between 1h and 8760h"
	AutomaticBackupRetention *metav1.Duration `json:"automaticBackupRetention,omitempty"`

	// liveBackupTimeout limits a live backup of a running Java server to an
	// object store, from pausing saves through the last upload. Omit it for
	// the agent's default (30 minutes in Server 0.3.0). Changes apply at each
	// server's next start. Set it only when every runtime image of this class
	// is from Server 0.3.0 or newer. Older agents exit on the setting.
	// Upload URLs expire after six hours, so larger worlds need a snapshot
	// or a stopped server.
	// +optional
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:XValidation:rule=`duration(self) >= duration('1m') && duration(self) <= duration('6h')`,message="liveBackupTimeout must be between 1m and 6h"
	LiveBackupTimeout *metav1.Duration `json:"liveBackupTimeout,omitempty"`
}

// ClassNetwork configures the NetworkPolicy of server Pods.
type ClassNetwork struct {
	// egress policy of server Pods. Defaults to Internet: public addresses
	// only, as online mode, addon downloads and backups need, so plugins and
	// mods cannot reach the cluster, the local network or cloud metadata
	// endpoints. NetworkPolicy cannot block a Pod's own node; add host-level
	// firewalling where servers run code you do not trust. Unrestricted
	// allows all outbound traffic.
	// +optional
	// +kubebuilder:default=Internet
	Egress EgressPolicy `json:"egress,omitempty"`
}

// ClassMessages are shown in place of a server that cannot take players.
type ClassMessages struct {
	// provisioning is shown until the server container starts, for example while
	// the Pod waits for a node or its image.
	// +optional
	Provisioning *StateMessage `json:"provisioning,omitempty"`

	// updating is shown while an update is checked, backed up or rolled out.
	// +optional
	Updating *StateMessage `json:"updating,omitempty"`

	// restoring is shown while a restore holds the world.
	// +optional
	Restoring *StateMessage `json:"restoring,omitempty"`

	// failed is shown when startup fails.
	// +optional
	Failed *StateMessage `json:"failed,omitempty"`

	// sleeping is shown while an OnDemand server sleeps or goes to sleep.
	// Joining wakes it, unless its wakePolicy is OnRequest.
	// +optional
	Sleeping *StateMessage `json:"sleeping,omitempty"`

	// starting is shown while a server starts or restarts.
	// +optional
	Starting *StateMessage `json:"starting,omitempty"`

	// stopped is shown while a server's runStrategy is Stopped. A server's
	// spec.messages.stopped overrides the class's text per field. Its older
	// spec.stoppedMessage replaces the class's whole message.
	// +optional
	Stopped *StateMessage `json:"stopped,omitempty"`
}

// StateMessage is shown in place of a server.
type StateMessage struct {
	// motd is shown in the multiplayer server list.
	// +optional
	MOTD MOTD `json:"motd,omitempty"`

	// disconnectMessage is shown to a player who tries to join.
	// +optional
	DisconnectMessage Message `json:"disconnectMessage,omitempty"`
}

// Condition types and reasons of a MinecraftServerClass.
const (
	// ClassConditionReady is True when the catalog and backup location the
	// class references exist.
	ClassConditionReady = "Ready"

	ClassReasonCatalogNotFound        = "CatalogNotFound"
	ClassReasonBackupLocationNotFound = "BackupLocationNotFound"
)

// MinecraftServerClassStatus is the observed state of a MinecraftServerClass.
type MinecraftServerClassStatus struct {
	// observedGeneration is the spec generation the status was computed for.
	// +optional
	// +kubebuilder:validation:Minimum=0
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// conditions describe the class state.
	// +optional
	// +listType=map
	// +listMapKey=type
	// +kubebuilder:validation:MaxItems=8
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// MinecraftServerClassList is a list of MinecraftServerClass.
// +kubebuilder:object:root=true
type MinecraftServerClassList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []MinecraftServerClass `json:"items"`
}

// BedrockListener returns the selected listener or nil when Bedrock is unpublished.
func (g *ExposureGateway) BedrockListener() *gwapiv1.ParentReference {
	if g.BedrockParentRef != nil {
		return g.BedrockParentRef
	}
	if g.BedrockSectionName == "" {
		return nil
	}
	ref := g.ParentRef
	ref.SectionName = &g.BedrockSectionName
	return &ref
}
