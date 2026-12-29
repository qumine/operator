package v1alpha1

// Label keys the operator sets, for tools that look up a server's objects.
const (
	// LabelServerName is set by the operator on every object it creates for a
	// MinecraftServer, and on every MinecraftBackup, to the server's name.
	LabelServerName = "qumine.io/server-name"
	// LabelServerUID is set next to LabelServerName to the server's UID, so a
	// new server that reuses a name never inherits another server's objects.
	LabelServerUID = "qumine.io/server-uid"
)

// UID is the metadata.uid of a Kubernetes object.
// +kubebuilder:validation:MaxLength=36
// +kubebuilder:validation:Pattern=`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`
type UID string

// SoftwareType identifies the server distribution. Folia is Paper's
// region-threaded fork: it runs Paper plugins that declare Folia support
// and uses the same world format.
// +kubebuilder:validation:Enum=Vanilla;Paper;Purpur;Leaf;Folia;Fabric;Quilt;Forge;NeoForge;Bedrock;Pumpkin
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

// GameVersion identifies an exact game release or Bedrock server package,
// for example "1.21.4", "1.21.5-rc1" or "25w14a". Floating versions such as
// "latest" are deliberately not supported: every server runs an exact version.
// +kubebuilder:validation:MinLength=1
// +kubebuilder:validation:MaxLength=64
// +kubebuilder:validation:Pattern=`^[0-9A-Za-z][0-9A-Za-z._+-]*$`
type GameVersion string

// ServerName is the name of a MinecraftServer in the same namespace.
// It is a DNS-1035 label of at most 52 characters, because the operator uses
// it verbatim as the name of the StatefulSet and Service it creates.
// +kubebuilder:validation:MinLength=1
// +kubebuilder:validation:MaxLength=52
// +kubebuilder:validation:Pattern=`^[a-z]([-a-z0-9]*[a-z0-9])?$`
type ServerName string

// ObjectName is the name of a Kubernetes object (RFC 1123 subdomain).
// +kubebuilder:validation:MinLength=1
// +kubebuilder:validation:MaxLength=253
// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
type ObjectName string

// Checksum is a content digest in the form "<algorithm>:<lowercase hex>".
// Supported algorithms are sha256 and sha512 (Modrinth publishes sha512).
// +kubebuilder:validation:MaxLength=135
// +kubebuilder:validation:Pattern=`^(sha256:[a-f0-9]{64}|sha512:[a-f0-9]{128})$`
type Checksum string

// HTTPSURL is an absolute https URL of at most 768 characters, with a host
// and without credentials, made only of the characters RFC 3986 allows
// (anything else must be percent-encoded).
// +kubebuilder:validation:MinLength=9
// +kubebuilder:validation:MaxLength=768
// +kubebuilder:validation:Pattern=`^https://[A-Za-z0-9._~!$&'()*+,;=%:\[\]-]+([/?#][A-Za-z0-9._~!$&'()*+,;=%:@/?#\[\]-]*)?$`
// +kubebuilder:validation:XValidation:rule=`isURL(self) && size(url(self).getHostname()) > 0`,message="must be an absolute https:// URL with a host and without credentials"
type HTTPSURL string

// ArchiveURL is an HTTPSURL of up to 4096 characters. Pre-signed URLs made
// with temporary credentials carry a session token and often exceed the 768
// characters other URLs are limited to.
// +kubebuilder:validation:MinLength=9
// +kubebuilder:validation:MaxLength=4096
// +kubebuilder:validation:Pattern=`^https://[A-Za-z0-9._~!$&'()*+,;=%:\[\]-]+([/?#][A-Za-z0-9._~!$&'()*+,;=%:@/?#\[\]-]*)?$`
// +kubebuilder:validation:XValidation:rule=`isURL(self) && size(url(self).getHostname()) > 0`,message="must be an absolute https:// URL with a host and without credentials"
type ArchiveURL string

