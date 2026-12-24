// Package resolve decides which values of a MinecraftServer's spec take
// effect, holding back what the server's state cannot take (see "What is
// held back" in docs/maintainers/transactions.md). Before the first start
// nothing runs, so such a violation blocks the server instead.
package resolve

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	_ "time/tzdata" // time zones are validated without relying on the host

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
	runtimev1 "github.com/qumine/operator/api/runtime/v1"
)

// The CRDs default these fields; the constants cover objects written before
// a default existed.
const (
	defaultMaxPlayers      = 20
	defaultIdleTimeout     = 15 * time.Minute
	DefaultStopGracePeriod = 2 * time.Minute
	DefaultStartupTimeout  = 10 * time.Minute
	defaultTimeZone        = "UTC"
)

var (
	defaultMemory           = resource.MustParse("2Gi")
	defaultCPU              = resource.MustParse("1")
	defaultEphemeralStorage = resource.MustParse("2Gi")
	defaultStorageSize      = resource.MustParse("10Gi")
)

// Applied is everything a server Pod starts from. The StatefulSet
// references it in a ConfigMap named after its hash, so an image and its
// configuration always change together.
type Applied struct {
	runtimev1.Config
	Pod PodSettings `json:"pod"`
}

// Hash identifies an Applied. Its bytes must never change between operator
// versions: a new hash restarts servers on Immediate classes.
func (a *Applied) Hash() string {
	name, _ := a.HashAndDigest()
	return name
}

// HashAndDigest also returns the complete digest for comparing desired
// templates. The short name alone is not a unique content identifier.
func (a *Applied) HashAndDigest() (string, [sha256.Size]byte) {
	// Stream the original json.Marshal representation, including HTML
	// escaping and map order, without allocating a second full copy.
	h := sha256.New()
	if err := jsonv2.MarshalWrite(h, a, json.DefaultOptionsV1()); err != nil {
		panic(fmt.Sprintf("marshalling applied configuration: %v", err))
	}
	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	return shortHash(sum), sum
}

// HashOf is the Hash of an Applied stored as JSON, HTML-escaped or not, by
// any operator version, whatever fields that version had.
func HashOf(stored []byte) string {
	// HTMLEscape also escapes U+2028 and U+2029, both starting with 0xe2.
	if bytes.IndexByte(stored, '<') < 0 && bytes.IndexByte(stored, '>') < 0 &&
		bytes.IndexByte(stored, '&') < 0 && bytes.IndexByte(stored, 0xe2) < 0 {
		return shortHash(sha256.Sum256(stored))
	}
	var escaped bytes.Buffer
	json.HTMLEscape(&escaped, stored)
	return shortHash(sha256.Sum256(escaped.Bytes()))
}

func shortHash(sum [sha256.Size]byte) string {
	return hex.EncodeToString(sum[:5])
}

const ServerMetricsPort = 9090

// The map's web server, when spec.blueMap is set.
const (
	BlueMapPort     = 8100
	BlueMapPortName = "map"
)

// blueMapMinDataVersion is 26.1.2, the first Vanilla release in the catalog
// on Java 25, which BlueMap needs.
const blueMapMinDataVersion = 4790

// HTTPPorts are the ports that only the server's namespace and the
// operator's proxy reach.
func HTTPPorts(srv *v1alpha1.MinecraftServer) []v1alpha1.ServerPort {
	var out []v1alpha1.ServerPort
	for _, p := range srv.Spec.Ports {
		if p.AppProtocol == v1alpha1.AppProtocolHTTP && p.Protocol == v1alpha1.PortProtocolTCP {
			out = append(out, p)
		}
	}
	if srv.Spec.BlueMap != nil {
		out = append(out, v1alpha1.ServerPort{Name: BlueMapPortName, Protocol: v1alpha1.PortProtocolTCP, Port: BlueMapPort, AppProtocol: v1alpha1.AppProtocolHTTP})
	}
	return out
}

