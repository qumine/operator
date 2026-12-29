// Package v1 is the contract between the operator and the server runtime
// image: the files, ports and environment the runtime reads at start.
//
// The operator mounts three read-only files into the server Pod and a
// writable data volume:
//
//	$QUMINE_CONFIG (ConfigPath)
//	    Config, as JSON. Fixed for the Pod's life.
//	$QUMINE_ACCESS (AccessPath)
//	    Access, as JSON. Updated in place; the agent applies changes
//	    without a restart.
//	$QUMINE_AGENT_TOKEN_FILE (AgentTokenPath)
//	    The bearer token the agent requires on its API (see package agent/v1).
//	$QUMINE_DATA (DataPath)
//	    The server's working directory: worlds, server.properties, plugins/,
//	    config/.
//
// The root filesystem is read-only; /tmp is writable. The process runs as
// RunAsUser. The config file may contain fields this version does not know
// (for example the operator's own Pod settings); readers must ignore them.
//
// The types are the runtime's own: the operator maps the qumine.io resources
// to them, so a new CRD version does not change them.
package v1

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Ports of the server container.
const (
	// GamePort is where the Minecraft server listens (server-port).
	GamePort = 25565
	// AgentPort is where the agent's HTTP API listens.
	AgentPort = 8080
	// BedrockPort is the Bedrock Dedicated Server port. With spec.bedrock a
	// translator (Geyser) listens there, or Pumpkin itself: signaling over
	// TCP and NetherNet (WebRTC) media over UDP.
	BedrockPort = 19132
)

// Paths and environment variables.
const (
	DataPath       = "/data"
	ConfigDir      = "/etc/qumine/config"
	ConfigPath     = ConfigDir + "/config.json"
	AccessDir      = "/etc/qumine/access"
	AccessPath     = AccessDir + "/access.json"
	AgentTokenDir  = "/etc/qumine/agent"
	AgentTokenPath = AgentTokenDir + "/token"
	// JobDir holds the request of a one-shot agent Job (see agent/v1).
	JobDir = "/etc/qumine/job"

	EnvPackImports = "QUMINE_PACK_IMPORTS"
	PackImports    = "/imports"

	EnvConfig          = "QUMINE_CONFIG"
	EnvAccess          = "QUMINE_ACCESS"
	EnvData            = "QUMINE_DATA"
	EnvAgentTokenFile  = "QUMINE_AGENT_TOKEN_FILE"
	EnvDownloadProxy   = "QUMINE_DOWNLOAD_PROXY"
	EnvBedrockPublicIP = "QUMINE_BEDROCK_PUBLIC_IP"

	// RunAsUser is the user and group the runtime image runs as.
	RunAsUser = 10001
)

// Config is everything a server starts from.
type Config struct {
	// Runtime is the resolved image, software and data version.
	Runtime Runtime      `json:"runtime"`
	Server  ServerConfig `json:"server"`
}

// Runtime is the digest-pinned image a server runs.
type Runtime struct {
	Type    SoftwareType `json:"type,omitempty"`
	Version string       `json:"version,omitempty"`
	Image   string       `json:"image,omitempty"`
	// DataVersion is the world data version (Minecraft's DataVersion) the
	// image writes.
	DataVersion int32 `json:"dataVersion,omitempty"`
	// LoaderVersion is the mod loader version a Fabric, Quilt, Forge or NeoForge
	// release installs. Empty for other types, and then left out, so the
	// config of a server without a loader does not change.
	LoaderVersion string `json:"loaderVersion,omitempty"`
	// Build identifies a particular upstream server build, where applicable.
	Build string `json:"build,omitempty"`
	// Resolve lets the agent use verified upstream Java releases. A managed
	// deployment clears it once the candidate has been checked and pinned.
	Resolve bool `json:"resolve,omitempty"`
	// InstallSHA256 comes from the trusted check Job or a supplied lock.
	// Never take this digest from the writable world.
	InstallSHA256 string `json:"installSHA256,omitempty"`
}