// LocalBackupReference references a MinecraftBackup in the same namespace.
type LocalBackupReference struct {
	// name of the MinecraftBackup.
	// +required
	Name ObjectName `json:"name"`

	// uid of the MinecraftBackup. The operator refuses a backup with the
	// same name but a different UID, for example one that was deleted and
	// recreated after this reference was written.
	// +required
	UID UID `json:"uid"`
}

// DataSource describes where the contents of a server's data directory come
// from. Exactly one field must be set.
// +kubebuilder:validation:XValidation:rule=`[has(self.newWorld), has(self.backup), has(self.archive)].filter(x, x).size() == 1`,message="exactly one of newWorld, backup or archive must be set"
type DataSource struct {
	// newWorld starts from an empty data directory and lets the server
	// generate a new world with the given settings.
	// +optional
	NewWorld *NewWorld `json:"newWorld,omitempty"`

	// backup restores a completed MinecraftBackup from the same namespace.
	// Its world must be compatible with the server's spec.software (see
	// MinecraftRestore).
	// +optional
	Backup *LocalBackupReference `json:"backup,omitempty"`

	// archive downloads and extracts an archive (.zip, .tar.gz or .tar.zst)
	// with the server's data directory at its root, the layout of a backup
	// download. A zstd window over 32 MiB ("zstd --long", "--ultra -21" or
	// "-22") is refused. The download runs in the server's own Pod, under
	// its network policy.
	// +optional
	Archive *ArchiveSource `json:"archive,omitempty"`
}

// NewWorld holds world generation settings.
type NewWorld struct {
	// seed for world generation. When omitted, the server picks a random
	// seed. Numeric seeds are used as is; any other string is hashed by the
	// server, as in vanilla.
	// +optional
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:XValidation:rule=`!self.matches('[\\x00-\\x1f\\x7f]')`,message="must not contain control characters"
	Seed string `json:"seed,omitempty"`

	// levelType is the namespaced world preset id, for example
	// "minecraft:normal", "minecraft:flat", "minecraft:large_biomes" or
	// "minecraft:amplified". When omitted, the game's default
	// (minecraft:normal) applies.
	// +optional
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^[a-z0-9_.-]+:[a-z0-9_./-]+$`
	LevelType string `json:"levelType,omitempty"`

	// generatorSettings is the JSON generator configuration used by flat and
	// custom level types, on a single line.
	// +optional
	// +kubebuilder:validation:MaxLength=8192
	// +kubebuilder:validation:XValidation:rule=`!self.matches('[\\x00-\\x1f\\x7f]')`,message="must not contain control characters"
	GeneratorSettings string `json:"generatorSettings,omitempty"`

	// generateStructures controls whether structures such as villages are
	// generated. When omitted, the game's default (true) applies.
	// +optional
	GenerateStructures *bool `json:"generateStructures,omitempty"`
}

// ArchiveSource is a remote archive verified by checksum before extraction.
type ArchiveSource struct {
	// url of the archive, typically a pre-signed URL.
	// +required
	URL ArchiveURL `json:"url"`

	// checksum of the archive. Extraction is refused on mismatch.
	// +required
	Checksum Checksum `json:"checksum"`
}

// RuntimeStatus records the runtime a server, backup or restore was resolved
// to. Image is always digest-pinned so restarts are reproducible.
type RuntimeStatus struct {
	// type of the server software.
	// +optional
	Type SoftwareType `json:"type,omitempty"`

	// version of the game.
	// +optional
	Version GameVersion `json:"version,omitempty"`

	// image is the digest-pinned runtime image.
	// +optional
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:Pattern=`^[\x21-\x3f\x41-\x7e]+@sha256:[a-f0-9]{64}$`
	Image string `json:"image,omitempty"`

	// dataVersion is the world data version written by this runtime
	// (Minecraft's DataVersion). Worlds can be upgraded but never downgraded.
	// +optional
	// +kubebuilder:validation:Minimum=0
	DataVersion int32 `json:"dataVersion,omitempty"`

	// loaderVersion is the mod loader version of a Fabric, Quilt, Forge or
	// NeoForge runtime, from a catalog entry or a checked selection.
	// +optional
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^[0-9A-Za-z][0-9A-Za-z._+-]*$`
	LoaderVersion string `json:"loaderVersion,omitempty"`
	// build of the server software: the one the catalog entry names, if any, or
	// the one a content check resolved.
	// +optional
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^[0-9A-Za-z][0-9A-Za-z._+-]*$`
	Build string `json:"build,omitempty"`
	// installSHA256 is the checksum of the installation a content check
	// resolved. Unset for a selection taken from the catalog as it is.
	// +optional
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{64}$`
	InstallSHA256 string `json:"installSHA256,omitempty"`
}