type PodSettings struct {
	PackImportClaim        string              `json:"packImportClaim,omitempty"`
	ServerMetrics          bool                `json:"serverMetrics,omitempty"`
	VoiceChat              bool                `json:"voiceChat,omitempty"`
	BlueMap                bool                `json:"blueMap,omitempty"`
	Memory                 resource.Quantity   `json:"memory"`
	CPU                    resource.Quantity   `json:"cpu"`
	CPULimit               *resource.Quantity  `json:"cpuLimit,omitempty"`
	EphemeralStorage       resource.Quantity   `json:"ephemeralStorage"`
	NodeSelector           map[string]string   `json:"nodeSelector,omitempty"`
	Tolerations            []corev1.Toleration `json:"tolerations,omitempty"`
	RuntimeClassName       string              `json:"runtimeClassName,omitempty"`
	PriorityClassName      string              `json:"priorityClassName,omitempty"`
	StopGracePeriodSeconds int64               `json:"stopGracePeriodSeconds"`
	StartupTimeoutSeconds  int64               `json:"startupTimeoutSeconds"`
	ImagePullSecret        string              `json:"imagePullSecret,omitempty"`
	CABundle               string              `json:"caBundle,omitempty"`
	DownloadProxy          string              `json:"downloadProxy,omitempty"`
	// LiveBackupTimeout is empty for the agent's own default, which images
	// before Server 0.3.0 need: they do not know the flag.
	LiveBackupTimeout string `json:"liveBackupTimeout,omitempty"`
}

// Accepted are the effective live fields the run strategy depends on.
type Accepted struct {
	RunStrategy v1alpha1.RunStrategy
	IdleTimeout metav1.Duration
}

type Input struct {
	ServerMetrics bool
	Server        *v1alpha1.MinecraftServer
	Class         *v1alpha1.MinecraftServerClass    // nil when it does not exist
	Catalog       *v1alpha1.MinecraftRuntimeCatalog // nil when it does not exist
	// ClassProblem explains a missing class.
	ClassProblem string
	// GatewayProblem blocks only classes that require gateway exposure.
	GatewayProblem string

	// Applied is what the server was last started from, nil before the
	// first start.
	Applied *Applied
	// World is the world in the data directory, nil for a new world.
	World *v1alpha1.WorldStatus
	// Initialized means the volume holds a saved world.
	Initialized bool
	// NewWorld holds the settings of the newWorld restore that created the
	// volume, which replace spec.bootstrap; nil for other volumes.
	NewWorld *v1alpha1.NewWorld
	// VolumeSize is the requested size of the existing volume, nil before
	// the volume exists.
	VolumeSize *resource.Quantity
	WorldClaim string // active claim, including replacements after a restore
	// PullSecretName and CABundleName are the copies in the server's
	// namespace, empty when there are none.
	PullSecretName  string
	CABundleName    string
	DownloadProxy   string
	DownloadMirrors map[string]string
	CatalogMirror   string
}

type Violation struct {
	Path           string
	Reason         string
	Message        string
	EffectiveValue string
}

type Result struct {
	// Blocked is set when nothing can be rendered: the class or catalog is
	// missing, or a violation occurs before the server ever ran. The
	// controller then leaves what it rendered before untouched (except that
	// runStrategy Stopped always applies).
	Blocked *Violation

	// Desired is the configuration the server should start from next.
	Desired *Applied
	// RuntimeRequest identifies the exact candidate a volume-free Job
	// must check before Desired can be applied. Empty for a concrete pin.
	RuntimeRequest string
	Accepted       Accepted
	// Hostnames are published with gateway exposure only.
	Hostnames   []string
	StorageSize resource.Quantity
	// Violations are in spec order.
	Violations []Violation
}