// SoftwareType identifies the server distribution.
type SoftwareType string

const (
	SoftwareBedrock  SoftwareType = "Bedrock"
	SoftwarePumpkin  SoftwareType = "Pumpkin"
	SoftwareVanilla  SoftwareType = "Vanilla"
	SoftwarePaper    SoftwareType = "Paper"
	SoftwarePurpur   SoftwareType = "Purpur"
	SoftwareFolia    SoftwareType = "Folia"
	SoftwareLeaf     SoftwareType = "Leaf"
	SoftwareQuilt    SoftwareType = "Quilt"
	SoftwareFabric   SoftwareType = "Fabric"
	SoftwareForge    SoftwareType = "Forge"
	SoftwareNeoForge SoftwareType = "NeoForge"
)

// Native reports whether the image launches a standalone executable.
func (s SoftwareType) Native() bool { return s == SoftwareBedrock || s == SoftwarePumpkin }

// PaperLike runtimes use the Bukkit world layout and plugin API.
func (s SoftwareType) PaperLike() bool {
	return s == SoftwarePaper || s == SoftwarePurpur || s == SoftwareFolia || s == SoftwareLeaf
}

var versionPin = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z._+-]{0,63}$`)

// ValidPin accepts a single exact version or build, including Maven
// qualifiers, without path separators, whitespace or URL parameters.
func ValidPin(s string) bool { return versionPin.MatchString(s) && s != "latest" && s != "recommended" }

// ModLoader identifies distributions that use a Minecraft mod loader.
func (s SoftwareType) ModLoader() bool {
	return s == SoftwareFabric || s == SoftwareQuilt || s == SoftwareForge || s == SoftwareNeoForge
}

var (
	forgePin     = regexp.MustCompile(`^(?:0|[1-9][0-9]{0,5})(?:\.(?:0|[1-9][0-9]{0,5})){2,3}$`)
	lwjgl3ifyPin = regexp.MustCompile(`^(?:0|[1-9][0-9]{0,5})(?:\.(?:0|[1-9][0-9]{0,5})){2}$`)
)

// Lwjgl3ify splits LoaderVersion. The mod lwjgl3ify runs Forge for Minecraft
// 1.7.10 on a current Java through a launcher of its own. A loader version such
// as 10.13.4.1614+lwjgl3ify.3.1.0 names both. Any other one comes back whole,
// with an empty version. This is the only place that reads the format, and one
// that resembles it is an error, never a normal Forge.
func (s Software) Lwjgl3ify() (forge, version string, err error) {
	if !strings.Contains(strings.ToLower(s.LoaderVersion), "lwjgl3ify") {
		return s.LoaderVersion, "", nil
	}
	forge, version, ok := strings.Cut(s.LoaderVersion, "+lwjgl3ify.")
	if !ok || s.Type != SoftwareForge || s.Version != "1.7.10" || !forgePin.MatchString(forge) || !lwjgl3ifyPin.MatchString(version) {
		return "", "", fmt.Errorf("invalid loader version %q: lwjgl3ify needs Forge for Minecraft 1.7.10 and exact versions, as in 10.13.4.1614+lwjgl3ify.3.1.0", s.LoaderVersion)
	}
	return forge, version, nil
}

// WithLwjgl3ify is the loader version that Lwjgl3ify splits.
func WithLwjgl3ify(forge, version string) string { return forge + "+lwjgl3ify." + version }

// JavaMajor selects a shared image for a game that has no bundled default.
// Resolution still checks the distributor's actual Java requirement. Keep
// the standalone chart's image selection in sync with this function.
func (s Software) JavaMajor() int {
	if s.Type.Native() {
		return 0
	}
	parts := strings.Split(s.Version, ".")
	if len(parts) < 2 || parts[0] != "1" {
		return 25
	}
	minor, _ := strconv.Atoi(parts[1])
	patch := 0
	if len(parts) > 2 {
		patch, _ = strconv.Atoi(parts[2])
	}
	switch {
	case minor < 3:
		return 0
	case s.lwjgl3ify():
		return 21
	case minor <= 16 && s.Type == SoftwareForge:
		return 8
	case minor <= 16 && s.Type.PaperLike():
		return 11
	case minor < 20 || minor == 20 && patch < 5:
		return 17
	default:
		return 21
	}
}

func (s Software) lwjgl3ify() bool {
	_, version, err := s.Lwjgl3ify()
	return err == nil && version != ""
}

// CanOpen reports whether an existing world's software family is compatible
// with this runtime. Data version downgrades are checked separately.
func (s SoftwareType) CanOpen(from SoftwareType) bool {
	if from == "" || s == from {
		return true
	}
	if s.Native() || from.Native() {
		return false
	}
	return from == SoftwareVanilla || (from.PaperLike() && s.PaperLike())
}

// Software is the server distribution and game version.
type Software struct {
	Type    SoftwareType `json:"type"`
	Version string       `json:"version"`
	// Explicit user pins win over defaults. A modpack supplies its own
	// loader when no loader was requested.
	LoaderVersion string `json:"loaderVersion,omitempty"`
	Build         string `json:"build,omitempty"`
	// BuildSHA256 authenticates a Purpur build outside the bundled pins.
	BuildSHA256 string `json:"buildSHA256,omitempty"`
}

// Paper and Purpur take a PROXY header since these builds for Minecraft
// 1.18.2. The first ones that parsed it, Paper 344 and Purpur 1627, drop a
// header without a player's address, as health checks send it. The agent and
// the route must agree on the very first byte.
var firstProxyBuilds = map[SoftwareType]int{SoftwarePaper: 360, SoftwarePurpur: 1630}

var legacyPaper = regexp.MustCompile(`^1\.(([0-9]|1[0-7])(\.|$)|18(\.1)?$)`)

// Pumpkin parses a PROXY header since its releases for Minecraft 26.4.
var legacyPumpkin = regexp.MustCompile(`^(1|26\.[0-3])(\.|$)`)

// SupportsProxyV2 reports whether the server can read a PROXY v2 header.
// Without a build it is about the newest one, which a server gets by default.
func (s Software) SupportsProxyV2() bool {
	if s.Type == SoftwarePumpkin {
		return !legacyPumpkin.MatchString(s.Version)
	}
	if build, err := strconv.Atoi(s.Build); err == nil && s.Version == "1.18.2" && build < firstProxyBuilds[s.Type] {
		return false
	}
	return s.Type.PaperLike() && !legacyPaper.MatchString(s.Version)
}

// WorldPolicy guards startup against an unexpected data volume.
type WorldPolicy string

const (
	WorldPolicyAuto            WorldPolicy = "Auto"
	WorldPolicyRequireExisting WorldPolicy = "RequireExisting"
	WorldPolicyRequireNew      WorldPolicy = "RequireNew"
)

// ServerConfig is the effective configuration of a server: the spec after
// the operator held back what the server's state cannot take.
type ServerConfig struct {
	// EULAAccepted is true when the Minecraft EULA was accepted for this
	// server; the runtime refuses to start the server otherwise.
	EULAAccepted bool        `json:"eulaAccepted"`
	WorldPolicy  WorldPolicy `json:"worldPolicy,omitempty"`
	Software     Software    `json:"software"`
	Game         Game        `json:"game"`
	// Properties are server.properties entries, or for Pumpkin the settings
	// of pumpkin.toml by their dotted key (see PumpkinPropertyName).
	Properties []Property `json:"properties,omitempty"`
	// Bedrock opens Pumpkin's own listener for Bedrock Edition. Other Java
	// servers have a translator beside them, which the runtime config omits.
	Bedrock bool    `json:"bedrock,omitempty"`
	Addons  []Addon `json:"addons,omitempty"`
	// Modpack is a Java modpack the runtime installs, on Fabric, Quilt, Forge and
	// NeoForge only.
	Modpack *Modpack `json:"modpack,omitempty"`
	// BedrockPacks are checked and activated in order for this Bedrock world.
	BedrockPacks []BedrockPack `json:"bedrockPacks,omitempty"`
	JVM          JVM           `json:"jvm"`
	// TimeZone is an IANA zone name; also set as TZ.
	TimeZone string `json:"timeZone"`
	// ProxyProtocol is what the gateway sends; V2 means the server must
	// expect a PROXY protocol v2 header on every connection.
	ProxyProtocol ProxyProtocol `json:"proxyProtocol"`
	// Bootstrap is applied only when the data directory holds no world yet.
	Bootstrap *Bootstrap `json:"bootstrap,omitempty"`
	// ConfirmQuestion accepts what Forge asked before it opened the world.
	ConfirmQuestion *QuestionConfirmation `json:"confirmQuestion,omitempty"`
	// Ports are the extra ports the server's software listens on
	// (spec.ports). Left out when empty, so the config of a server without
	// them does not change.
	Ports []Port `json:"ports,omitempty"`
	// Configs set keys in configuration files at every start, after the
	// addons are installed and before the server runs. Left out when empty.
	Configs []ConfigFile `json:"configs,omitempty"`
}

// PortProtocol is the transport protocol of a port.
type PortProtocol string

const (
	PortProtocolTCP PortProtocol = "TCP"
	PortProtocolUDP PortProtocol = "UDP"
)

// Port is an extra port the server's software listens on.
type Port struct {
	Name     string       `json:"name"`
	Protocol PortProtocol `json:"protocol"`
	Port     int32        `json:"port"`
	// AppProtocol is "http" for a port the operator's proxy forwards HTTP
	// to, else empty.
	AppProtocol string `json:"appProtocol,omitempty"`
}

// ConfigFormat is the syntax of a configuration file.
type ConfigFormat string

const (
	// ConfigFormatProperties: a .properties file; keys are set as written.
	ConfigFormatProperties ConfigFormat = "Properties"
	// ConfigFormatYAML: a .yml or .yaml file; keys are dotted paths into
	// nested maps. A value is a number only when it is a plain integer or
	// decimal (-?(0|[1-9][0-9]*)(\.[0-9]+)?), a boolean only when it is
	// true or false, and a string otherwise, quoted where YAML 1.1 would
	// read it as something else. HOCON values are typed the same way.
	ConfigFormatYAML ConfigFormat = "YAML"
	// ConfigFormatHOCON: a .conf file; only top-level keys are set.
	ConfigFormatHOCON ConfigFormat = "HOCON"
)

// ConfigFile sets keys in one configuration file. The runtime creates a
// missing file and keeps the other keys, their order and comments.
type ConfigFile struct {
	// Path is relative to the data directory; see ConfigPathAllowed.
	Path   string       `json:"path"`
	Format ConfigFormat `json:"format"`
	Set    []ConfigKey  `json:"set"`
}

// ConfigKey is one key and its value, a literal such as 24454, true or
// text.
type ConfigKey struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// Game holds the effective game settings.
type Game struct {
	MOTD       string `json:"motd,omitempty"`
	MaxPlayers int32  `json:"maxPlayers"`
	// Difficulty is Peaceful, Easy, Normal or Hard.
	Difficulty *string `json:"difficulty,omitempty"`
	// GameMode is Survival, Creative, Adventure or Spectator.
	GameMode *string `json:"gameMode,omitempty"`
	Hardcore *bool   `json:"hardcore,omitempty"`
}

// Property is a server.properties entry.
type Property struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// AddonKind determines where an addon is installed.
type AddonKind string

const (
	AddonPlugin   AddonKind = "Plugin"
	AddonDatapack AddonKind = "Datapack"
	// AddonMod is installed into mods/, on Fabric, Quilt, Forge and NeoForge.
	AddonMod AddonKind = "Mod"
)

// Addon is a file downloaded and verified at start.
type Addon struct {
	Name string    `json:"name"`
	Kind AddonKind `json:"kind"`
	URL  string    `json:"url"`
	// Checksum is "<algorithm>:<hex>" (sha256 or sha512).
	Checksum string `json:"checksum"`
}

// BedrockPack pins an archive containing one or more resource or behavior packs.
type BedrockPack struct {
	URL      string `json:"url"`
	Checksum string `json:"checksum"`
}

const ModpackServerZip = "ServerZip"

// Modpack pins one Java modpack. An omitted format selects Modrinth.
type Modpack struct {
	Format string `json:"format,omitempty"`
	URL    string `json:"url,omitempty"`
	// File is a ZIP name in the read-only imports directory.
	File string `json:"file,omitempty"`

	// Checksum is "<algorithm>:<hex>" (sha256 or sha512) of the entire archive.
	Checksum string `json:"checksum"`
	// Exclude are path.Match patterns of paths, relative to the data
	// directory, not to install.
	Exclude []string `json:"exclude,omitempty"`
}

// GarbageCollector selects the JVM garbage collector and its tuned flags.
type GarbageCollector string

const (
	GarbageCollectorG1  GarbageCollector = "G1"
	GarbageCollectorZGC GarbageCollector = "ZGC"
)

// JVM holds the effective JVM settings. With AdaptiveHeap, the agent chooses
// MaxRAMPercentage at launch. HeapPercentage remains required as the fallback
// for older agents and containers without a readable memory limit.
type JVM struct {
	GarbageCollector GarbageCollector `json:"garbageCollector"`
	HeapPercentage   int32            `json:"heapPercentage"`
	AdaptiveHeap     bool             `json:"adaptiveHeap,omitempty"`
	SystemProperties []SystemProperty `json:"systemProperties,omitempty"`
}

// QuestionConfirmation lets one start answer yes to what Forge asked. It covers
// the questions that were reported, for the files as they were, and nothing
// else. That start uses it up.
type QuestionConfirmation struct {
	// ID follows "WorldQuestion: " in the message that reported the questions.
	ID string `json:"id"`
	// Until is when it lapses if no start used it by then. None if unset.
	Until *time.Time `json:"until,omitempty"`
}

// Covers reports whether q accepts the questions with the ID at now.
func (q *QuestionConfirmation) Covers(id string, now time.Time) bool {
	return q != nil && id != "" && q.ID == id && (q.Until == nil || now.Before(*q.Until))
}

// SystemProperty is a JVM system property (-Dname=value).
type SystemProperty struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// ProxyProtocol is the PROXY protocol header the gateway sends.
type ProxyProtocol string

const (
	ProxyProtocolNone ProxyProtocol = "None"
	ProxyProtocolV2   ProxyProtocol = "V2"
)

// Bootstrap is where an empty data directory comes from. Exactly one field
// is set. A server whose data comes from a backup has none: the operator
// restores it before the server starts.
type Bootstrap struct {
	NewWorld *NewWorld `json:"newWorld,omitempty"`
	Archive  *Archive  `json:"archive,omitempty"`
}

// NewWorld holds world generation settings; empty ones leave the game's
// default.
type NewWorld struct {
	Seed               string `json:"seed,omitempty"`
	LevelType          string `json:"levelType,omitempty"`
	GeneratorSettings  string `json:"generatorSettings,omitempty"`
	GenerateStructures *bool  `json:"generateStructures,omitempty"`
}

// Archive is a remote archive of a data directory, verified by checksum
// before extraction.
type Archive struct {
	URL      string `json:"url"`
	Checksum string `json:"checksum"`
}

// Access is the content of the access file: operators and the allowlist.
type Access struct {
	Operators []Operator `json:"operators,omitempty"`
	Allowlist *Allowlist `json:"allowlist,omitempty"`
	// Generation is the MinecraftServer's metadata.generation when the
	// access content last changed. The runtime re-asserts the lists when it
	// changes, or when the world comes from another server, and leaves
	// in-game changes standing otherwise; 0 (the standalone chart) means
	// "re-assert on any change". Servers are told apart by the agent token,
	// so a new token re-asserts the lists at the next start. If the
	// environment names the access file, it must exist.
	Generation int64 `json:"generation,omitempty"`
	// Bedrock is for Bedrock Dedicated Server, which has none of the lists
	// above. Without it, the server's own files are left alone.
	Bedrock *BedrockAccess `json:"bedrock,omitempty"`
}

// BedrockAccess manages permissions.json and allowlist.json.
type BedrockAccess struct {
	// Operators need an XUID and a name.
	Operators []BedrockPlayer `json:"operators,omitempty"`
	// Allowlist also lets in the operators. Without it, the allow-list
	// property decides.
	Allowlist *BedrockAllowlist `json:"allowlist,omitempty"`
}

// BedrockAllowlist restricts who may join. Turning it on, or removing a
// player, kicks those online who are not on it.
type BedrockAllowlist struct {
	Enabled bool            `json:"enabled"`
	Players []BedrockPlayer `json:"players,omitempty"`
}

// BedrockPlayer is an Xbox account. Without an XUID, the first player to join
// under exactly this name is meant, and stays so after a rename.
type BedrockPlayer struct {
	XUID string `json:"xuid,omitempty"`
	Name string `json:"name"`
}

var (
	xuid     = regexp.MustCompile(`^[1-9][0-9]{0,19}$`)
	gamertag = regexp.MustCompile(`^[\p{L}\p{M}\p{N}_#'.-]([\p{L}\p{M}\p{N}_#'. -]{0,30}[\p{L}\p{M}\p{N}_#'.-])?$`)
)

