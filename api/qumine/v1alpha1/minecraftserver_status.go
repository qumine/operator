package v1alpha1

import (
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ServerPhase is a coarse summary of the server state for display. Use
// conditions for decisions.
// +kubebuilder:validation:Enum=Pending;Provisioning;Starting;Running;Stopping;Stopped;Sleeping;Restoring;Failed
type ServerPhase string

const (
	// ServerPending: the initial configuration is blocked or waiting for a
	// bootstrap restore.
	ServerPending ServerPhase = "Pending"
	// ServerProvisioning: a start or wake is underway. The operator and
	// Kubernetes are preparing resources for the server container.
	ServerProvisioning ServerPhase = "Provisioning"
	// ServerStarting: the server container has started, but Minecraft is
	// not ready to accept players yet.
	ServerStarting ServerPhase = "Starting"
	// ServerRunning: the server accepts players.
	ServerRunning ServerPhase = "Running"
	// ServerStopping: the server is saving the world and shutting down.
	ServerStopping ServerPhase = "Stopping"
	// ServerStopped: runStrategy is Stopped.
	ServerStopped ServerPhase = "Stopped"
	// ServerSleeping: runStrategy is OnDemand and the server is idle or was
	// put to sleep. A new startRequest starts it, and so does a player who
	// tries to join, unless wakePolicy is OnRequest.
	ServerSleeping ServerPhase = "Sleeping"
	// ServerRestoring: a MinecraftRestore is replacing the server's data.
	ServerRestoring ServerPhase = "Restoring"
	// ServerFailed: the server cannot run without intervention, for example
	// because it crashes on start.
	ServerFailed ServerPhase = "Failed"
)

// Condition types of a MinecraftServer.
const (
	// ServerConditionReady is True when the server accepts players. While it
	// cannot start, it is False with the runtime's exit reason (the agent/v1
	// Reason values) or CrashLooping (then the phase is Failed), with details
	// in status.lastTermination.
	ServerConditionReady = "Ready"
	// ServerConditionDataInitialized is True once the data directory was
	// initialized from spec.bootstrap or as a new world, and False before,
	// with reason BootstrapPending or BootstrapFailed. Only BootstrapFailed
	// allows removing a bootstrap that was never consumed.
	ServerConditionDataInitialized = "DataInitialized"
	// ServerConditionAccepted is False when part of the spec cannot be
	// applied, with the reason of the first entry in status.unappliedFields:
	// ClassNotFound, VersionNotInCatalog (also for a missing catalog),
	// VersionDeprecated, EULANotAccepted, SleepRequiresGateway, GatewayUnavailable,
	// DowngradeRejected, IncompatibleSoftware, StorageShrinkRejected,
	// InvalidTimeZone, InvalidSchedule, UnsupportedExposure or
	// ContentCheckFailed. The operator keeps the last accepted configuration
	// running.
	ServerConditionAccepted = "Accepted"
	// ServerConditionProgressing is True while the operator is rolling out a
	// change, provisioning, starting, stopping or restoring the server, and with reason
	// GoingToSleep while an OnDemand server drains before it sleeps.
	ServerConditionProgressing = "Progressing"
	// ServerConditionVolumeHeld is True while an auxiliary workload holds
	// the data volume for file management, an offline backup or a restore.
	// A live backup through the server agent does not claim the volume.
	// This is an observation, never a lock or permission to mount the PVC.
	ServerConditionVolumeHeld = "VolumeHeld"
	// ServerConditionRoutable is True when players can reach the server.
	// With gateway exposure the primary listener must be accepted and
	// programmed with resolved ports and no hostname conflicts. A sleeping
	// server can be Routable. With Service exposure: the load balancer has an address
	// (reason AddressPending until then) or the node port is allocated.
	// Without exposure: False, reason NotExposed.
	ServerConditionRoutable = "Routable"
	// ServerConditionUpdatePending is True when a change waits for the next
	// start: a spec change that needs a restart (reason SpecChanged), a class
	// edit or catalog image update under the OnNextStart update policy
	// (ClassChanged, CatalogUpdated), or an update waiting for the check of
	// its content (CheckingContent) or its backup (BackupBeforeUpdate), or
	// kept back because one of them failed (ContentCheckFailed,
	// BackupFailed).
	ServerConditionUpdatePending = "UpdatePending"
	// ServerConditionDegraded is True when the server crashed recently, its
	// last scheduled backup failed, or the gateway stopped reporting activity
	// for an OnDemand server (which therefore cannot be put to sleep).
	ServerConditionDegraded = "Degraded"
	// ServerConditionPortsExposed is set while spec.ports is not empty: True
	// when every port is published with its own number (status.ports), or
	// when every port is an appProtocol http port, which is never published
	// (status.ports is then empty); False with reason NotExposed (no
	// exposure, or gateway exposure without exposure.ports: the ports are
	// reachable from the namespace only), AddressPending (the Service is
	// being created or updated, or waits for its node ports or the load
	// balancer's address) or
	// NodePortChanged (a node port differs from spec.ports, for example
	// outside the cluster's node port range; status.ports has the one in
	// use).
	ServerConditionPortsExposed = "PortsExposed"
	// ServerConditionVoiceChatReady reports shared voice listener, backend
	// and runtime health independently of game readiness.
	ServerConditionVoiceChatReady = "VoiceChatReady"

	// ServerConditionBedrockReady reports whether Geyser answers Bedrock
	// clients in a Java server's Pod, independently of game readiness. It is
	// only set with spec.bedrock.
	ServerConditionBedrockReady = "BedrockReady"

	// ServerConditionBlueMapReady reports whether the map beside a Vanilla
	// server answers, independently of game readiness. It is only set with
	// spec.blueMap.
	ServerConditionBlueMapReady = "BlueMapReady"

	// ServerConditionBedrockPublished describes native or translated Bedrock: True
	// when a Bedrock endpoint is published (status.bedrockAddresses). Check
	// actual gameplay separately. False with
	// reason NoBedrockListener (gateway exposure without
	// a configured Bedrock listener, or a route not accepted on that
	// listener), UnsupportedExposure (NodePort Service exposure or no
	// exposure), NoHostnames (the server has no hostnames to route Bedrock
	// joins by) or NoAddress (the game has no usable IP to advertise).
	ServerConditionBedrockPublished = "BedrockPublished"
)

// Condition reasons of a MinecraftServer.
const (
	ServerReasonClassNotFound         = "ClassNotFound"
	ServerReasonGatewayUnavailable    = "GatewayUnavailable"
	ServerReasonVersionNotInCatalog   = "VersionNotInCatalog"
	ServerReasonVersionDeprecated     = "VersionDeprecated"
	ServerReasonEULANotAccepted       = "EULANotAccepted"
	ServerReasonSleepRequiresGateway  = "SleepRequiresGateway"
	ServerReasonDowngradeRejected     = "DowngradeRejected"
	ServerReasonIncompatibleSoftware  = "IncompatibleSoftware"
	ServerReasonStorageShrinkRejected = "StorageShrinkRejected"
	ServerReasonInvalidSchedule       = "InvalidSchedule"
	ServerReasonHostnameConflict      = "HostnameConflict"
	ServerReasonRouteNotAccepted      = "RouteNotAccepted"
	ServerReasonNoHostnames           = "NoHostnames"
	ServerReasonNotExposed            = "NotExposed"
	ServerReasonAddressPending        = "AddressPending"
	ServerReasonSpecChanged           = "SpecChanged"
	ServerReasonClassChanged          = "ClassChanged"
	ServerReasonCatalogUpdated        = "CatalogUpdated"
	ServerReasonBackupBeforeUpdate    = "BackupBeforeUpdate"
	ServerReasonCheckingContent       = "CheckingContent"
	ServerReasonContentCheckFailed    = "ContentCheckFailed"
	ServerReasonBackupFailed          = "BackupFailed"
	ServerReasonCrashLooping          = "CrashLooping"
	ServerReasonScheduledBackupFailed = "ScheduledBackupFailed"
	ServerReasonGatewayNotReporting   = "GatewayNotReporting"
	ServerReasonBootstrapPending      = "BootstrapPending"
	ServerReasonBootstrapFailed       = "BootstrapFailed"
	ServerReasonInvalidTimeZone       = "InvalidTimeZone"
	ServerReasonGoingToSleep          = "GoingToSleep"
	ServerReasonFileManager           = "FileManager"
	ServerReasonBackup                = "Backup"
	ServerReasonRestore               = "Restore"
	ServerReasonReleased              = "Released"
	ServerReasonNodePortChanged       = "NodePortChanged"
	ServerReasonNoBedrockListener     = "NoBedrockListener"
	ServerReasonUnsupportedExposure   = "UnsupportedExposure"
	ServerReasonNoAddress             = "NoAddress"
)

// MinecraftServerStatus is the observed state of a MinecraftServer.
type MinecraftServerStatus struct {
	// observedGeneration is the spec generation the status was computed for.
	// +optional
	// +kubebuilder:validation:Minimum=0
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// appliedGeneration is the newest spec generation the running (or last
	// started) server was configured from, except for fields listed in
	// unappliedFields. It trails observedGeneration only while an accepted
	// change waits for the next start (UpdatePending). Fields applied live
	// take effect at observedGeneration.
	// +optional
	// +kubebuilder:validation:Minimum=0
	AppliedGeneration int64 `json:"appliedGeneration,omitempty"`

	// appliedClass identifies the MinecraftServerClass revision the applied
	// configuration came from, so tools can tell whether an edited or
	// changed class has reached the server.
	// +optional
	AppliedClass *AppliedClassStatus `json:"appliedClass,omitempty"`

	// unappliedFields lists the spec fields held back for the current
	// generation and why. Changes that merely wait for the next start are
	// not listed (see UpdatePending). When more items of a list are held
	// back than fit, the whole list (for example spec.addons) is one entry.
	// +optional
	// +listType=map
	// +listMapKey=path
	// +kubebuilder:validation:MaxItems=16
	UnappliedFields []UnappliedField `json:"unappliedFields,omitempty"`

	// platformUpdatePendingSince is when the oldest class edit or catalog
	// image update that has not reached the running server was first
	// observed. The class's lifecycle.maxUpdateDelay counts from it,
	// independently of pending changes to the server's own spec.
	// +optional
	PlatformUpdatePendingSince *metav1.Time `json:"platformUpdatePendingSince,omitempty"`

	// dataInitializedTime is when the data directory was initialized from
	// spec.bootstrap (or as a new world). After it, spec.bootstrap may be
	// removed.
	// +optional
	DataInitializedTime *metav1.Time `json:"dataInitializedTime,omitempty"`

	// phase is a coarse summary of the server state for display.
	// +optional
	Phase ServerPhase `json:"phase,omitempty"`

	// conditions describe the server state in detail. Messages are cut to
	// 1024 bytes.
	// +optional
	// +listType=map
	// +listMapKey=type
	// +kubebuilder:validation:MaxItems=16
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// addresses players can join with. With gateway exposure: each hostname the
	// gateway serves for this server, with the port of the class's Java
	// listener, or of its Bedrock listener for Bedrock Dedicated Server
	// (hostnames that lost a conflict are left out). With a LoadBalancer
	// Service: each load balancer address with the game port. Empty for NodePort
	// Services (the Routable condition names the node port) and without
	// exposure.
	// +optional
	// +listType=map
	// +listMapKey=hostname
	// +listMapKey=port
	// +kubebuilder:validation:MaxItems=64
	Addresses []ServerAddress `json:"addresses,omitempty"`

	// bedrockAddresses are addresses Bedrock players can join with, for Bedrock
	// Dedicated Server and for servers with spec.bedrock. With gateway exposure:
	// each hostname the gateway serves for this server, with the port of the
	// Bedrock listener. With a LoadBalancer Service: each load balancer address
	// with port 19132. Bedrock clients take the hostname and port separately.
	// +optional
	// +listType=map
	// +listMapKey=hostname
	// +listMapKey=port
	// +kubebuilder:validation:MaxItems=16
	BedrockAddresses []ServerAddress `json:"bedrockAddresses,omitempty"`

	// ports are where spec.ports are published, one entry per published
	// port (see the PortsExposed condition).
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=8
	Ports []PortStatus `json:"ports,omitempty"`

	// runtime the server currently runs, or ran last.
	// +optional
	Runtime *RuntimeStatus `json:"runtime,omitempty"`

	// recovery is the progress of the latest spec.recovery request.
	// +optional
	Recovery *RecoveryStatus `json:"recovery,omitempty"`

	// upgrade names the backup to go back to while an update has not accepted
	// players yet. It is removed once the server is ready, so a later failure
	// does not point to it.
	// +optional
	Upgrade *UpgradeStatus `json:"upgrade,omitempty"`

	// checkedRuntime is the last runtime that a content check resolved for a
	// selection the catalog does not list exactly. The check never touches the
	// world. runtime is the one that was applied.
	// +optional
	CheckedRuntime *CheckedRuntime `json:"checkedRuntime,omitempty"`

	// world describes the world currently in the data directory. Software
	// compatibility and downgrade checks compare against it, never against
	// the previous spec.
	// +optional
	World *WorldStatus `json:"world,omitempty"`

	// players is reported by the agent, at most once a minute when the count
	// changes. For display only.
	// +optional
	Players *PlayersStatus `json:"players,omitempty"`

	// lastReadyTime is when the server last became ready to accept players.
	// +optional
	LastReadyTime *metav1.Time `json:"lastReadyTime,omitempty"`

	// lastStopTime is when the server last stopped or went to sleep.
	// +optional
	LastStopTime *metav1.Time `json:"lastStopTime,omitempty"`

	// usage counts how much the server ran. Its counters only grow while
	// status exists; treat a decrease as a reset.
	// +optional
	Usage *UsageStatus `json:"usage,omitempty"`

	// lastTermination describes how the server process last ended when it
	// was not stopped by the operator, for example OOMKilled.
	// +optional
	LastTermination *TerminationStatus `json:"lastTermination,omitempty"`

	// question is what the game asked before it opened the world, such as
	// whether blocks of a missing mod may be removed. The world is unchanged,
	// and the server doesn't start again (phase Failed, Ready=False with
	// reason WorldQuestion) until someone decides: spec.confirmQuestion
	// accepts it, and other software, mods or world, or a new startRequest or
	// restartRequest, try again. A stopped server has none.
	// +optional
	Question *QuestionStatus `json:"question,omitempty"`

	// wake records the wake requests the operator has already acted on.
	// +optional
	Wake *WakeStatus `json:"wake,omitempty"`

	// activity is the operator's persisted view of the route's activity
	// counter, so idle time survives an operator restart. The UI can show
	// when an idle OnDemand server will sleep: changeTime plus the effective
	// idleTimeout, but not before lastReadyTime plus idleTimeout.
	// +optional
	Activity *ActivityStatus `json:"activity,omitempty"`

	// observedStartRequest is the last spec.startRequest the operator acted
	// on or recorded.
	// +optional
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^([A-Za-z0-9][A-Za-z0-9._:+-]*)?$`
	ObservedStartRequest string `json:"observedStartRequest,omitempty"`

	// observedRestartRequest is the last spec.restartRequest the operator
	// acted on or recorded.
	// +optional
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^([A-Za-z0-9][A-Za-z0-9._:+-]*)?$`
	ObservedRestartRequest string `json:"observedRestartRequest,omitempty"`

	// observedSleepRequest is the last spec.sleepRequest the operator acted
	// on or recorded.
	// +optional
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^([A-Za-z0-9][A-Za-z0-9._:+-]*)?$`
	ObservedSleepRequest string `json:"observedSleepRequest,omitempty"`

	// access lists the in-game changes to the operators and the allowlist
	// since spec.access last changed, as the server's agent reported them.
	// For display only. Empty lists mean the server matches spec.access.
	// +optional
	Access *AccessStatus `json:"access,omitempty"`

	// bedrockAccess lists the operators and the allowlist in the files of
	// Bedrock Dedicated Server, in-game changes included, as the server's
	// agent reported them. For display only.
	// +optional
	BedrockAccess *BedrockAccessStatus `json:"bedrockAccess,omitempty"`

	// storage reports the data volume.
	// +optional
	Storage *StorageStatus `json:"storage,omitempty"`

	// lastBackup is the most recent completed backup.
	// +optional
	LastBackup *BackupReferenceStatus `json:"lastBackup,omitempty"`

	// nextScheduledBackupTime is when the next scheduled backup is due.
	// +optional
	NextScheduledBackupTime *metav1.Time `json:"nextScheduledBackupTime,omitempty"`
}

// AccessStatus describes how the server's operators and allowlist differ
// from spec.access after in-game changes (/op, /deop, /whitelist). The
// runtime re-asserts spec.access only when it changes; until then these
// changes stand on the server. Entries the agent could not read as a valid
// UUID, name or level are left out and counted in invalid.
type AccessStatus struct {
	// operatorsAdded are operators on the server that spec.access does not
	// list, or lists at another level or bypassesPlayerLimit.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=32
	OperatorsAdded []ServerOperator `json:"operatorsAdded,omitempty"`

	// operatorsRemoved are operators spec.access lists that are no longer
	// operators on the server.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=64
	OperatorsRemoved []Player `json:"operatorsRemoved,omitempty"`

	// playersAdded are players on the server's allowlist that
	// spec.access.allowlist does not list.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=32
	PlayersAdded []Player `json:"playersAdded,omitempty"`

	// playersRemoved are players spec.access.allowlist lists that are no
	// longer on the server's allowlist. A name the agent never resolved to
	// a UUID is never reported removed.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=256
	PlayersRemoved []Player `json:"playersRemoved,omitempty"`

	// allowlistEnabled is whether the server's allowlist is on, set only
	// when it differs from spec.access.allowlist.enabled.
	// +optional
	AllowlistEnabled *bool `json:"allowlistEnabled,omitempty"`

	// moreAdded counts additions left out of operatorsAdded and playersAdded
	// because the lists are full.
	// +optional
	// +kubebuilder:validation:Minimum=0
	MoreAdded int32 `json:"moreAdded,omitempty"`

	// invalid counts entries left out because their UUID, name or level is
	// not valid.
	// +optional
	// +kubebuilder:validation:Minimum=0
	Invalid int32 `json:"invalid,omitempty"`

	// generation is the access generation the agent last asserted the lists
	// from: the metadata.generation at which spec.access last changed.
	// +required
	// +kubebuilder:validation:Minimum=0
	Generation int64 `json:"generation"`

	// observedTime is when the operator read this report from the agent.
	// +required
	ObservedTime metav1.Time `json:"observedTime"`
}

// BedrockAccessStatus is what Bedrock Dedicated Server itself lists. It
// stays while the server is stopped or asleep.
type BedrockAccessStatus struct {
	// applied is whether the server took over the current
	// spec.bedrockAccess, and true without one.
	// +required
	Applied bool `json:"applied"`

	// operators of the server. Their name is only known while they are on
	// the allowlist.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=64
	Operators []BedrockAccount `json:"operators,omitempty"`

	// allowlist is who may join, also while it is off. An entry without a
	// xuid waits for that player's first join.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=256
	Allowlist []BedrockAccount `json:"allowlist,omitempty"`

	// more counts entries left out because a list is full or their xuid or
	// name is not valid.
	// +optional
	// +kubebuilder:validation:Minimum=0
	More int32 `json:"more,omitempty"`

	// generation is the access generation the agent last asserted the lists
	// from, 0 for a server that never had spec.bedrockAccess.
	// +required
	// +kubebuilder:validation:Minimum=0
	Generation int64 `json:"generation"`

	// observedTime is when the operator read this report from the agent.
	// +required
	ObservedTime metav1.Time `json:"observedTime"`
}

// BedrockAccount is an Xbox account in a BedrockAccessStatus.
type BedrockAccount struct {
	// xuid of the account.
	// +optional
	XUID XUID `json:"xuid,omitempty"`

	// name of the account.
	// +optional
	Name Gamertag `json:"name,omitempty"`
}

// AppliedClassStatus identifies a MinecraftServerClass revision.
type AppliedClassStatus struct {
	// name of the class.
	// +required
	Name ObjectName `json:"name"`

	// uid of the class, so a deleted and recreated class of the same name is
	// recognized.
	// +required
	UID UID `json:"uid"`

	// generation is the class's metadata.generation.
	// +required
	// +kubebuilder:validation:Minimum=0
	Generation int64 `json:"generation"`
}

// WorldStatus describes the world in a server's data directory.
type WorldStatus struct {
	// softwareType the world was last saved with. Empty for a world that has
	// not run yet, for example right after a reset to a new world; any
	// software may then be chosen. A restore from a backup sets it from the
	// backup.
	// +optional
	SoftwareType SoftwareType `json:"softwareType,omitempty"`

	// dataVersion is the newest data version the world has been saved with.
	// A runtime with an older data version is refused.
	// +optional
	// +kubebuilder:validation:Minimum=0
	DataVersion int32 `json:"dataVersion,omitempty"`
}

// TerminationStatus describes how a server process ended.
type TerminationStatus struct {
	// reason as reported by the container runtime, for example OOMKilled or
	// Error.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	Reason string `json:"reason"`

	// exitCode of the server process. Omitted when unknown.
	// +optional
	ExitCode *int32 `json:"exitCode,omitempty"`

	// finishedAt is when the process ended.
	// +optional
	FinishedAt *metav1.Time `json:"finishedAt,omitempty"`

	// message is the container's termination message, cut to 1024
	// characters. It is for display only: plugin and mod code can write it.
	// +optional
	// +kubebuilder:validation:MaxLength=1024
	Message string `json:"message,omitempty"`
}

// QuestionStatus is a question of the game that only a person can answer.
type QuestionStatus struct {
	// id is what spec.confirmQuestion.id accepts. It covers all of message.
	// Without one, nobody can accept the question: it is incomplete, or may not
	// have come from the game.
	// +optional
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:Pattern=`^([0-9a-f]{32})?$`
	ID string `json:"id,omitempty"`

	// claimName is the volume with the world that the question is about.
	// +optional
	ClaimName ObjectName `json:"claimName,omitempty"`

	// message is everything that was asked, as the game wrote it, cut to 3072
	// characters. A list that was cut says how many lines are left out. It is
	// for display only: mods can write it.
	// +optional
	// +kubebuilder:validation:MaxLength=3072
	Message string `json:"message,omitempty"`

	// askedTime is when the game asked.
	// +optional
	AskedTime *metav1.Time `json:"askedTime,omitempty"`
}

// UnappliedField is a spec field the operator held back.
type UnappliedField struct {
	// path of the field: dot-separated field names from spec, with list
	// items selected by their map key in brackets, for example
	// "spec.storage.size" or "spec.addons[Plugin/luckperms]".
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	// +kubebuilder:validation:Pattern=`^spec(\.[A-Za-z][A-Za-z0-9]*(\[[^\]]+\])?)+$`
	Path string `json:"path"`

	// reason in CamelCase, one of the Accepted condition reasons, for
	// example StorageShrinkRejected.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^[A-Za-z]([A-Za-z0-9]*)$`
	Reason string `json:"reason"`

	// message for humans.
	// +optional
	// +kubebuilder:validation:MaxLength=256
	Message string `json:"message,omitempty"`

	// effectiveValue is what applies instead, when something does: for
	// example "Always" for spec.runStrategy, "Paper 1.21.4" (type and
	// version) for spec.software, the current size for spec.storage.size,
	// "UTC" for spec.timeZone, or "Stopped" for spec.eula (the server is
	// stopped). Omitted otherwise and while the server is in phase Pending.
	// +optional
	// +kubebuilder:validation:MaxLength=256
	EffectiveValue string `json:"effectiveValue,omitempty"`
}