func Compute(in Input) Result {
	srv, class := in.Server, in.Class
	if class == nil {
		msg := in.ClassProblem
		if msg == "" {
			msg = fmt.Sprintf("MinecraftServerClass %q does not exist", srv.Spec.ClassName)
		}
		return Result{Blocked: &Violation{Path: "spec.className", Reason: v1alpha1.ServerReasonClassNotFound, Message: msg}}
	}
	if in.GatewayProblem != "" && Gateway(class) != nil {
		return Result{Blocked: &Violation{Path: "spec.className", Reason: v1alpha1.ServerReasonGatewayUnavailable, Message: in.GatewayProblem}}
	}
	if in.Catalog == nil {
		return Result{Blocked: &Violation{Path: "spec.software", Reason: v1alpha1.ServerReasonVersionNotInCatalog,
			Message: fmt.Sprintf("MinecraftRuntimeCatalog %q of class %q does not exist", class.Spec.CatalogName, class.Name)}}
	}

	var r Result
	if v := eula(in, &r); v != nil {
		r.Blocked = v
		return r
	}
	if r.Accepted.RunStrategy == "" {
		r.Accepted.RunStrategy = runStrategy(in, &r)
	}
	r.Accepted.IdleTimeout = idleTimeout(in)
	if Gateway(class) != nil {
		for _, h := range srv.Spec.Hostnames {
			r.Hostnames = append(r.Hostnames, string(h))
		}
	}

	runtime, content, blocked := software(in, &r)
	sw := content.Software
	if blocked != nil {
		r.Blocked = blocked
		return r
	}
	r.StorageSize = storageSize(in, &r)
	bootstrap := srv.Spec.Bootstrap
	if in.NewWorld != nil {
		bootstrap = &v1alpha1.DataSource{NewWorld: in.NewWorld}
	}

	cfg := runtimev1.ServerConfig{
		EULAAccepted:  srv.Spec.EULA != nil && srv.Spec.EULA.Accepted,
		Software:      sw,
		Game:          game(in),
		Properties:    propertiesOf(srv.Spec.Properties),
		Addons:        content.Addons,
		Modpack:       content.Modpack,
		BedrockPacks:  content.BedrockPacks,
		JVM:           jvm(in),
		TimeZone:      timeZone(in, &r),
		ProxyProtocol: proxyProtocol(class, sw),
		Bootstrap:     bootstrapOf(bootstrap),
		Ports:         portsOf(srv.Spec.Ports),
		Configs:       configsOf(srv.Spec.Configs),
	}
	// A first start has no world to require yet.
	if in.Initialized && srv.Spec.WorldPolicy == v1alpha1.WorldPolicyRequireExisting {
		cfg.WorldPolicy = runtimev1.WorldPolicyRequireExisting
	}
	if sw.Type.Native() {
		cfg.JVM = runtimev1.JVM{}
		if b := cfg.Bootstrap; b != nil && b.NewWorld != nil {
			if nw := b.NewWorld; nw.LevelType != "" || nw.GeneratorSettings != "" || nw.GenerateStructures != nil {
				r.Blocked = &Violation{Path: "spec.bootstrap.newWorld", Reason: v1alpha1.ServerReasonIncompatibleSoftware, Message: "native runtimes support only a seed for new worlds"}
				return r
			}
		}
	}
	pod := podSettings(srv, class, in.PullSecretName)
	if mp := content.Modpack; mp != nil && mp.File != "" {
		claim := string(class.Spec.PackImportClaim)
		if claim == "" || claim == in.WorldClaim || (srv.Status.Storage != nil && claim == string(srv.Status.Storage.ClaimName)) {
			r.Blocked = &Violation{Path: "spec.modpack.file", Reason: v1alpha1.ServerReasonContentCheckFailed, Message: "a local server ZIP requires a separate packImportClaim on the server class"}
			return r
		}
		pod.PackImportClaim = claim
	}
	if in.ServerMetrics {
		for _, p := range srv.Spec.Ports {
			if p.Port == ServerMetricsPort || p.Name == "metrics" {
				r.Blocked = &Violation{Path: "spec.ports", Reason: v1alpha1.ServerReasonUnsupportedExposure, Message: "port 9090 and the name metrics are reserved for private monitoring"}
				return r
			}
		}
		pod.ServerMetrics = true
	}
	if srv.Spec.VoiceChat {
		if Gateway(class) == nil || sw.Type.Native() {
			r.Blocked = &Violation{Path: "spec.voiceChat", Reason: v1alpha1.ServerReasonUnsupportedExposure, Message: "shared voice needs a Java server and gateway exposure"}
			return r
		}
		pod.VoiceChat = true
	}
	if srv.Spec.BlueMap != nil {
		if sw.Type != runtimev1.SoftwareVanilla || runtime.DataVersion < blueMapMinDataVersion {
			r.Blocked = &Violation{Path: "spec.blueMap", Reason: v1alpha1.ServerReasonIncompatibleSoftware, Message: "blueMap needs Vanilla 26.1.2 or newer"}
			return r
		}
		// The sidecar's mounts create directories, and an import needs an
		// empty volume. The map then starts with the next start.
		importing := !in.Initialized && cfg.Bootstrap != nil && cfg.Bootstrap.Archive != nil
		pod.BlueMap = !importing
	}
	if sw.Type == runtimev1.SoftwareBedrock {
		exposure := ServiceExposure(class)
		if gw := Gateway(class); (gw != nil && gw.BedrockListener() == nil) || (exposure != nil && exposure.Type == corev1.ServiceTypeNodePort) {
			r.Blocked = &Violation{Path: "spec.className", Reason: v1alpha1.ServerReasonUnsupportedExposure, Message: "Bedrock Dedicated Server needs a Bedrock gateway listener, a dual-protocol LoadBalancer or internal exposure"}
			return r
		}
		if arch := pod.NodeSelector[corev1.LabelArchStable]; arch != "" && arch != "amd64" {
			r.Blocked = &Violation{Path: "spec.className", Reason: v1alpha1.ServerReasonIncompatibleSoftware, Message: "Bedrock Dedicated Server needs an amd64 node"}
			return r
		}
		selector := map[string]string{corev1.LabelArchStable: "amd64"}
		maps.Copy(selector, pod.NodeSelector)
		pod.NodeSelector = selector
	}
	// Folia and native runtimes are only backed up while stopped.
	if b := class.Spec.Backups; b != nil && b.LiveBackupTimeout != nil && !sw.Type.Native() && sw.Type != runtimev1.SoftwareFolia {
		pod.LiveBackupTimeout = b.LiveBackupTimeout.Duration.String()
	}
	r.Desired = &Applied{Runtime: runtime, Server: cfg, Pod: pod}
	r.Desired.Pod.CABundle = in.CABundleName
	r.Desired.Pod.DownloadProxy = in.DownloadProxy
	// A pinned-only mirror cannot serve arbitrary upstream build URLs.
	// Select the route before making a request. Never retry via another route.
	if in.CatalogMirror != "" && !runtime.Resolve && runtime.InstallSHA256 == "" {
		r.Desired.Pod.DownloadProxy = in.CatalogMirror
	}
	// Use the effective distribution even while an incompatible upgrade
	// is held. Persist only the selected URL in the applied template.
	if mirror, ok := in.DownloadMirrors[string(sw.Type)]; ok {
		r.Desired.Pod.DownloadProxy = mirror
	}
	return r
}