// ValidXUID reports whether s is an Xbox user ID in decimal.
func ValidXUID(s string) bool { return xuid.MatchString(s) }

// ValidGamertag reports whether s can be a gamertag, with spaces, letters of
// any script and the #1234 suffix, but nothing that ends a console argument.
func ValidGamertag(s string) bool { return gamertag.MatchString(s) }

// Operator is a player with operator permissions.
type Operator struct {
	UUID                string `json:"uuid"`
	Name                string `json:"name"`
	Level               int32  `json:"level"`
	BypassesPlayerLimit bool   `json:"bypassesPlayerLimit,omitempty"`
}

// Allowlist restricts who may join the server.
type Allowlist struct {
	Enabled bool     `json:"enabled"`
	Enforce bool     `json:"enforce"`
	Players []Player `json:"players,omitempty"`
}

// Player is an allowlist entry. Without a UUID, the runtime resolves the
// name.
type Player struct {
	Name string `json:"name"`
	UUID string `json:"uuid,omitempty"`
}

// The lists repeat the CEL rules on the qumine.io/v1alpha1 ServerProperty
// and SystemProperty, which cannot refer to Go. A test in the operator
// repository checks its copy against the CEL rules.
var (
	reservedProperties = []string{
		"server-ip", "server-port", "enable-rcon", "enable-query", "enable-jmx-monitoring",
		"online-mode", "prevent-proxy-connections", "accepts-transfers", "level-name", "level-seed", "level-type",
		"generator-settings", "generate-structures", "motd", "max-players", "difficulty",
		"gamemode", "hardcore", "white-list", "enforce-whitelist",
	}
	reservedPropertyPrefixes       = []string{"rcon.", "query.", "management-server-"}
	reservedSystemPropertyPrefixes = []string{
		"minecraft.api.", "java.", "javax.", "jdk.", "sun.", "com.sun.", "user.",
		"http.", "https.", "ftp.", "socksproxy", "proxyhost", "proxyport", "proxyset",
		"log4j", "org.apache.logging.", "bundler", "paperclip.", "terminal.",
	}
	reservedSystemPropertySubstrings = []string{"worlddataversion"}
)

