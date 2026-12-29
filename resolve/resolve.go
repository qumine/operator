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
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	_ "time/tzdata" // time zones are validated without relying on the host

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
	runtimev1 "github.com/qumine/operator/api/runtime/v1"
)

// The CRDs have no default for maxPlayers and timeZone. The others repeat the
// CRD defaults, so that an object that did not pass through the API server,
// or an installed CRD without the default, resolves the same.
const (
	defaultMaxPlayers      = 20
	defaultIdleTimeout     = 15 * time.Minute
	defaultStopGracePeriod = 2 * time.Minute
	defaultStartupTimeout  = 10 * time.Minute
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
	raw, err := json.Marshal(a)
	if err != nil {
		panic(fmt.Sprintf("marshalling applied configuration: %v", err))
	}
	return HashOf(raw)
}

// HashOf is the Hash of an Applied stored as JSON, HTML-escaped or not, by
// any operator version, whatever fields that version had.
func HashOf(stored []byte) string {
	var escaped bytes.Buffer
	json.HTMLEscape(&escaped, stored)
	sum := sha256.Sum256(escaped.Bytes())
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

// UnsupportedBlueMap refuses spec.blueMap on a runtime BlueMap cannot draw. A
// version outside the catalog has no data version until its check Job reports
// one, so callers ask again with the checked runtime.
func UnsupportedBlueMap(srv *v1alpha1.MinecraftServer, rt v1alpha1.RuntimeStatus) *Violation {
	unchecked := rt.DataVersion == 0
	if srv.Spec.BlueMap == nil || rt.Type == v1alpha1.SoftwareVanilla && (unchecked || rt.DataVersion >= blueMapMinDataVersion) {
		return nil
	}
	return &Violation{Path: "spec.blueMap", Reason: v1alpha1.ServerReasonIncompatibleSoftware, Message: "blueMap needs Vanilla 26.1.2 or newer"}
}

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

// Compute resolves the configuration a server starts from next. Violations
// that only hold a field back leave the rest in effect.
func Compute(in Input) Result {
	srv, class := in.Server, in.Class
	if class == nil {
		return Result{Blocked: &Violation{Path: "spec.className", Reason: v1alpha1.ServerReasonClassNotFound, Message: in.ClassProblem}}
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
	if blocked != nil {
		r.Blocked = blocked
		return r
	}
	r.StorageSize = storageSize(in, &r)
	cfg := serverConfig(in, content, &r)
	cfg.ProxyProtocol = proxyProtocol(in.Class, content.Software, runtime.Build)
	if r.Blocked = unsupported(in, runtime, cfg); r.Blocked != nil {
		return r
	}
	r.Desired = &Applied{Runtime: runtime, Server: cfg, Pod: podFor(in, runtime, cfg)}
	return r
}

// serverConfig is what the runtime writes into the server's files. content
// holds the software, addons and packs that take effect.
func serverConfig(in Input, content runtimev1.ServerConfig, r *Result) runtimev1.ServerConfig {
	spec, sw := &in.Server.Spec, content.Software
	bootstrap := spec.Bootstrap
	if in.NewWorld != nil {
		bootstrap = &v1alpha1.DataSource{NewWorld: in.NewWorld}
	}
	cfg := runtimev1.ServerConfig{
		EULAAccepted: spec.EULA != nil && spec.EULA.Accepted,
		Software:     sw,
		Game:         game(in),
		Properties:   propertiesOf(spec.Properties),
		Addons:       content.Addons,
		Modpack:      content.Modpack,
		BedrockPacks: content.BedrockPacks,
		TimeZone:     timeZone(in, r),
		Bootstrap:    bootstrapOf(bootstrap),

		ConfirmQuestion: confirmation(spec.ConfirmQuestion, in.WorldClaim),
		Ports:           portsOf(spec.Ports),
		Configs:         configsOf(spec.Configs),
	}
	if !sw.Type.Native() {
		cfg.JVM = jvm(in)
	}
	// Other Java servers have Geyser beside them, which their config omits.
	cfg.Bedrock = sw.Type == runtimev1.SoftwarePumpkin && spec.Bedrock != nil
	// A first start has no world to require yet.
	if in.Initialized && spec.WorldPolicy == v1alpha1.WorldPolicyRequireExisting {
		cfg.WorldPolicy = runtimev1.WorldPolicyRequireExisting
	}
	return cfg
}

// confirmation is the answer q to a question of the game, for the runtime. One
// for the world on another volume than claim is nobody's answer.
func confirmation(q *v1alpha1.QuestionConfirmation, claim string) *runtimev1.QuestionConfirmation {
	if q == nil || claim == "" || string(q.ClaimName) != claim {
		return nil
	}
	out := &runtimev1.QuestionConfirmation{ID: q.ID}
	if q.Until != nil {
		out.Until = new(q.Until.UTC())
	}
	return out
}

// unsupported reports a combination of the spec, the class and the software
// that no server can run with, nil when there is none.
func unsupported(in Input, runtime runtimev1.Runtime, cfg runtimev1.ServerConfig) *Violation {
	srv, class, sw := in.Server, in.Class, cfg.Software.Type
	if b := cfg.Bootstrap; sw.Native() && b != nil && b.NewWorld != nil {
		if nw := b.NewWorld; nw.LevelType != "" || nw.GeneratorSettings != "" || nw.GenerateStructures != nil {
			return &Violation{Path: "spec.bootstrap.newWorld", Reason: v1alpha1.ServerReasonIncompatibleSoftware, Message: "native runtimes support only a seed for new worlds"}
		}
	}
	if mp := cfg.Modpack; mp != nil && mp.File != "" {
		claim := class.Spec.PackImportClaim
		if claim == "" || string(claim) == in.WorldClaim || srv.Status.Storage != nil && claim == srv.Status.Storage.ClaimName {
			return &Violation{Path: "spec.modpack.file", Reason: v1alpha1.ServerReasonContentCheckFailed, Message: "a local server ZIP requires a separate packImportClaim on the server class"}
		}
	}
	if in.ServerMetrics && slices.ContainsFunc(srv.Spec.Ports, func(p v1alpha1.ServerPort) bool { return p.Port == ServerMetricsPort || p.Name == "metrics" }) {
		return &Violation{Path: "spec.ports", Reason: v1alpha1.ServerReasonUnsupportedExposure, Message: "port 9090 and the name metrics are reserved for private monitoring"}
	}
	if srv.Spec.VoiceChat && (Gateway(class) == nil || sw.Native()) {
		return &Violation{Path: "spec.voiceChat", Reason: v1alpha1.ServerReasonUnsupportedExposure, Message: "shared voice needs a Java server and gateway exposure"}
	}
	if v := UnsupportedBlueMap(srv, RuntimeStatus(runtime)); v != nil {
		return v
	}
	if sw != runtimev1.SoftwareBedrock {
		return nil
	}
	gw, exposure := Gateway(class), ServiceExposure(class)
	if gw != nil && gw.BedrockListener() == nil || exposure != nil && exposure.Type == corev1.ServiceTypeNodePort {
		return &Violation{Path: "spec.className", Reason: v1alpha1.ServerReasonUnsupportedExposure, Message: "Bedrock Dedicated Server needs a Bedrock gateway listener, a dual-protocol LoadBalancer or internal exposure"}
	}
	if pl := class.Spec.Placement; pl != nil {
		if arch := pl.NodeSelector[corev1.LabelArchStable]; arch != "" && arch != "amd64" {
			return &Violation{Path: "spec.className", Reason: v1alpha1.ServerReasonIncompatibleSoftware, Message: "Bedrock Dedicated Server needs an amd64 node"}
		}
	}
	return nil
}

// podFor is how the server's Pod runs cfg, a supported configuration.
func podFor(in Input, runtime runtimev1.Runtime, cfg runtimev1.ServerConfig) PodSettings {
	srv, class, sw := in.Server, in.Class, cfg.Software.Type
	pod := podSettings(srv, class, in.PullSecretName)
	pod.CABundle = in.CABundleName
	pod.ServerMetrics = in.ServerMetrics
	pod.VoiceChat = srv.Spec.VoiceChat
	if mp := cfg.Modpack; mp != nil && mp.File != "" {
		pod.PackImportClaim = string(class.Spec.PackImportClaim)
	}
	if srv.Spec.BlueMap != nil {
		// The sidecar's mounts create directories, and an import needs an
		// empty volume. The map then starts with the next start.
		importing := !in.Initialized && cfg.Bootstrap != nil && cfg.Bootstrap.Archive != nil
		pod.BlueMap = !importing
	}
	pod.NodeSelector = NodeSelector(class, v1alpha1.SoftwareType(sw))
	// Folia and native runtimes are only backed up while stopped.
	if b := class.Spec.Backups; b != nil && b.LiveBackupTimeout != nil && !sw.Native() && sw != runtimev1.SoftwareFolia {
		pod.LiveBackupTimeout = b.LiveBackupTimeout.Duration.String()
	}
	pod.DownloadProxy = in.DownloadProxy
	// A pinned-only mirror cannot serve arbitrary upstream build URLs.
	// Select the route before making a request. Never retry via another route.
	if in.CatalogMirror != "" && !runtime.Resolve && runtime.InstallSHA256 == "" {
		pod.DownloadProxy = in.CatalogMirror
	}
	// Use the effective distribution even while an incompatible upgrade
	// is held. Persist only the selected URL in the applied template.
	if mirror, ok := in.DownloadMirrors[string(sw)]; ok {
		pod.DownloadProxy = mirror
	}
	return pod
}

// NodeSelector is where class's servers of a software type run: Bedrock has
// amd64 builds only.
func NodeSelector(class *v1alpha1.MinecraftServerClass, sw v1alpha1.SoftwareType) map[string]string {
	var placed map[string]string
	if pl := class.Spec.Placement; pl != nil {
		placed = pl.NodeSelector
	}
	if sw != v1alpha1.SoftwareBedrock {
		return placed
	}
	selector := map[string]string{corev1.LabelArchStable: "amd64"}
	maps.Copy(selector, placed)
	return selector
}

// SoftwareType is what srv runs: its runtime's type, which stays while an
// incompatible change is held back, or the spec's before the first start.
func SoftwareType(srv *v1alpha1.MinecraftServer) v1alpha1.SoftwareType {
	if rt := srv.Status.Runtime; rt != nil && rt.Type != "" {
		return rt.Type
	}
	return srv.Spec.Software.Type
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

func timeZone(in Input, r *Result) string {
	tz := in.Server.Spec.TimeZone
	if tz == "" || tz == defaultTimeZone {
		return defaultTimeZone
	}
	// LoadLocation also accepts "Local" and file paths on some systems;
	// the API pattern already rules out paths.
	if _, err := time.LoadLocation(tz); err != nil || strings.EqualFold(tz, "Local") {
		r.hold(Violation{Path: "spec.timeZone", Reason: v1alpha1.ServerReasonInvalidTimeZone,
			Message: fmt.Sprintf("unknown time zone %q", tz), EffectiveValue: defaultTimeZone})
		return defaultTimeZone
	}
	return tz
}

// proxyProtocol is what the gateway sends to sw. build is the one that runs,
// which the catalog may have chosen.
func proxyProtocol(class *v1alpha1.MinecraftServerClass, sw runtimev1.Software, build string) runtimev1.ProxyProtocol {
	if build != "" {
		sw.Build = build
	}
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

// StopGracePeriod bounds how long a server of class may take to stop.
func StopGracePeriod(class *v1alpha1.MinecraftServerClass) time.Duration {
	if lc := class.Spec.Lifecycle; lc != nil && lc.StopGracePeriod != nil {
		return lc.StopGracePeriod.Duration
	}
	return defaultStopGracePeriod
}

// StartupTimeout bounds how long a server of class may take to become ready.
func StartupTimeout(class *v1alpha1.MinecraftServerClass) time.Duration {
	if lc := class.Spec.Lifecycle; lc != nil && lc.StartupTimeout != nil {
		return lc.StartupTimeout.Duration
	}
	return defaultStartupTimeout
}

func podSettings(srv *v1alpha1.MinecraftServer, class *v1alpha1.MinecraftServerClass, pullSecret string) PodSettings {
	p := PodSettings{
		Memory: defaultMemory, CPU: defaultCPU, EphemeralStorage: defaultEphemeralStorage,
		StopGracePeriodSeconds: int64(StopGracePeriod(class).Seconds()),
		StartupTimeoutSeconds:  int64(StartupTimeout(class).Seconds()),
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
		p.Tolerations = pl.Tolerations
		if pl.RuntimeClassName != nil {
			p.RuntimeClassName = string(*pl.RuntimeClassName)
		}
		if pl.PriorityClassName != nil {
			p.PriorityClassName = string(*pl.PriorityClassName)
		}
	}
	return p
}