func (r *Result) hold(v Violation) { r.Violations = append(r.Violations, v) }

func Gateway(class *v1alpha1.MinecraftServerClass) *v1alpha1.ExposureGateway {
	if class == nil || class.Spec.Exposure == nil {
		return nil
	}
	return class.Spec.Exposure.Gateway
}

func ServiceExposure(class *v1alpha1.MinecraftServerClass) *v1alpha1.ExposureService {
	if class == nil || class.Spec.Exposure == nil {
		return nil
	}
	return class.Spec.Exposure.Service
}

func eula(in Input, r *Result) *Violation {
	if e := in.Server.Spec.EULA; e != nil && e.Accepted {
		return nil
	}
	v := Violation{Path: "spec.eula", Reason: v1alpha1.ServerReasonEULANotAccepted,
		Message: "the server starts once the Minecraft EULA (https://aka.ms/MinecraftEULA) is accepted with spec.eula.accepted"}
	if in.Applied == nil {
		return &v
	}
	v.EffectiveValue = string(v1alpha1.RunStopped)
	r.hold(v)
	r.Accepted.RunStrategy = v1alpha1.RunStopped
	return nil
}

func runStrategy(in Input, r *Result) v1alpha1.RunStrategy {
	want := cmp.Or(in.Server.Spec.RunStrategy, v1alpha1.RunAlways)
	if want == v1alpha1.RunOnDemand && Gateway(in.Class) == nil {
		r.hold(Violation{Path: "spec.runStrategy", Reason: v1alpha1.ServerReasonSleepRequiresGateway,
			Message:        fmt.Sprintf("OnDemand needs gateway exposure, which class %q does not have; the server runs Always", in.Class.Name),
			EffectiveValue: string(v1alpha1.RunAlways)})
		return v1alpha1.RunAlways
	}
	return want
}

func idleTimeout(in Input) metav1.Duration {
	if t := in.Server.Spec.IdleTimeout; t != nil {
		return *t
	}
	return metav1.Duration{Duration: defaultIdleTimeout}
}

// SelectRuntime is the runtime the server starts from: spec.software's, or
// the applied one while spec.software is held back (held says why); starts
// is false when nothing starts until spec.software is corrected. With
// in.World nil, spec.software is not checked against a world.
func SelectRuntime(in Input) (rt v1alpha1.RuntimeStatus, held *Violation, starts bool) {
	rt, request, held := checkSoftware(in, in.Server.Spec.Software)
	if request != "" && held == nil {
		// Restore callers must never authorize a swap from a guessed
		// data version. Bootstrap resolves before creating its restore.
		return v1alpha1.RuntimeStatus{}, &Violation{Path: "spec.software", Reason: v1alpha1.ServerReasonCheckingContent, Message: "the candidate runtime must be verified before restoring a world"}, false
	}
	switch {
	case held == nil:
		return rt, nil, true
	case in.Applied == nil:
		return v1alpha1.RuntimeStatus{}, held, false
	}
	return RuntimeStatus(in.Applied.Runtime), held, true
}

// IsLegacyGeyser identifies the managed Modrinth addon from before Standalone.
func IsLegacyGeyser(a runtimev1.Addon) bool { return strings.EqualFold(a.Name, "mr-wKkoqHrH") }