// ReservedProperty reports whether a server.properties key is managed by the
// operator or a typed field, so spec.properties cannot set it.
func ReservedProperty(name string) bool {
	return slices.Contains(reservedProperties, name) ||
		slices.ContainsFunc(reservedPropertyPrefixes, func(p string) bool { return strings.HasPrefix(name, p) })
}

// The Pumpkin lists repeat the CEL rule on spec.properties, as above.
var (
	pumpkinPropertyName       = regexp.MustCompile(`^[a-z0-9_-]+(\.[a-z0-9_-]+)*$`)
	reservedPumpkinProperties = []string{
		"seed", "default_level_name", "default_difficulty", "default_gamemode", "white_list", "enforce_whitelist",
		"accepts_transfers", "world.chunk.type", "commands.use_console", "commands.use_tty",
		"networking.java.enabled", "networking.java.address", "networking.java.encryption",
		"networking.java.online_mode", "networking.java.max_players", "networking.java.motd",
		"networking.bedrock.enabled", "networking.bedrock.online_mode", "networking.bedrock.max_players",
		"networking.bedrock.motd", "networking.bedrock.username_prefix", "networking.bedrock.replace_username_spaces",
	}
	reservedPumpkinPropertyPrefixes = []string{
		"networking.java.authentication.", "networking.bedrock.authentication.", "networking.bedrock.nethernet.",
		"networking.proxy.", "networking.query.", "networking.management.", "networking.lan_broadcast.",
		"logging.", "telemetry.", "update_checker.",
	}
)