// UsageStatus counts how much a server ran.
type UsageStatus struct {
	// starts counts the times the server process was started, including
	// wakes and restarts after a crash.
	// +required
	// +kubebuilder:validation:Minimum=0
	Starts int64 `json:"starts"`

	// runningSeconds is the total time the server container ran, from
	// container start to exit. The operator updates it when the server stops
	// and at most every 15 minutes while it runs.
	// +required
	// +kubebuilder:validation:Minimum=0
	RunningSeconds int64 `json:"runningSeconds"`
}

// ActivityStatus records the route activity the operator observed.
type ActivityStatus struct {
	// routeUID is the UID of the MinecraftRoute the counter belongs to. A
	// different UID (a recreated route) means the counter restarted.
	// +required
	RouteUID UID `json:"routeUID"`

	// activeSequence is the value of the route's
	// status.activity.activeSequence the operator saw.
	// +required
	// +kubebuilder:validation:Minimum=0
	ActiveSequence int64 `json:"activeSequence"`

	// changeTime is when the operator first saw activeSequence at this
	// value, by its own clock.
	// +required
	ChangeTime metav1.Time `json:"changeTime"`
}

// WakeStatus ties the acknowledged wake requests to one MinecraftRoute, so
// a recreated route, whose counter starts again at zero, can still wake the
// server.
type WakeStatus struct {
	// routeUID is the UID of the MinecraftRoute the counter belongs to.
	// +required
	RouteUID UID `json:"routeUID"`

	// observedRequests is the value of that route's status.wakeRequests the
	// operator has already acted on.
	// +required
	// +kubebuilder:validation:Minimum=0
	ObservedRequests int64 `json:"observedRequests"`
}