func requestedContent(spec *v1alpha1.MinecraftServerSpec) runtimev1.ServerConfig {
	content := runtimev1.ServerConfig{Software: softwareOf(spec.Software), Addons: addonsOf(spec.Addons), Modpack: modpackOf(spec.Modpack)}
	if spec.Bedrock != nil {
		// Migrate the former managed Geyser plugin/mod through the usual
		// verified content update, preserving Floodgate and user files.
		content.Addons = slices.DeleteFunc(content.Addons, IsLegacyGeyser)
	}
	for _, p := range spec.BedrockPacks {
		content.BedrockPacks = append(content.BedrockPacks, runtimev1.BedrockPack{URL: string(p.URL), Checksum: string(p.Checksum)})
	}
	return content
}

// RequestedContentSHA256 identifies only the requested game and managed
// content. A caller can retain an immutable manifest before submitting it.
func RequestedContentSHA256(spec *v1alpha1.MinecraftServerSpec) string {
	return ContentSHA256(requestedContent(spec))
}

// ContentSHA256 v1 is also calculated from the template that actually opened
// a world. It excludes unrelated settings, access lists and transient URLs
// such as the bootstrap source. Addons are a map, Bedrock pack order matters.
func ContentSHA256(cfg runtimev1.ServerConfig) string {
	addons := slices.Clone(cfg.Addons)
	slices.SortFunc(addons, func(a, b runtimev1.Addon) int {
		if a.Kind == b.Kind {
			return strings.Compare(a.Name, b.Name)
		}
		return strings.Compare(string(a.Kind)+"/"+a.Name, string(b.Kind)+"/"+b.Name)
	})
	raw, _ := json.Marshal(struct {
		Software runtimev1.Software      `json:"software"`
		Addons   []runtimev1.Addon       `json:"addons,omitempty"`
		Modpack  *runtimev1.Modpack      `json:"modpack,omitempty"`
		Bedrock  []runtimev1.BedrockPack `json:"bedrock,omitempty"`
	}{cfg.Software, addons, cfg.Modpack, cfg.BedrockPacks})
	h := sha256.New()
	h.Write([]byte("qumine-content-v1\n"))
	h.Write(raw)
	return hex.EncodeToString(h.Sum(nil))
}

// SelectionSHA256 binds an installed set of content to its precise image,
// world format, loader, build and (for upstream selections) installation pin.
func SelectionSHA256(content string, rt v1alpha1.RuntimeStatus) string {
	raw, _ := json.Marshal(rt)
	return fmt.Sprintf("%x", sha256.Sum256(append([]byte(content+"\n"), raw...)))
}

// PreparedSelection binds a recovery check to its local input without
// changing the content identity recorded on backups or rollback points.
func PreparedSelection(selection, claim string) string {
	if claim == "" || selection == "" {
		return selection
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(selection+"\n"+claim)))
}

func (a *Applied) SelectionSHA256() string {
	return SelectionSHA256(ContentSHA256(a.Server), RuntimeStatus(a.Runtime))
}

// software holds the selected runtime and its game-specific content together.
func software(in Input, r *Result) (runtimev1.Runtime, runtimev1.ServerConfig, *Violation) {
	spec := &in.Server.Spec
	content := requestedContent(spec)
	rt, request, v := checkSoftware(in, spec.Software)
	if v == nil {
		r.RuntimeRequest = request
		candidate := runtimeOf(rt)
		candidate.Resolve = request != ""
		return candidate, content, nil
	}
	if in.Applied == nil {
		v.Message += "; the server stays Pending until this is corrected"
		return runtimev1.Runtime{}, content, v
	}
	prev := in.Applied
	v.EffectiveValue = fmt.Sprintf("%s %s", prev.Server.Software.Type, prev.Server.Software.Version)
	r.hold(*v)
	if !slices.Equal(content.Addons, prev.Server.Addons) {
		r.hold(Violation{Path: "spec.addons", Reason: v.Reason, Message: "held back together with spec.software"})
	}
	if !SameModpack(content.Modpack, prev.Server.Modpack) {
		r.hold(Violation{Path: "spec.modpack", Reason: v.Reason, Message: "held back together with spec.software"})
	}
	if !slices.Equal(content.BedrockPacks, prev.Server.BedrockPacks) {
		r.hold(Violation{Path: "spec.bedrockPacks", Reason: v.Reason, Message: "held back together with spec.software"})
	}
	return prev.Runtime, prev.Server, nil
}