// SameInstallation reports whether other is the same runtime as rs apart from
// the image digest. The game, loader, build, world data version and resolved
// installation checksum must all match; only the digest-pinned image may
// differ. It lets a backup be restored with its saved versions on an approved
// successor image — for example a new QuMine Server release that rebuilt the
// identical installation under a new digest — while any real difference in the
// game, loader, build or installation stays refused. Extends to each release
// with no change, since a successor is defined by matching fields, not a list.
func (rs RuntimeStatus) SameInstallation(other RuntimeStatus) bool {
	rs.Image, other.Image = "", ""
	return rs == other
}

// OperationPhase is the coarse state of a one-shot operation such as a backup
// or a restore. Conditions carry the details.
// +kubebuilder:validation:Enum=Pending;Running;Completed;Failed
type OperationPhase string

const (
	OperationPending   OperationPhase = "Pending"
	OperationRunning   OperationPhase = "Running"
	OperationCompleted OperationPhase = "Completed"
	OperationFailed    OperationPhase = "Failed"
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

// WorldPolicy guards an initialized world against an unexpected volume.
// +kubebuilder:validation:Enum=Auto;RequireExisting
type WorldPolicy string

const (
	WorldPolicyAuto            WorldPolicy = "Auto"
	WorldPolicyRequireExisting WorldPolicy = "RequireExisting"
)

// WakePolicy decides what wakes a sleeping OnDemand server.
// +kubebuilder:validation:Enum=OnJoin;OnRequest
type WakePolicy string

const (
	// WakeOnJoin wakes the server when a player tries to join, and for a new
	// startRequest.
	WakeOnJoin WakePolicy = "OnJoin"
	// WakeOnRequest wakes the server only for a new startRequest.
	WakeOnRequest WakePolicy = "OnRequest"
)

// ServerList configures the server list while Gateway cannot reach the game.
// +kubebuilder:validation:XValidation:rule=`has(self.bedrockVersion) == has(self.bedrockProtocol)`,message="set bedrockVersion and bedrockProtocol together"
type ServerList struct {
	// javaIcon is the server icon shown to Java 1.7 and newer while the server
	// is unavailable: a 64x64 PNG as a data:image/png;base64, URI. The gateway
	// leaves out an invalid image.
	// +optional
	// +kubebuilder:validation:MaxLength=24598
	// +kubebuilder:validation:Pattern="^data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAEAAAABA[A-Za-z0-9+/]+={0,2}$"
	JavaIcon string `json:"javaIcon,omitempty"`

	// javaMaxPlayers is the player limit shown to Java 1.7 and newer while the
	// server is unavailable. It does not change the game's own limit. Zero on a
	// server overrides the class's value.
	// +optional
	// +kubebuilder:validation:Minimum=0
	JavaMaxPlayers *int32 `json:"javaMaxPlayers,omitempty"`

	// bedrockVersion is the game version shown to Bedrock players until the
	// gateway replica has a status from the server. Set it together with
	// bedrockProtocol.
	// +optional
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:Pattern="^[0-9]+([.][0-9]+)+$"
	BedrockVersion string `json:"bedrockVersion,omitempty"`

	// bedrockProtocol is the protocol number that belongs to bedrockVersion.
	// +optional
	// +kubebuilder:validation:Minimum=1
	BedrockProtocol int32 `json:"bedrockProtocol,omitempty"`
}