// ServerAddress is an address players can join with.
type ServerAddress struct {
	// hostname players enter: a DNS name, or the IP address of a load
	// balancer.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Hostname string `json:"hostname"`

	// port players enter after the hostname. Java players can leave out
	// 25565. Bedrock uses the port for both TCP and UDP, normally 19132.
	// +required
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port"`
}

// PortStatus is where one of spec.ports is published.
type PortStatus struct {
	// name of the port in spec.ports.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=15
	Name string `json:"name"`

	// protocol of the port.
	// +required
	Protocol PortProtocol `json:"protocol"`

	// address clients use: the load balancer's IP address or hostname.
	// Empty for a NodePort Service (any node's address).
	// +optional
	// +kubebuilder:validation:MaxLength=253
	Address string `json:"address,omitempty"`

	// port clients use: the Service port, or the node port.
	// +required
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port"`
}

// PlayersStatus reports player activity as seen by the agent.
type PlayersStatus struct {
	// online is the number of players online.
	// +required
	// +kubebuilder:validation:Minimum=0
	Online int32 `json:"online"`

	// max is the player limit.
	// +optional
	// +kubebuilder:validation:Minimum=0
	Max int32 `json:"max,omitempty"`
}

// StorageStatus reports the data volume.
type StorageStatus struct {
	// claimName is the PersistentVolumeClaim of the data volume. It has no
	// owner reference, but the operator deletes it when the server is
	// deleted. A final backup is taken first only if
	// spec.backups.finalBackup is on, the class has a backup location and
	// the data was initialized. Deleting the namespace can skip it.
	// +optional
	ClaimName ObjectName `json:"claimName,omitempty"`

	// capacity is the current capacity of the volume.
	// +optional
	Capacity *resource.Quantity `json:"capacity,omitempty"`

	// usedBytes is the space used on the volume as reported by the agent,
	// refreshed at most every 5 minutes. For display only.
	// +optional
	// +kubebuilder:validation:Minimum=0
	UsedBytes int64 `json:"usedBytes,omitempty"`
}