// UpstreamImage returns the digest authorized for on-demand resolution.
// An active default grants the distribution, never a deprecated selection.
// Admission clients use the same policy as the controller. Every Pumpkin
// release runs in the native image of the catalog's own Pumpkin entry.
func UpstreamImage(cat *v1alpha1.MinecraftRuntimeCatalog, sw v1alpha1.Software) string {
	game := softwareOf(sw)
	if cat == nil || game.Type == runtimev1.SoftwareBedrock || !runtimev1.ValidPin(game.Version) {
		return ""
	}
	image := ""
	for _, e := range cat.Spec.Images {
		if e.Type != sw.Type {
			continue
		}
		if e.Version == sw.Version && e.Deprecated {
			return ""
		}
		if !e.Deprecated {
			image = e.Image
		}
	}
	if image == "" || len(cat.Spec.JavaRuntimes) == 0 {
		return ""
	}
	if game.Type == runtimev1.SoftwarePumpkin {
		return image
	}
	for _, r := range cat.Spec.JavaRuntimes {
		if int(r.JavaMajor) == game.JavaMajor() {
			return r.Image
		}
	}
	return ""
}

// checkSoftware always enforces class policy and world compatibility.
// Missing versions may be resolved only by an administrator-approved
// image, and only within a family the class already offers.
func checkSoftware(in Input, sw v1alpha1.Software) (v1alpha1.RuntimeStatus, string, *Violation) {
	var entry *v1alpha1.RuntimeImage
	for i := range in.Catalog.Spec.Images {
		if e := &in.Catalog.Spec.Images[i]; e.Type == sw.Type && e.Version == sw.Version {
			entry = e
			break
		}
	}
	same := in.Applied != nil && in.Applied.Server.Software == softwareOf(sw)
	reject := func(reason, message string) (v1alpha1.RuntimeStatus, string, *Violation) {
		return v1alpha1.RuntimeStatus{}, "", &Violation{Path: "spec.software", Reason: reason, Message: message}
	}
	if entry != nil && entry.Deprecated && !same {
		return reject(v1alpha1.ServerReasonVersionDeprecated, fmt.Sprintf("%s %s is deprecated and cannot be selected", sw.Type, sw.Version))
	}
	if w := in.World; w != nil && w.SoftwareType != "" && !CompatibleSoftware(w.SoftwareType, sw.Type) {
		return reject(v1alpha1.ServerReasonIncompatibleSoftware, fmt.Sprintf("the world was saved by %s and cannot be opened by %s without corrupting it", w.SoftwareType, sw.Type))
	}
	// A Pumpkin world records no data version to compare.
	if w := in.World; w != nil && in.Applied != nil && sw.Type == v1alpha1.SoftwarePumpkin && w.SoftwareType == sw.Type {
		if last := in.Applied.Server.Software; last.Type == runtimev1.SoftwarePumpkin && olderGame(string(sw.Version), last.Version) {
			return reject(v1alpha1.ServerReasonDowngradeRejected, fmt.Sprintf("Pumpkin %s is older than %s, which last ran the world", sw.Version, last.Version))
		}
	}
	var rt v1alpha1.RuntimeStatus
	if entry != nil {
		rt = v1alpha1.RuntimeStatus{Type: sw.Type, Version: sw.Version, Image: entry.Image, DataVersion: entry.DataVersion, LoaderVersion: entry.LoaderVersion, Build: entry.Build}
	}
	request := ""
	if entry == nil || sw.Build != "" || sw.LoaderVersion != "" && sw.LoaderVersion != rt.LoaderVersion || in.Server.Spec.Modpack != nil {
		image := UpstreamImage(in.Catalog, sw)
		switch {
		case entry == nil && same && in.Applied.Runtime.InstallSHA256 == "" && SameModpack(in.Applied.Server.Modpack, modpackOf(in.Server.Spec.Modpack)):
			// Removing a formerly bundled selection cannot silently
			// switch a working world to a newly resolved upstream build.
			rt = RuntimeStatus(in.Applied.Runtime)
		case image != "":
			rt.Type, rt.Version, rt.Image = sw.Type, sw.Version, image
			request = runtimeRequest(in, rt)
			if cached := in.Server.Status.CheckedRuntime; cached != nil && cached.Request == request && ValidSelection(sw, rt, cached.Runtime) {
				rt = cached.Runtime
				request = ""
			}
		case same && (entry == nil || entry.Deprecated) && SameModpack(in.Applied.Server.Modpack, modpackOf(in.Server.Spec.Modpack)):
			// A withdrawn default must not break an existing deployment.
			rt = RuntimeStatus(in.Applied.Runtime)
		case entry == nil:
			return reject(v1alpha1.ServerReasonVersionNotInCatalog, fmt.Sprintf("catalog %q has no image for %s %s", in.Catalog.Name, sw.Type, sw.Version))
		case sw.Build != "" || sw.LoaderVersion != "" && sw.LoaderVersion != entry.LoaderVersion:
			return reject(v1alpha1.ServerReasonVersionNotInCatalog, "the catalog does not allow that build or loader version")
		}
	}
	if w := in.World; w != nil && rt.DataVersion < w.DataVersion && (request == "" || rt.DataVersion > 0) {
		return reject(v1alpha1.ServerReasonDowngradeRejected, fmt.Sprintf("%s %s writes data version %d, older than the world's %d", sw.Type, sw.Version, rt.DataVersion, w.DataVersion))
	}
	return rt, request, nil
}

