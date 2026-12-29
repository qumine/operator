package v1alpha1

import (
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// RunStrategy decides when a server runs. The values deliberately avoid
// On/Off, which YAML 1.1 parsers (kubectl, sigs.k8s.io/yaml) read as booleans.
// +kubebuilder:validation:Enum=Always;OnDemand;Stopped
type RunStrategy string

const (
	// RunAlways keeps the server running.
	RunAlways RunStrategy = "Always"
	// RunOnDemand puts the server to sleep while no player is connected and
	// wakes it when one joins, or as wakePolicy says. It needs gateway
	// exposure.
	RunOnDemand RunStrategy = "OnDemand"
	// RunStopped stops the server. Data is kept.
	RunStopped RunStrategy = "Stopped"
)

// Difficulty of the game.
// +kubebuilder:validation:Enum=Peaceful;Easy;Normal;Hard
type Difficulty string

const (
	DifficultyPeaceful Difficulty = "Peaceful"
	DifficultyEasy     Difficulty = "Easy"
	DifficultyNormal   Difficulty = "Normal"
	DifficultyHard     Difficulty = "Hard"
)

// GameMode is the default game mode for new players.
// +kubebuilder:validation:Enum=Survival;Creative;Adventure;Spectator
type GameMode string

const (
	GameModeSurvival  GameMode = "Survival"
	GameModeCreative  GameMode = "Creative"
	GameModeAdventure GameMode = "Adventure"
	GameModeSpectator GameMode = "Spectator"
)

// AddonKind is the kind of an addon, which determines where it is installed.
// +kubebuilder:validation:Enum=Plugin;Datapack;Mod
type AddonKind string

const (
	// AddonPlugin is a Bukkit/Paper plugin, installed into plugins/.
	// Only valid for Paper, Purpur, Leaf and Folia (which only loads plugins that
	// declare folia-supported).
	AddonPlugin AddonKind = "Plugin"
	// AddonDatapack is a datapack, installed into the world's datapacks/.
	// Valid for every software type.
	AddonDatapack AddonKind = "Datapack"
	// AddonMod is a Fabric, Quilt, Forge or NeoForge mod, installed into mods/.
	// Only valid for Fabric, Quilt, Forge and NeoForge. A jar built only for
	// another loader is refused at start (AddonIncompatible).
	AddonMod AddonKind = "Mod"
)

// MinecraftServer is a single Minecraft server, for Java Edition or Bedrock
// Edition, with its own persistent world. Write its spec and read its
// status; the StatefulSet, volume, ConfigMaps, Services, NetworkPolicies and
// MinecraftRoute the operator creates for it are implementation details.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=mcs;mcserver,categories=qumine;minecraft
// +kubebuilder:printcolumn:name="Software",type=string,JSONPath=`.spec.software.type`
// +kubebuilder:printcolumn:name="Version",type=string,JSONPath=`.spec.software.version`
// +kubebuilder:printcolumn:name="Memory",type=string,JSONPath=`.spec.resources.memory`
// +kubebuilder:printcolumn:name="Run",type=string,JSONPath=`.spec.runStrategy`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Players",type=integer,JSONPath=`.status.players.online`
// +kubebuilder:printcolumn:name="Class",type=string,JSONPath=`.spec.className`,priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule=`self.metadata.name.matches('^[a-z]([-a-z0-9]*[a-z0-9])?$') && self.metadata.name.size() <= 52`,message="metadata.name must be a DNS-1035 label of at most 52 characters (it names the StatefulSet and Service)"
// +kubebuilder:validation:XValidation:rule=`!has(oldSelf.spec.bootstrap) || has(self.spec.bootstrap) || (has(oldSelf.status) && (has(oldSelf.status.dataInitializedTime) || (has(oldSelf.status.conditions) && oldSelf.status.conditions.exists(c, c.type == 'DataInitialized' && c.status == 'False' && c.reason == 'BootstrapFailed'))))`,message="spec.bootstrap can only be removed after the data directory was initialized (status.dataInitializedTime) or after bootstrapping failed (DataInitialized=False, reason BootstrapFailed)"
// +kubebuilder:validation:XValidation:rule=`!has(oldSelf.spec.bootstrap) || !has(self.spec.bootstrap) || self.spec.bootstrap == oldSelf.spec.bootstrap || !has(oldSelf.status) || !has(oldSelf.status.dataInitializedTime)`,message="spec.bootstrap cannot be changed after the data directory was initialized"
type MinecraftServer struct {
	metav1.TypeMeta `json:",inline"`
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// spec is the desired state of the server. runStrategy, idleTimeout,
	// wakePolicy, hostnames, access, backups, serverList, messages,
	// stoppedMessage and storage growth apply live, and withdrawing eula
	// acceptance stops a running server. Changing bedrock can restart a
	// running server. A change to ports opens or closes them at once, but the
	// server only listens on a new port from its next start. Other changes
	// wait for the next start (UpdatePending) or a new restartRequest, so
	// they never interrupt players. What the server's actual state cannot
	// take is held back and listed in status.unappliedFields.
	// +required
	Spec MinecraftServerSpec `json:"spec"`

	// status is the observed state of the server.
	// +optional
	Status MinecraftServerStatus `json:"status,omitempty"`
}

// QuestionConfirmation accepts a question of the game, as status.question has
// it.
type QuestionConfirmation struct {
	// id is status.question.id.
	// +required
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{32}$`
	ID string `json:"id"`

	// claimName is status.question.claimName. The confirmation counts for the
	// world on that volume alone: a restore brings another one.
	// +required
	ClaimName ObjectName `json:"claimName"`

	// until is when the confirmation lapses if no start used it by then. By
	// default it doesn't.
	// +optional
	Until *metav1.Time `json:"until,omitempty"`
}

// MinecraftServerSpec is the desired state of a MinecraftServer.
// Its size limits are budgeted in api/test/ssa_test.go.
// +kubebuilder:validation:XValidation:rule=`!has(self.addons) || self.addons.all(a, a.kind != 'Plugin' || self.software.type in ['Paper', 'Purpur', 'Leaf', 'Folia'])`,message="plugins require Paper, Purpur, Leaf or Folia"
// +kubebuilder:validation:XValidation:rule=`!has(self.addons) || self.addons.all(a, a.kind != 'Mod' || self.software.type in ['Fabric', 'Quilt', 'Forge', 'NeoForge'])`,message="mods require Fabric, Quilt, Forge or NeoForge"
// +kubebuilder:validation:XValidation:rule=`!has(self.blueMap) || self.software.type == 'Vanilla'`,message="blueMap is for Vanilla. Install the BlueMap plugin or mod as an addon instead"
// +kubebuilder:validation:XValidation:rule=`!has(self.blueMap) || !has(self.ports) || self.ports.all(p, p.port != 8100 && p.name != 'map')`,message="port 8100 and the name map are reserved when blueMap is set"
// +kubebuilder:validation:XValidation:rule=`!has(self.bedrockPacks) || size(self.bedrockPacks)==0 || self.software.type=='Bedrock'`,message="bedrockPacks requires the Bedrock Dedicated Server"
// +kubebuilder:validation:XValidation:rule=`!has(self.modpack) || self.software.type in ['Fabric', 'Quilt', 'Forge', 'NeoForge']`,message="modpacks require Fabric, Quilt, Forge or NeoForge"
// +kubebuilder:validation:XValidation:rule=`!has(self.modpack) || !has(self.modpack.format) || self.modpack.format != 'ServerZip' || (has(self.software.loaderVersion) && !(self.software.loaderVersion in ['latest', 'recommended']))`,message="ServerZip requires an exact software.loaderVersion"
// +kubebuilder:validation:XValidation:rule=`!has(self.bootstrap) || has(oldSelf.bootstrap)`,message="bootstrap can only be set when the server is created. Use a MinecraftRestore to replace the data of an existing server"
// +kubebuilder:validation:XValidation:rule=`(!has(self.bedrock) && self.software.type != 'Bedrock') || !has(self.ports) || self.ports.all(p, p.port != 19132)`,message="port 19132 is reserved when Bedrock is enabled"
// +kubebuilder:validation:XValidation:rule=`!(self.software.type in ['Bedrock','Pumpkin']) || ((!has(self.addons) || size(self.addons)==0) && (!has(self.configs) || size(self.configs)==0))`,message="native servers cannot use Java addons and configs"
// +kubebuilder:validation:XValidation:rule=`self.software.type != 'Bedrock' || (!has(self.bedrock) && !has(self.access))`,message="Bedrock Dedicated Server takes its players from bedrockAccess and cannot use Geyser"
// +kubebuilder:validation:XValidation:rule=`!has(self.bedrockAccess) || self.software.type == 'Bedrock'`,message="bedrockAccess requires the Bedrock Dedicated Server"
// +kubebuilder:validation:XValidation:rule=`!has(self.bedrockAccess) || !has(self.bedrockAccess.allowlist) || !has(self.properties) || self.properties.all(p, p.name != 'allow-list')`,message="bedrockAccess.allowlist replaces the allow-list property"
// +kubebuilder:validation:XValidation:rule=`self.software.type != 'Pumpkin' || !has(self.bedrock) || !has(self.bedrock.geyserURL)`,message="Pumpkin serves Bedrock players itself. Leave geyserURL and geyserChecksum out"
// +kubebuilder:validation:XValidation:rule=`!(self.software.type in ['Bedrock','Pumpkin']) || ((!has(self.jvm.heapPercentage) || self.jvm.heapPercentage == 75) && self.jvm.garbageCollector == 'G1' && (!has(self.jvm.systemProperties) || size(self.jvm.systemProperties) == 0))`,message="Bedrock and Pumpkin have no JVM settings to override"
// +kubebuilder:validation:XValidation:rule=`self.software.type != 'Bedrock' || !has(self.game) || ((!has(self.game.hardcore) || !self.game.hardcore) && (!has(self.game.gameMode) || self.game.gameMode != 'Spectator'))`,message="Bedrock supports Survival, Creative and Adventure as default modes and cannot create hardcore worlds"
// +kubebuilder:validation:XValidation:rule=`self.software.type != 'Pumpkin' || !has(self.properties) || self.properties.all(p, !(p.name in ['seed', 'default_level_name', 'default_difficulty', 'default_gamemode', 'white_list', 'enforce_whitelist', 'accepts_transfers', 'world.chunk.type', 'commands.use_console', 'commands.use_tty', 'networking.java.enabled', 'networking.java.address', 'networking.java.encryption', 'networking.java.online_mode', 'networking.java.max_players', 'networking.java.motd', 'networking.bedrock.enabled', 'networking.bedrock.online_mode', 'networking.bedrock.max_players', 'networking.bedrock.motd', 'networking.bedrock.username_prefix', 'networking.bedrock.replace_username_spaces']) && !p.name.startsWith('networking.java.authentication.') && !p.name.startsWith('networking.bedrock.authentication.') && !p.name.startsWith('networking.bedrock.nethernet.') && !p.name.startsWith('networking.proxy.') && !p.name.startsWith('networking.query.') && !p.name.startsWith('networking.management.') && !p.name.startsWith('networking.lan_broadcast.') && !p.name.startsWith('logging.') && !p.name.startsWith('telemetry.') && !p.name.startsWith('update_checker.'))`,message="a Pumpkin property is managed by the operator or by a typed field"
// +kubebuilder:validation:XValidation:rule=`self.software.type != 'Pumpkin' || !has(self.properties) || self.properties.all(p, p.name.matches('^[a-z0-9_-]+([.][a-z0-9_-]+)*$'))`,message="a Pumpkin property is a dotted pumpkin.toml key, such as networking.java.view_distance"
// +kubebuilder:validation:XValidation:rule=`!has(self.voiceChat) || !self.voiceChat || (!(self.software.type in ['Bedrock','Pumpkin','Vanilla']) && (!has(self.ports) || self.ports.all(p, p.port != 24454 && p.port != 24455 && p.name != 'voice-reg' && p.name != 'voice-udp')))`,message="shared voice requires plugin or mod software and reserves ports 24454 and 24455"
type MinecraftServerSpec struct {
	// voiceChat lets players use Simple Voice Chat through the gateway's shared
	// voice listener. It needs gateway exposure, the voice plugin or mod, and a
	// runtime image with the voice probe.
	// +optional
	VoiceChat bool `json:"voiceChat,omitempty"`

	// className is the MinecraftServerClass (infrastructure profile) the
	// server runs on. When omitted, the class annotated
	// qumine.io/is-default-class: "true" is used, so moving that annotation
	// moves such servers like a class edit. status.appliedClass shows the
	// class in effect.
	// +optional
	ClassName ObjectName `json:"className,omitempty"`

	// eula records that whoever runs this server accepted the Minecraft End
	// User License Agreement (https://aka.ms/MinecraftEULA). The server does
	// not start until it is accepted (Accepted=False, reason
	// EULANotAccepted), and withdrawing acceptance stops a running server.
	// +optional
	EULA *EULA `json:"eula,omitempty"`

	// runStrategy decides when the server runs: Always, OnDemand (sleeps while
	// idle and wakes as wakePolicy says, needs gateway exposure) or Stopped
	// (keeps the data). Defaults to Always. Automation should always set it: a
	// server-side apply that stops carrying it resets it to Always.
	// +optional
	// +kubebuilder:default=Always
	RunStrategy RunStrategy `json:"runStrategy,omitempty"`

	// idleTimeout is how long an OnDemand server may run without player
	// connections before it is put to sleep. Ignored for other run
	// strategies. Defaults to 15m.
	// +optional
	// +kubebuilder:default="15m0s"
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:XValidation:rule=`duration(self) >= duration('5m') && duration(self) <= duration('168h')`,message="idleTimeout must be between 5m and 168h"
	IdleTimeout *metav1.Duration `json:"idleTimeout,omitempty"`

	// The default repeats the nested defaults because the API server checks
	// a default against the CEL rules without applying nested defaults.

	// resources of the server container. Defaults to 2Gi of memory, one CPU
	// and 2Gi of ephemeral storage.
	// +optional
	// +kubebuilder:default={memory: "2Gi", cpu: "1", ephemeralStorage: "2Gi"}
	Resources *ServerResources `json:"resources,omitempty"`

	// software selects the game and version from the class's runtime catalog. A
	// change the world cannot take is held back: software with another world
	// format (IncompatibleSoftware) or an older version (DowngradeRejected).
	// Vanilla worlds can move to any other Java software, Paper, Purpur, Leaf
	// and Folia can replace each other, and modded worlds keep their loader.
	// Bedrock and Pumpkin each have their own format. A reset to a new world
	// accepts any software. Bedrock needs a class with a Bedrock gateway
	// listener, a LoadBalancer Service or no exposure.
	// +required
	Software Software `json:"software"`

	// recovery restores a world together with the software and content it ran
	// with. Set software, addons, modpack and bedrockPacks to that selection in
	// the same change. The operator checks the selection, takes a safety backup
	// and then replaces the volume, once per name. Keep the request unchanged
	// until status.recovery is Completed or Failed.
	// +optional
	Recovery *RecoveryRequest `json:"recovery,omitempty"`

	// hostnames players connect with through the class's gateway, for
	// example "survival.example.com": fully qualified DNS names, not IP
	// addresses, with labels of at most 63 characters. Unused with Service
	// exposure. When two routes claim a hostname, the gateway keeps it for
	// the oldest (see status.addresses and the Routable condition). An
	// OnDemand server without hostnames cannot be woken, so it does not sleep
	// (Routable=False, reason NoHostnames).
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:XValidation:rule=`self.all(h, h.contains('.') && !h.matches('^[0-9.]+$') && h.split('.').all(l, l.size() <= 63))`,message="hostnames must be fully qualified DNS names, not IP addresses, with labels of at most 63 characters"
	Hostnames []gwapiv1.PreciseHostname `json:"hostnames,omitempty"`

	// game holds the commonly used game settings; set other
	// server.properties keys through properties.
	// +optional
	Game *GameSettings `json:"game,omitempty"`

	// access manages operators and the allowlist of a Java or Pumpkin server,
	// live: listed entries are always present, entries added in game are kept,
	// and entries removed here are removed from the server.
	// +optional
	Access *Access `json:"access,omitempty"`

	// bedrockAccess manages operators and the allowlist of Bedrock Dedicated
	// Server, live and on the same terms as access. Without it, the server's
	// own files are left alone. It needs QuMine Server v0.8.0 or later; an
	// older runtime ignores it.
	// +optional
	BedrockAccess *BedrockAccess `json:"bedrockAccess,omitempty"`

	// properties are additional server.properties entries, at most 64. Keys
	// covered by a typed field, or managed by the operator (ports, RCON,
	// query, the management server, transfers and world location), are
	// rejected. On Pumpkin they set pumpkin.toml by dotted key, such as
	// networking.java.view_distance, and a removed one returns to Pumpkin's
	// default at the next start.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=64
	Properties []ServerProperty `json:"properties,omitempty"`

	// addons are plugins, mods and datapacks downloaded and verified by
	// checksum at start; removing one uninstalls it, while files uploaded
	// through the file manager are kept. Plugins require Paper, Purpur, Leaf or
	// Folia, mods require Fabric, Quilt, Forge or NeoForge, and datapacks work on
	// Java runtimes. Names are unique per kind, case-insensitively (they become
	// file names), and mod names are lower case. Install a Modrinth modpack
	// through modpack instead.
	// +optional
	// +listType=map
	// +listMapKey=kind
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=128
	// +kubebuilder:validation:XValidation:rule=`self.all(a, self.exists_one(b, b.kind == a.kind && b.name.lowerAscii() == a.name.lowerAscii()))`,message="addon names must be unique per kind (case-insensitive)"
	Addons []Addon `json:"addons,omitempty"`

	// modpack installs a pack on Fabric, Quilt, Forge or NeoForge. A Modrinth
	// pack names its loader version. A ServerZip must contain the server's mods
	// and needs software.loaderVersion. Pack configuration you edited is kept. A
	// change waits for the next start, after a backup if backups.beforeUpdate is
	// on.
	// +optional
	Modpack *Modpack `json:"modpack,omitempty"`

	// bedrockPacks installs and activates resource and behavior packs on Bedrock
	// Dedicated Server. When two packs change the same thing, the first one
	// wins.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=16
	BedrockPacks []BedrockPack `json:"bedrockPacks,omitempty"`

	// ports are extra ports the server's software listens on beside the game
	// port, at most 8, for example for voice chat (UDP) or a web map (TCP with
	// appProtocol http). Ports with appProtocol http are never published: the
	// server's namespace and the operator's proxy reach them. For the others,
	// exposure.service adds them to the server's own Service, and gateway
	// exposure gives them a separate Service if the class sets exposure.ports.
	// Otherwise only the server's namespace reaches them (status.ports,
	// PortsExposed). The container ports apply at the next start, like addons;
	// the Service follows at once, and a removed port is closed at once. Traffic
	// on them does not wake a sleeping server. Names and (protocol, port) pairs
	// are unique. Reserved are 25565 and 8080, 19132 for Bedrock, 8100 with
	// blueMap, 24454 and 24455 with voiceChat, and 9090 if the operator is
	// installed with serverMetricsNamespace.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:XValidation:rule=`self.all(p, self.exists_one(q, q.protocol == p.protocol && q.port == p.port))`,message="ports must be unique per protocol"
	Ports []ServerPort `json:"ports,omitempty"`

	// configs set keys in plugin and mod configuration files at every start,
	// after addons are installed and before the server runs: a missing file
	// is created, other keys, their order and comments are kept. Paths are
	// relative to the data directory, under plugins/ or config/, with the
	// extension of their format, and never a file the runtime manages
	// (config/paper-global.yml). At most 8 files, 16 keys and 1024
	// characters of values in all (the object size budget). A file
	// the runtime cannot edit fails the start (Ready=False, reason
	// ConfigFailed). Applies at the next start.
	// +optional
	// +listType=map
	// +listMapKey=path
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:XValidation:rule=`self.map(f, f.set.size()).sum() <= 16`,message="configs may set at most 16 keys in all"
	// +kubebuilder:validation:XValidation:rule=`self.map(f, f.set.map(k, k.value.size()).sum()).sum() <= 1024`,message="config values may have at most 1024 characters in all"
	Configs []ConfigFile `json:"configs,omitempty"`

	// bedrock starts a Geyser Standalone sidecar on a Java server. Pumpkin
	// opens its own Bedrock listener instead, without a sidecar.
	// The operator publishes TCP and UDP 19132 through the class's
	// Bedrock listener or LoadBalancer. Native Bedrock omits this field.
	// +optional
	Bedrock *Bedrock `json:"bedrock,omitempty"`

	// blueMap draws the world as a web map beside a Vanilla server from
	// Minecraft 26.1.2. It needs a runtime image from Server 0.4.0 or newer. The
	// map has no live player positions. Servers with plugins or mods install
	// BlueMap as an addon instead. The map is served on TCP port 8100, named
	// map, which the operator's proxy reaches like a spec.ports entry with
	// appProtocol http. Applies at the next start.
	// +optional
	BlueMap *BlueMap `json:"blueMap,omitempty"`

	// jvm customizes the Java virtual machine. Bedrock and Pumpkin have none and
	// accept only the defaults.
	// +optional
	// +kubebuilder:default={}
	JVM *JVM `json:"jvm,omitempty"`

	// storage customizes the data volume.
	// +optional
	// +kubebuilder:default={}
	Storage *Storage `json:"storage,omitempty"`

	// backups configures scheduled and automatic backups, which are only
	// taken when the server's class names a backup location.
	// +optional
	// +kubebuilder:default={}
	Backups *BackupPolicy `json:"backups,omitempty"`

	// bootstrap is where the data directory comes from when the server is
	// created; defaults to a new world with a random seed. It can only be set
	// at creation, corrected (for example an expired archive URL) until
	// status.dataInitializedTime is set, and removed once the data was
	// initialized or bootstrapping failed (DataInitialized=False, reason
	// BootstrapFailed).
	// +optional
	Bootstrap *DataSource `json:"bootstrap,omitempty"`

	// timeZone is the IANA time zone of the server process, for example
	// "Europe/Berlin", for log timestamps and plugins that schedule by local
	// time. Defaults to UTC. Backup schedules are always in UTC. An unknown
	// zone is held back (InvalidTimeZone) and UTC applies.
	// +optional
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^[A-Za-z][A-Za-z0-9_+-]*(/[A-Za-z0-9_+-]+)*$`
	TimeZone string `json:"timeZone,omitempty"`

	// worldPolicy guards starts of an initialized world. RequireExisting
	// makes the agent refuse to start when the saved world is missing or
	// empty, for example after a wrong volume mount. First starts and
	// new-world restores still create a world. Once it exists, the check
	// applies from the next start. Needs Server 0.3.0 or newer. Older
	// agents ignore it. Defaults to Auto, which starts without this check.
	// +optional
	WorldPolicy WorldPolicy `json:"worldPolicy,omitempty"`

	// serverList sets what the gateway shows in the server list while the server
	// is unavailable. Fields left out use the class's.
	// +optional
	ServerList *ServerList `json:"serverList,omitempty"`

	// messages are what players see while the server is unavailable (with
	// gateway exposure). Each field set here replaces the class's.
	// messages.stopped takes precedence over stoppedMessage.
	// +optional
	Messages *ClassMessages `json:"messages,omitempty"`

	// stoppedMessage replaces the class's messages.stopped while
	// runStrategy is Stopped, for example to tell players about maintenance.
	// It is an older field: prefer messages.stopped, which takes precedence
	// per field.
	// +optional
	StoppedMessage *StateMessage `json:"stoppedMessage,omitempty"`

	// wakePolicy decides what wakes a sleeping OnDemand server. With
	// OnRequest only a new startRequest does. A join gets messages.sleeping
	// instead, so scanners that try every address cannot start the server.
	// A change applies at once and never wakes, stops or restarts the
	// server. Defaults to OnJoin, which also wakes it when a player joins.
	// +optional
	WakePolicy WakePolicy `json:"wakePolicy,omitempty"`

	// startRequest wakes a sleeping OnDemand server without a player
	// joining: set it to a fresh opaque token (letters, digits and
	// . _ : + -, such as a UUID or an RFC 3339 timestamp) that differs from
	// status.observedStartRequest. While the server goes to sleep it keeps
	// the server up or wakes it again. In other states the token is recorded
	// without effect, so it is never replayed later; start a Stopped server
	// by changing runStrategy.
	// +optional
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^([A-Za-z0-9][A-Za-z0-9._:+-]*)?$`
	StartRequest string `json:"startRequest,omitempty"`

	// restartRequest restarts a starting or running server, applying
	// pending changes: set it to a fresh token in the format of startRequest
	// that differs from status.observedRestartRequest. On a Failed server it
	// retries at once with the crash-loop backoff reset; on a stopped or
	// sleeping server it is recorded without effect. Clearing it never
	// restarts anything.
	// +optional
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^([A-Za-z0-9][A-Za-z0-9._:+-]*)?$`
	RestartRequest string `json:"restartRequest,omitempty"`

	// sleepRequest puts an awake OnDemand server to sleep now instead of
	// after idleTimeout: set it to a fresh token in the format of
	// startRequest that differs from status.observedSleepRequest. The server
	// drains like an idle sleep (new joins are refused, then the process
	// saves and stops, which disconnects the players still online) and a
	// player joining afterwards wakes it, unless wakePolicy is OnRequest. It
	// waits for a backup the server's agent is capturing. In any other state
	// (another runStrategy, already asleep or going to sleep, no hostnames)
	// the token is recorded without effect, so it is never replayed later.
	// Clearing it never sleeps anything.
	// +optional
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^([A-Za-z0-9][A-Za-z0-9._:+-]*)?$`
	SleepRequest string `json:"sleepRequest,omitempty"`

	// confirmQuestion accepts what the game asked before it opened the world.
	// The server then starts, and the game removes what the question lists.
	// Make a backup first: the operator takes none for this. It covers exactly
	// what was asked, for the files as they were, and one start uses it up. If
	// the game asks more, or that start fails, the server stops again with a
	// new question.
	// +optional
	ConfirmQuestion *QuestionConfirmation `json:"confirmQuestion,omitempty"`
}

// EULA records the acceptance of the Minecraft EULA.
type EULA struct {
	// accepted must be true for the server to start.
	// +required
	Accepted bool `json:"accepted"`
}

// ServerResources are the compute resources of a server container.
// +kubebuilder:validation:XValidation:rule=`quantity(string(self.memory)).compareTo(quantity('512Mi')) >= 0`,message="memory must be at least 512Mi"
// +kubebuilder:validation:XValidation:rule=`quantity(string(self.cpu)).isGreaterThan(quantity('0'))`,message="cpu must be positive"
// +kubebuilder:validation:XValidation:rule=`!has(self.cpuLimit) || quantity(string(self.cpuLimit)).compareTo(quantity(string(self.cpu))) >= 0`,message="cpuLimit must be at least cpu"
// +kubebuilder:validation:XValidation:rule=`quantity(string(self.ephemeralStorage)).compareTo(quantity('256Mi')) >= 0`,message="ephemeralStorage must be at least 256Mi"
type ServerResources struct {
	// memory is both the memory request and limit of the server container.
	// Java runtimes size the heap from this limit. Defaults to 2Gi.
	// +optional
	// +kubebuilder:default="2Gi"
	// +kubebuilder:validation:XIntOrString
	// +kubebuilder:validation:MaxLength=32
	Memory resource.Quantity `json:"memory,omitzero"`

	// cpu is the CPU request of the server container. Defaults to 1.
	// +optional
	// +kubebuilder:default="1"
	// +kubebuilder:validation:XIntOrString
	// +kubebuilder:validation:MaxLength=32
	CPU resource.Quantity `json:"cpu,omitzero"`

	// cpuLimit is the CPU limit of the server container. Unset means no limit,
	// which avoids throttling during tick spikes.
	// +optional
	// +kubebuilder:validation:XIntOrString
	// +kubebuilder:validation:MaxLength=32
	CPULimit *resource.Quantity `json:"cpuLimit,omitempty"`

	// ephemeralStorage is both the ephemeral-storage request and limit of the
	// server container. The root filesystem is read-only; this bounds /tmp
	// and logs so a server cannot fill a node's disk. Defaults to 2Gi.
	// +optional
	// +kubebuilder:default="2Gi"
	// +kubebuilder:validation:XIntOrString
	// +kubebuilder:validation:MaxLength=32
	EphemeralStorage resource.Quantity `json:"ephemeralStorage,omitzero"`
}

// Software selects the server distribution and version.
// +kubebuilder:validation:XValidation:rule=`!has(self.buildSHA256) || (self.type == 'Purpur' && has(self.build))`,message="buildSHA256 requires a Purpur build"
// +kubebuilder:validation:XValidation:rule=`!has(self.loaderVersion) || self.type in ['Fabric','Quilt','Forge','NeoForge']`,message="loaderVersion requires a mod loader"
// +kubebuilder:validation:XValidation:rule=`!has(self.build) || self.type in ['Paper','Purpur','Leaf','Folia']`,message="build requires a Paper-family distribution"
type Software struct {
	// type of the server software.
	// +required
	Type SoftwareType `json:"type"`

	// version is an exact Minecraft version. A catalog with javaRuntimes can
	// also resolve versions it does not list, for Java software and Pumpkin.
	// +required
	Version GameVersion `json:"version"`
	// loaderVersion is the exact version of the Fabric, Quilt, Forge or NeoForge
	// loader. When omitted, a Modrinth pack's own version applies, then the
	// catalog's. For a game version the catalog does not list, the runtime image
	// picks one. A version other than the catalog's needs a catalog with
	// javaRuntimes.
	// +optional
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^[0-9A-Za-z][0-9A-Za-z._+-]*$`
	LoaderVersion string `json:"loaderVersion,omitempty"`
	// build is the exact Paper, Purpur, Leaf or Folia build, and needs a catalog
	// with javaRuntimes. When omitted, the catalog's build applies. For a game
	// version the catalog does not list, the runtime image picks the newest
	// stable build, except for Purpur, which needs build and buildSHA256.
	// +optional
	// +kubebuilder:validation:MaxLength=16
	// +kubebuilder:validation:Pattern=`^[1-9][0-9]*$`
	Build string `json:"build,omitempty"`
	// buildSHA256 is the SHA-256 of the Purpur server JAR, from a source you
	// trust. A Purpur build that the runtime image does not bundle needs it.
	// +optional
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{64}$`
	BuildSHA256 string `json:"buildSHA256,omitempty"`
}

// GameSettings are the commonly used game settings.
type GameSettings struct {
	// motd is the message shown in the multiplayer server list.
	// +optional
	MOTD *MOTD `json:"motd,omitempty"`

	// maxPlayers is the player limit. When omitted, the game's default of 20
	// applies.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=10000
	MaxPlayers *int32 `json:"maxPlayers,omitempty"`

	// difficulty of the game.
	// +optional
	Difficulty *Difficulty `json:"difficulty,omitempty"`

	// gameMode is the default game mode for new players.
	// +optional
	GameMode *GameMode `json:"gameMode,omitempty"`

	// hardcore enables hardcore mode.
	// +optional
	Hardcore *bool `json:"hardcore,omitempty"`
}

// PlayerName is a Minecraft: Java Edition username of up to 16 characters.
// A leading "." is allowed for Bedrock players joining through Geyser and
// Floodgate, whose default prefix it is; it counts toward the 16, because
// Floodgate shortens the Bedrock name so that prefix and name fit.
// +kubebuilder:validation:MinLength=1
// +kubebuilder:validation:MaxLength=16
// +kubebuilder:validation:Pattern=`^\.?[A-Za-z0-9_]+$`
type PlayerName string

// Player identifies a Minecraft account.
type Player struct {
	// name of the player: at most 16 characters, a leading "." (Floodgate)
	// included. Names are compared case-insensitively.
	// +required
	Name PlayerName `json:"name"`

	// uuid of the account in canonical lowercase form. Recommended, because
	// names can change and UUIDs cannot; required for operators. When empty,
	// the agent resolves the name with Mojang once and keeps the result, so a
	// later owner of the same name does not inherit the entry.
	// +optional
	// +kubebuilder:validation:MaxLength=36
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`
	UUID string `json:"uuid,omitempty"`
}

// ServerOperator is a player with operator permissions, keyed by UUID
// because a name can pass to someone else after its owner renames.
type ServerOperator struct {
	// uuid of the account in canonical lowercase form.
	// +required
	// +kubebuilder:validation:MaxLength=36
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`
	UUID string `json:"uuid"`

	// name of the player, for display and for the server's ops list: at
	// most 16 characters, a leading "." (Floodgate) included. Names are
	// compared case-insensitively.
	// +required
	Name PlayerName `json:"name"`

	// level is the operator permission level, from 1 to 4. Defaults to 4.
	// +optional
	// +kubebuilder:default=4
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=4
	Level int32 `json:"level,omitempty"`

	// bypassesPlayerLimit lets the operator join a full server.
	// +optional
	BypassesPlayerLimit bool `json:"bypassesPlayerLimit,omitempty"`
}

// Access manages operators and the allowlist.
type Access struct {
	// operators of the server, keyed by uuid.
	// +optional
	// +listType=map
	// +listMapKey=uuid
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:XValidation:rule=`self.all(p, self.exists_one(q, q.name.lowerAscii() == p.name.lowerAscii()))`,message="operator names must be unique (case-insensitive)"
	Operators []ServerOperator `json:"operators,omitempty"`

	// allowlist restricts who may join.
	// +optional
	Allowlist *Allowlist `json:"allowlist,omitempty"`
}

// Allowlist restricts who may join the server (white-list in server.properties).
type Allowlist struct {
	// enabled turns the allowlist on.
	// +required
	Enabled bool `json:"enabled"`

	// enforce kicks online players who are not on the allowlist when it is
	// reloaded. Defaults to true.
	// +optional
	// +kubebuilder:default=true
	Enforce *bool `json:"enforce,omitempty"`

	// players allowed to join. Operators can always join.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:XValidation:rule=`self.all(p, self.exists_one(q, q.name.lowerAscii() == p.name.lowerAscii()))`,message="allowlist names must be unique (case-insensitive)"
	// +kubebuilder:validation:XValidation:rule=`self.all(p, !has(p.uuid) || self.exists_one(q, has(q.uuid) && q.uuid == p.uuid))`,message="allowlist uuids must be unique"
	Players []Player `json:"players,omitempty"`
}

// Gamertag is the name of an Xbox account, with spaces and letters of any
// script. The server compares it exactly, capitals included.
// +kubebuilder:validation:MinLength=1
// +kubebuilder:validation:MaxLength=32
// +kubebuilder:validation:Pattern=`^[\p{L}\p{M}\p{N}_#'.-]([\p{L}\p{M}\p{N}_#'. -]{0,30}[\p{L}\p{M}\p{N}_#'.-])?$`
type Gamertag string

// XUID is an Xbox user ID in decimal.
// +kubebuilder:validation:MinLength=1
// +kubebuilder:validation:MaxLength=20
// +kubebuilder:validation:Pattern=`^[1-9][0-9]*$`
type XUID string

// BedrockAccess manages operators and the allowlist by Xbox account.
type BedrockAccess struct {
	// operators of the server, keyed by xuid. An operator removed here gets
	// the server's default role again.
	// +optional
	// +listType=map
	// +listMapKey=xuid
	// +kubebuilder:validation:MaxItems=64
	Operators []BedrockOperator `json:"operators,omitempty"`

	// allowlist restricts who may join. Without it, the allow-list property
	// decides.
	// +optional
	Allowlist *BedrockAllowlist `json:"allowlist,omitempty"`
}

// BedrockOperator is an Xbox account with operator permissions. The server
// knows operators by xuid only, which a player's first join reveals.
type BedrockOperator struct {
	// xuid of the account.
	// +required
	XUID XUID `json:"xuid"`

	// name of the account, for display and for the allowlist.
	// +required
	Name Gamertag `json:"name"`
}

// BedrockAllowlist restricts who may join. Players online who lose access
// are kicked.
type BedrockAllowlist struct {
	// enabled turns the allowlist on.
	// +required
	Enabled bool `json:"enabled"`

	// players allowed to join, besides the operators.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:XValidation:rule=`self.all(p, !has(p.xuid) || self.exists_one(q, has(q.xuid) && q.xuid == p.xuid))`,message="allowlist xuids must be unique"
	Players []BedrockPlayer `json:"players,omitempty"`
}

// BedrockPlayer identifies an Xbox account.
type BedrockPlayer struct {
	// name of the account.
	// +required
	Name Gamertag `json:"name"`

	// xuid of the account. When empty, the first player to join under
	// exactly this name is meant, and stays so after a rename.
	// +optional
	XUID XUID `json:"xuid,omitempty"`
}

// ServerProperty is a single server.properties entry. Reserved keys are
// rejected: those covered by a typed field, the network and management
// listeners (server-ip, server-port, rcon.*, query.*, management-server-*,
// enable-rcon, enable-query, enable-jmx-monitoring), the world location,
// online-mode (always true, so player names and operator rights cannot be
// spoofed), prevent-proxy-connections (always false, so logins through the
// gateway and from players on both IPv4 and IPv6 work) and accepts-transfers
// (set for the gateway's hold).
// +kubebuilder:validation:XValidation:rule=`!(self.name in ['server-ip', 'server-port', 'enable-rcon', 'enable-query', 'enable-jmx-monitoring', 'online-mode', 'prevent-proxy-connections', 'accepts-transfers', 'level-name', 'level-seed', 'level-type', 'generator-settings', 'generate-structures', 'motd', 'max-players', 'difficulty', 'gamemode', 'hardcore', 'white-list', 'enforce-whitelist']) && !self.name.startsWith('rcon.') && !self.name.startsWith('query.') && !self.name.startsWith('management-server-')`,messageExpression=`'server property "' + self.name + '" is managed by the operator or by a typed field'`
type ServerProperty struct {
	// name of the property, for example "spawn-protection".
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^[a-z0-9][a-z0-9._-]*$`
	Name string `json:"name"`

	// value of the property. Backslashes and non-ASCII characters are kept
	// as typed; control characters are rejected, so a value cannot span
	// lines.
	// +required
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:XValidation:rule=`!self.matches('[\\x00-\\x1f\\x7f]')`,message="must not contain control characters"
	Value string `json:"value"`
}

// Addon is a plugin, mod or datapack.
// +kubebuilder:validation:XValidation:rule=`self.kind != 'Mod' || self.name == self.name.lowerAscii()`,message="mod names must be lower case"
type Addon struct {
	// name identifies the addon and is its file name without the extension.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9][A-Za-z0-9._-]*$`
	Name string `json:"name"`

	// kind decides where the addon is installed: Plugin in plugins/, Mod in
	// mods/ and Datapack in the world's datapacks/.
	// +required
	Kind AddonKind `json:"kind"`

	// url the addon is downloaded from, for example a Modrinth or Hangar
	// download URL, of at most 768 characters.
	// +required
	URL HTTPSURL `json:"url"`

	// checksum of the file. The server refuses to start on mismatch.
	// +required
	Checksum Checksum `json:"checksum"`
}

// BedrockPack is a checksum-pinned .mcpack, .mcaddon or ZIP archive.
type BedrockPack struct {
	// url points at the archive. It must not contain credentials.
	// +required
	URL HTTPSURL `json:"url"`
	// checksum identifies the exact archive bytes.
	// +required
	Checksum Checksum `json:"checksum"`
}

// Modpack selects one verified Java server pack.
// +kubebuilder:validation:XValidation:rule=`has(self.url) != has(self.file)`,message="choose exactly one modpack url or file"
// +kubebuilder:validation:XValidation:rule=`!has(self.file) || (has(self.format) && self.format == 'ServerZip')`,message="modpack.file requires format ServerZip"
type Modpack struct {
	// format of the archive: Modrinth (.mrpack) or ServerZip. Defaults to
	// Modrinth.
	// +optional
	// +kubebuilder:validation:Enum=Modrinth;ServerZip
	Format string `json:"format,omitempty"`

	// url is a direct HTTPS download of the archive.
	// +optional
	URL HTTPSURL `json:"url,omitempty"`

	// file names a ZIP at the root of the class's read-only import claim.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=255
	// +kubebuilder:validation:Pattern=`^[^/\\:[:cntrl:]]+$`
	// +kubebuilder:validation:XValidation:rule=`self != '.' && self != '..'`,message="file must be a single filename"
	File string `json:"file,omitempty"`

	// checksum pins the entire archive.
	// +required
	Checksum Checksum `json:"checksum"`

	// exclude are path patterns (Go path.Match syntax, matched against the
	// path relative to the data directory, such as "mods/journeymap-*.jar"
	// or "config/xaero/*") of pack files and overrides not to install.
	// Matching files the pack installed before are uninstalled.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=64
	Exclude []ModpackPattern `json:"exclude,omitempty"`
}

// The worst-case server (api/test/ssa_test.go) has no room for patterns of 256
// characters.

// ModpackPattern is a Go path.Match pattern of a path relative to the data
// directory.
// +kubebuilder:validation:MinLength=1
// +kubebuilder:validation:MaxLength=128
// +kubebuilder:validation:Pattern=`^[A-Za-z0-9._*?\[\]^!+-][A-Za-z0-9._*?\[\]^!+/-]*$`
type ModpackPattern string

// PortProtocol is the transport protocol of a port.
// +kubebuilder:validation:Enum=TCP;UDP
type PortProtocol string

const (
	PortProtocolTCP PortProtocol = "TCP"
	PortProtocolUDP PortProtocol = "UDP"
)

// AppProtocol is the application protocol of a TCP port.
// +kubebuilder:validation:Enum=http
type AppProtocol string

const (
	// AppProtocolHTTP lets the operator's proxy forward HTTP GET and HEAD
	// requests to the port (minecraftservers/http).
	AppProtocolHTTP AppProtocol = "http"
)

// ServerPort is an extra port the server's software listens on.
// +kubebuilder:validation:XValidation:rule=`!(self.name in ['minecraft', 'agent', 'bedrock', 'bedrock-rtc'])`,message="port names minecraft, agent, bedrock and bedrock-rtc are the operator's"
// +kubebuilder:validation:XValidation:rule=`!(self.port in [25565, 8080])`,message="ports 25565 and 8080 are the game and agent ports"
// +kubebuilder:validation:XValidation:rule=`!has(self.appProtocol) || self.protocol == 'TCP'`,message="appProtocol requires protocol TCP"
type ServerPort struct {
	// name of the port, a lower-case DNS label of at most 15 characters
	// without "--" (it names the container and Service ports).
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=15
	// +kubebuilder:validation:Pattern=`^[a-z](-?[a-z0-9])*$`
	Name string `json:"name"`

	// protocol of the port.
	// +required
	Protocol PortProtocol `json:"protocol"`

	// port the software listens on, from 1024 to 65535. It is also the
	// public port wherever the exposure can keep the number (status.ports
	// has the actual one), so software can advertise its own port.
	// +required
	// +kubebuilder:validation:Minimum=1024
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port"`

	// appProtocol http lets the operator's proxy forward HTTP GET and HEAD
	// requests to this port while the server runs. Only with protocol TCP.
	// +optional
	AppProtocol AppProtocol `json:"appProtocol,omitempty"`
}

// ConfigFormat is the syntax of a configuration file.
// +kubebuilder:validation:Enum=Properties;YAML;HOCON
type ConfigFormat string

const (
	// ConfigFormatProperties is a Java .properties file; keys are set as
	// written.
	ConfigFormatProperties ConfigFormat = "Properties"
	// ConfigFormatYAML is a .yml or .yaml file; keys are dotted paths into
	// nested maps. A value is a number only when it is a plain integer or
	// decimal, a boolean only when it is true or false, and a string
	// otherwise, quoted where YAML 1.1 would read it as something else.
	ConfigFormatYAML ConfigFormat = "YAML"
	// ConfigFormatHOCON is a .conf file; only top-level keys are set.
	ConfigFormatHOCON ConfigFormat = "HOCON"
)

// ConfigFile sets keys in one configuration file.
// +kubebuilder:validation:XValidation:rule=`self.format != 'Properties' || self.path.endsWith('.properties')`,message="a Properties file must end in .properties"
// +kubebuilder:validation:XValidation:rule=`self.format != 'YAML' || self.path.endsWith('.yml') || self.path.endsWith('.yaml')`,message="a YAML file must end in .yml or .yaml"
// +kubebuilder:validation:XValidation:rule=`self.format != 'HOCON' || self.path.endsWith('.conf')`,message="a HOCON file must end in .conf"
// +kubebuilder:validation:XValidation:rule=`self.format != 'HOCON' || self.set.all(k, !k.key.contains('.'))`,message="HOCON keys must be top-level keys, without dots"
type ConfigFile struct {
	// path of the file relative to the data directory, under plugins/ or
	// config/, for example "plugins/voicechat/voicechat-server.properties".
	// Path segments start with a letter, digit, "_" or "-".
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^(plugins|config)(/[A-Za-z0-9_-][A-Za-z0-9._-]*)+$`
	// +kubebuilder:validation:XValidation:rule=`self != 'config/paper-global.yml'`,message="config/paper-global.yml is managed by the runtime"
	Path string `json:"path"`

	// format of the file.
	// +required
	Format ConfigFormat `json:"format"`

	// set are the keys to set, at least one.
	// +required
	// +listType=map
	// +listMapKey=key
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	Set []ConfigKey `json:"set"`
}

// ConfigKey is one key and its value.
type ConfigKey struct {
	// key to set: the property name (Properties), a dotted path such as
	// "bedrock.port" (YAML) or a top-level key (HOCON).
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+)*$`
	Key string `json:"key"`

	// value as a literal: 24454, true or text. YAML and HOCON files get a
	// number only for a plain integer or decimal, a boolean only for true
	// or false, and a string otherwise; Properties files get it as written.
	// Control characters are rejected.
	// +required
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:XValidation:rule=`!self.matches('[\\x00-\\x1f\\x7f]')`,message="must not contain control characters"
	Value string `json:"value"`
}

// BlueMap runs a private BlueMap process alongside Vanilla.
type BlueMap struct {
	// acceptDownload confirms that you accept Mojang's EULA, own Minecraft:
	// Java Edition and let BlueMap download the client from Mojang. BlueMap
	// draws the map with the client's textures.
	// +required
	// +kubebuilder:validation:XValidation:rule="self",message="BlueMap needs the Minecraft client. Set acceptDownload to true only if you accept Mojang's EULA and own Java Edition"
	AcceptDownload bool `json:"acceptDownload"`
}

// Bedrock starts a private Geyser Standalone process alongside Java, or
// Pumpkin's own listener, which takes neither field.
// Omit both fields to use the server image's verified default.
// +kubebuilder:validation:XValidation:rule="has(self.geyserURL) == has(self.geyserChecksum)",message="set geyserURL and geyserChecksum together"
type Bedrock struct {
	// geyserURL downloads this Geyser Standalone build from GeyserMC instead of
	// the runtime image's default. Only for Java servers, and only together with
	// geyserChecksum.
	// +optional
	// +kubebuilder:validation:Pattern=`^https://download[.]geysermc[.]org/v2/projects/geyser/versions/[0-9][0-9A-Za-z._+-]{0,63}/builds/[1-9][0-9]{0,9}/downloads/standalone$`
	GeyserURL string `json:"geyserURL,omitempty"`
	// geyserChecksum is the SHA-256 of the standalone JAR.
	// +optional
	// +kubebuilder:validation:Pattern=`^sha256:[0-9a-f]{64}$`
	GeyserChecksum string `json:"geyserChecksum,omitempty"`
}

// GarbageCollector selects the JVM garbage collector and its tuned flags.
// +kubebuilder:validation:Enum=G1;ZGC
type GarbageCollector string

const (
	// GarbageCollectorG1 is G1 with flags tuned for Minecraft servers
	// (commonly known as Aikar's flags). Best for most servers.
	GarbageCollectorG1 GarbageCollector = "G1"
	// GarbageCollectorZGC is generational ZGC. Shorter pauses at the cost of
	// more memory and CPU; suits large heaps.
	GarbageCollectorZGC GarbageCollector = "ZGC"
)

// SystemProperty is a JVM system property (-Dname=value). Names that start
// with minecraft.api., java., javax., jdk., sun., com.sun., user., http.,
// https., ftp., socksproxy, proxyhost, proxyport, proxyset, log4j,
// org.apache.logging., bundler, paperclip. or terminal., or contain
// worlddataversion, are rejected (compared case-insensitively): they would
// bypass online mode, the downgrade protection or the runtime's own
// settings. The list is best effort; isolation does not depend on it.
// +kubebuilder:validation:XValidation:rule=`!['minecraft.api.', 'java.', 'javax.', 'jdk.', 'sun.', 'com.sun.', 'user.', 'http.', 'https.', 'ftp.', 'socksproxy', 'proxyhost', 'proxyport', 'proxyset', 'log4j', 'org.apache.logging.', 'bundler', 'paperclip.', 'terminal.'].exists(p, self.name.lowerAscii().startsWith(p)) && !self.name.lowerAscii().contains('worlddataversion')`,messageExpression=`'system property "' + self.name + '" is managed by the runtime'`
type SystemProperty struct {
	// name of the property.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^[A-Za-z][A-Za-z0-9_.-]*$`
	Name string `json:"name"`

	// value of the property. Control characters are rejected.
	// +required
	// +kubebuilder:validation:MaxLength=256
	// +kubebuilder:validation:XValidation:rule=`!self.matches('[\\x00-\\x1f\\x7f]')`,message="must not contain control characters"
	Value string `json:"value"`
}

// JVM customizes the Java virtual machine. There are no free-form
// arguments: the runtime image owns the command line.
type JVM struct {
	// heapPercentage fixes the maximum Java heap as a percentage of
	// resources.memory. Omit it for adaptive sizing at startup. Older
	// runtime images use 75% when omitted.
	// +optional
	// +kubebuilder:validation:Minimum=25
	// +kubebuilder:validation:Maximum=90
	HeapPercentage int32 `json:"heapPercentage,omitempty"`

	// garbageCollector selects the garbage collector. G1 suits most servers. ZGC
	// has shorter pauses but uses more memory and CPU. Defaults to G1.
	// +optional
	// +kubebuilder:default=G1
	GarbageCollector GarbageCollector `json:"garbageCollector,omitempty"`

	// systemProperties are passed as -Dname=value, for example flags some
	// plugins read.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=32
	SystemProperties []SystemProperty `json:"systemProperties,omitempty"`
}

// Storage customizes the data volume.
type Storage struct {
	// size of the data volume. Defaults to 10Gi. Volumes only grow (the
	// StorageClass must allow expansion): a size below the volume's current size
	// is held back (StorageShrinkRejected), so a size that was never applied can
	// still be corrected. A backup to an object store cannot be larger than the
	// volume.
	// +optional
	// +kubebuilder:default="10Gi"
	// +kubebuilder:validation:XIntOrString
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:XValidation:rule=`quantity(string(self)).compareTo(quantity('1Gi')) >= 0`,message="size must be at least 1Gi"
	Size *resource.Quantity `json:"size,omitempty"`
}

// BackupPolicy configures scheduled and automatic backups.
type BackupPolicy struct {
	// schedule is a cron expression (five fields, evaluated in UTC) or a
	// predefined schedule such as "@daily"; empty disables scheduled
	// backups. A schedule the operator cannot parse is held back
	// (InvalidSchedule). A backup still running at the next slot skips it.
	// +optional
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^$|^(@(yearly|annually|monthly|weekly|daily|midnight|hourly)|[0-9A-Za-z*/,?-]+( +[0-9A-Za-z*/,?-]+){4})$`
	Schedule string `json:"schedule,omitempty"`

	// keep is the number of scheduled backups to keep; older scheduled
	// backups of this server (matched by UID) are deleted. Manual and
	// automatic backups are not counted. Defaults to 7.
	// +optional
	// +kubebuilder:default=7
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=365
	Keep *int32 `json:"keep,omitempty"`

	// beforeUpdate takes a backup before changes to software, game version,
	// build, loader, addons, modpack or Bedrock packs, provided the class
	// supports backups. Rebuilding an image with the same selection does not
	// trigger a backup. Defaults to true.
	// +optional
	// +kubebuilder:default=true
	BeforeUpdate *bool `json:"beforeUpdate,omitempty"`

	// requireBeforeUpdate holds an upgrade of an initialized world when
	// the class cannot take its backup. It takes precedence over beforeUpdate.
	// Defaults to false.
	// +optional
	RequireBeforeUpdate bool `json:"requireBeforeUpdate,omitempty"`

	// finalBackup takes a backup when the server is deleted, and keeps the
	// data volume until that backup is complete. Without a backup location in
	// the class, or before the data was initialized, the volume is deleted
	// without a backup. Deleting the namespace can also skip it. The backup
	// is kept for the class's backups.finalBackupRetention. Defaults to true.
	// +optional
	// +kubebuilder:default=true
	FinalBackup *bool `json:"finalBackup,omitempty"`
}

// MinecraftServerList is a list of MinecraftServer.
// +kubebuilder:object:root=true
type MinecraftServerList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []MinecraftServer `json:"items"`
}

// RecoveryRequest pairs a checked software selection with a world.
// +kubebuilder:validation:XValidation:rule=`has(self.backup) != (has(self.newWorld) && self.newWorld)`,message="choose a backup or a new world"
type RecoveryRequest struct {
	// name uniquely identifies this attempt and its MinecraftRestore.
	// +required
	Name ObjectName `json:"name"`
	// backup is the completed backup to restore. It must be of this server, and
	// the spec must select the software and content recorded in it.
	// +optional
	Backup *LocalBackupReference `json:"backup,omitempty"`
	// newWorld starts a new world with the selected software and content instead
	// of restoring a backup.
	// +optional
	NewWorld bool `json:"newWorld,omitempty"`
}