// BackupReferenceStatus references a backup from a status.
type BackupReferenceStatus struct {
	// name of the MinecraftBackup.
	// +required
	Name ObjectName `json:"name"`

	// uid of the MinecraftBackup.
	// +optional
	UID UID `json:"uid,omitempty"`

	// completionTime of the backup.
	// +optional
	CompletionTime *metav1.Time `json:"completionTime,omitempty"`
}

// CheckedRuntime binds the result to the image, software and selected content.
type CheckedRuntime struct {
	// request is a hash of the image, software, modpack and addons that were
	// checked. The result is reused while it matches.
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{64}$`
	Request string `json:"request"`
	// runtime is the exact runtime the check resolved.
	Runtime RuntimeStatus `json:"runtime"`
}

// UpgradeStatus pins the automatic backup to one replacement template.
type UpgradeStatus struct {
	// backup is the backup taken before the update.
	// +required
	Backup LocalBackupReference `json:"backup"`
	// targetHash is a hash of the updated runtime and content the backup belongs
	// to.
	// +required
	// +kubebuilder:validation:MaxLength=64
	TargetHash string `json:"targetHash"`

	// attemptedContentSHA256 is the fingerprint of the updated content, set once
	// the update has started on the world without accepting players. A backup
	// taken from the stopped volume then is marked unready.
	// +optional
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{64}$`
	AttemptedContentSHA256 string `json:"attemptedContentSHA256,omitempty"`
}

// RecoveryStatus identifies the request even after the restore is collected.
type RecoveryStatus struct {
	// checkedSelection records that the operator checked the local server ZIP
	// and the selection before it created the restore.
	// +optional
	// +kubebuilder:validation:Pattern=`^[a-f0-9]{64}$`
	CheckedSelection string `json:"checkedSelection,omitempty"`
	// name of the request, from spec.recovery.name.
	// +required
	Name ObjectName `json:"name"`
	// backup the request asked for. Unset for a new world.
	// +optional
	Backup *LocalBackupReference `json:"backup,omitempty"`
	// phase of the recovery.
	// +required
	Phase OperationPhase `json:"phase"`
	// message explains the phase, for people.
	// +optional
	// +kubebuilder:validation:MaxLength=1024
	Message string `json:"message,omitempty"`
}