// olderGame compares release versions by their numbers.
func olderGame(a, b string) bool {
	numbers := func(v string) (out []int) {
		for part := range strings.SplitSeq(v, ".") {
			n, _ := strconv.Atoi(part)
			out = append(out, n)
		}
		return out
	}
	return slices.Compare(numbers(a), numbers(b)) < 0
}

// Ignore unrelated changes such as a new MOTD or restart request. Retry a
// failed Job on the next generation, but reuse a successful pin until one
// of the inputs changes.
func runtimeRequest(in Input, base v1alpha1.RuntimeStatus) string {
	srv := in.Server
	input := struct {
		Base     v1alpha1.RuntimeStatus
		Software v1alpha1.Software
		Pack     *v1alpha1.Modpack
		Addons   []runtimev1.Addon
		Claim    v1alpha1.ObjectName `json:",omitempty"`
	}{Base: base, Software: srv.Spec.Software, Pack: srv.Spec.Modpack}
	// Keep existing check receipts valid even when excludes are unsorted.
	if input.Pack != nil && input.Pack.Format == "Modrinth" {
		input.Pack = input.Pack.DeepCopy()
		input.Pack.Format = ""
	}
	if input.Pack != nil && input.Pack.File != "" {
		input.Claim = in.Class.Spec.PackImportClaim
	}
	input.Addons = requestedContent(&srv.Spec).Addons
	data, _ := json.Marshal(input)
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

// ValidSelection checks untrusted Job output before it can become a pin.
// The image and distribution always come from the approved request.
func ValidSelection(sw v1alpha1.Software, base, selected v1alpha1.RuntimeStatus) bool {
	family := runtimev1.SoftwareType(sw.Type)
	sum, err := hex.DecodeString(selected.InstallSHA256)
	if err != nil || len(sum) != sha256.Size || hex.EncodeToString(sum) != selected.InstallSHA256 {
		return false
	}
	if selected.Type != sw.Type || selected.Version != sw.Version || selected.Image != base.Image || selected.DataVersion < 0 || family.Native() != (selected.DataVersion == 0) || base.DataVersion > 0 && selected.DataVersion != base.DataVersion {
		return false
	}
	if sw.LoaderVersion != "" && sw.LoaderVersion != selected.LoaderVersion || sw.Build != "" && sw.Build != selected.Build {
		return false
	}
	if family.ModLoader() != (selected.LoaderVersion != "") || (family.PaperLike() || family.Native()) != (selected.Build != "") {
		return false
	}
	return (selected.LoaderVersion == "" || runtimev1.ValidPin(selected.LoaderVersion)) && (selected.Build == "" || runtimev1.ValidPin(selected.Build))
}

func CompatibleSoftware(from, to v1alpha1.SoftwareType) bool {
	return runtimev1.SoftwareType(to).CanOpen(runtimev1.SoftwareType(from))
}

func StorageSize(srv *v1alpha1.MinecraftServer) resource.Quantity {
	if s := srv.Spec.Storage; s != nil && s.Size != nil {
		return *s.Size
	}
	return defaultStorageSize
}

func storageSize(in Input, r *Result) resource.Quantity {
	want := StorageSize(in.Server)
	if cur := in.VolumeSize; cur != nil && want.Cmp(*cur) < 0 {
		r.hold(Violation{Path: "spec.storage.size", Reason: v1alpha1.ServerReasonStorageShrinkRejected,
			Message:        "volumes cannot shrink below their current size of " + cur.String(),
			EffectiveValue: cur.String()})
		return *cur
	}
	return want
}

func game(in Input) runtimev1.Game {
	g := runtimev1.Game{MaxPlayers: defaultMaxPlayers}
	if gs := in.Server.Spec.Game; gs != nil {
		if gs.MOTD != nil {
			g.MOTD = string(*gs.MOTD)
		}
		if gs.MaxPlayers != nil {
			g.MaxPlayers = *gs.MaxPlayers
		}
		g.Difficulty, g.GameMode, g.Hardcore = (*string)(gs.Difficulty), (*string)(gs.GameMode), gs.Hardcore
	}
	return g
}

func jvm(in Input) runtimev1.JVM {
	j := runtimev1.JVM{GarbageCollector: runtimev1.GarbageCollectorG1}
	if s := in.Server.Spec.JVM; s != nil {
		if s.GarbageCollector != "" {
			j.GarbageCollector = runtimev1.GarbageCollector(s.GarbageCollector)
		}
		j.HeapPercentage = s.HeapPercentage
		j.SystemProperties = systemPropertiesOf(s.SystemProperties)
	}
	if j.HeapPercentage == 0 {
		// Older agents ignore AdaptiveHeap and require a numeric percentage.
		j.AdaptiveHeap = true
		j.HeapPercentage = 75
	}
	return j
}

// Keep successful IANA lookups for the lifetime of the embedded tzdata.
// Invalid names are user input and never enter the cache.
var validZones sync.Map

func timeZone(in Input, r *Result) string {
	tz := in.Server.Spec.TimeZone
	if tz == "" || tz == defaultTimeZone {
		return defaultTimeZone
	}
	if _, ok := validZones.Load(tz); ok {
		return tz
	}
	// LoadLocation also accepts "Local" and file paths on some systems;
	// the API pattern already rules out paths.
	if _, err := time.LoadLocation(tz); err != nil || strings.EqualFold(tz, "Local") {
		r.hold(Violation{Path: "spec.timeZone", Reason: v1alpha1.ServerReasonInvalidTimeZone,
			Message: fmt.Sprintf("unknown time zone %q", tz), EffectiveValue: defaultTimeZone})
		return defaultTimeZone
	}
	validZones.Store(tz, struct{}{})
	return tz
}

func proxyProtocol(class *v1alpha1.MinecraftServerClass, sw runtimev1.Software) runtimev1.ProxyProtocol {
	if gw := Gateway(class); gw != nil && gw.ProxyProtocol == v1alpha1.ProxyProtocolV2 && sw.SupportsProxyV2() {
		return runtimev1.ProxyProtocolV2
	}
	return runtimev1.ProxyProtocolNone
}

// portsOf is nil without ports, so the configuration of a server without
// them stays as it was.
func portsOf(ports []v1alpha1.ServerPort) []runtimev1.Port {
	var out []runtimev1.Port
	for _, p := range ports {
		out = append(out, runtimev1.Port{Name: p.Name, Protocol: runtimev1.PortProtocol(p.Protocol), Port: p.Port,
			AppProtocol: string(p.AppProtocol)})
	}
	return out
}

// configsOf is nil without configs, so the configuration of a server
// without them stays as it was.
func configsOf(files []v1alpha1.ConfigFile) []runtimev1.ConfigFile {
	var out []runtimev1.ConfigFile
	for _, f := range files {
		cf := runtimev1.ConfigFile{Path: f.Path, Format: runtimev1.ConfigFormat(f.Format)}
		for _, k := range f.Set {
			cf.Set = append(cf.Set, runtimev1.ConfigKey{Key: k.Key, Value: k.Value})
		}
		out = append(out, cf)
	}
	return out
}

func podSettings(srv *v1alpha1.MinecraftServer, class *v1alpha1.MinecraftServerClass, pullSecret string) PodSettings {
	p := PodSettings{
		Memory: defaultMemory, CPU: defaultCPU, EphemeralStorage: defaultEphemeralStorage,
		StopGracePeriodSeconds: int64(DefaultStopGracePeriod.Seconds()),
		StartupTimeoutSeconds:  int64(DefaultStartupTimeout.Seconds()),
		ImagePullSecret:        pullSecret,
	}
	if res := srv.Spec.Resources; res != nil {
		if !res.Memory.IsZero() {
			p.Memory = res.Memory
		}
		if !res.CPU.IsZero() {
			p.CPU = res.CPU
		}
		if !res.EphemeralStorage.IsZero() {
			p.EphemeralStorage = res.EphemeralStorage
		}
		p.CPULimit = res.CPULimit
	}
	if pl := class.Spec.Placement; pl != nil {
		p.NodeSelector, p.Tolerations = pl.NodeSelector, pl.Tolerations
		if pl.RuntimeClassName != nil {
			p.RuntimeClassName = string(*pl.RuntimeClassName)
		}
		if pl.PriorityClassName != nil {
			p.PriorityClassName = string(*pl.PriorityClassName)
		}
	}
	if lc := class.Spec.Lifecycle; lc != nil {
		if lc.StopGracePeriod != nil {
			p.StopGracePeriodSeconds = int64(lc.StopGracePeriod.Seconds())
		}
		if lc.StartupTimeout != nil {
			p.StartupTimeoutSeconds = int64(lc.StartupTimeout.Seconds())
		}
	}
	return p
}