// PumpkinPropertyName reports whether name is a dotted pumpkin.toml key,
// such as networking.java.view_distance.
func PumpkinPropertyName(name string) bool { return pumpkinPropertyName.MatchString(name) }

// ReservedPumpkinProperty is ReservedProperty for pumpkin.toml: listeners,
// sign-in, proxies and logging, what a typed field sets, and the chunk
// format, as Pumpkin would generate an existing world anew in another one.
func ReservedPumpkinProperty(name string) bool {
	return ReservedProperty(name) || slices.Contains(reservedPumpkinProperties, name) ||
		slices.ContainsFunc(reservedPumpkinPropertyPrefixes, func(p string) bool { return strings.HasPrefix(name, p) })
}

// ReservedSystemProperty reports whether a JVM system property is managed by
// the runtime, so spec.jvm.systemProperties cannot set it. Names are
// compared case-insensitively.
func ReservedSystemProperty(name string) bool {
	n := strings.ToLower(name)
	return slices.ContainsFunc(reservedSystemPropertyPrefixes, func(p string) bool { return strings.HasPrefix(n, p) }) ||
		slices.ContainsFunc(reservedSystemPropertySubstrings, func(s string) bool { return strings.Contains(n, s) })
}

var (
	configPathPattern = regexp.MustCompile(`^(plugins|config)(/[A-Za-z0-9_-][A-Za-z0-9._-]*)+$`)
	configExtensions  = map[ConfigFormat][]string{
		ConfigFormatProperties: {".properties"},
		ConfigFormatYAML:       {".yml", ".yaml"},
		ConfigFormatHOCON:      {".conf"},
	}
	// managedConfigPaths are files under plugins/ or config/ the runtime
	// writes itself.
	managedConfigPaths = []string{"config/paper-global.yml"}
)

// MaxConfigPathLength is the longest path a ConfigFile may have.
const MaxConfigPathLength = 128

// ConfigPathAllowed reports whether a ConfigFile may name path in format:
// the CEL rules on the qumine.io/v1alpha1 ConfigFile, repeated for the
// runtime, which checks again before it writes. A test in the operator
// repository checks its copy against the CEL rules. A path is relative to
// the data directory, under plugins/ or config/, with segments that start
// with a letter, digit, "_" or "-" (so no "." or ".." and no hidden files),
// ends in the format's extension, and is not a file the runtime manages.
func ConfigPathAllowed(path string, format ConfigFormat) bool {
	return len(path) <= MaxConfigPathLength && configPathPattern.MatchString(path) &&
		slices.ContainsFunc(configExtensions[format], func(ext string) bool { return strings.HasSuffix(path, ext) }) &&
		!slices.Contains(managedConfigPaths, path)
}
