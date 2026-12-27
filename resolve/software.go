package resolve

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
	runtimev1 "github.com/qumine/operator/api/runtime/v1"
)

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
	entry := catalogEntry(in.Catalog, sw)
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
	// A native world has no data version to compare.
	native := sw.Type == v1alpha1.SoftwarePumpkin || sw.Type == v1alpha1.SoftwareBedrock
	if w := in.World; w != nil && in.Applied != nil && native && w.SoftwareType == sw.Type {
		if last := in.Applied.Server.Software; last.Type == runtimev1.SoftwareType(sw.Type) && olderGame(string(sw.Version), last.Version) {
			return reject(v1alpha1.ServerReasonDowngradeRejected, fmt.Sprintf("%s %s is older than %s, which last ran the world", sw.Type, sw.Version, last.Version))
		}
	}
	// Nor has a Java world before 1.9. Releases of one line, such as 1.8.8
	// and 1.8.9, share a format.
	if w := in.World; w != nil && in.Applied != nil && !native && w.SoftwareType != "" && w.DataVersion == 0 {
		if last := in.Applied.Server.Software.Version; olderGame(last, "1.9") && olderGame(releaseLine(string(sw.Version)), releaseLine(last)) {
			return reject(v1alpha1.ServerReasonDowngradeRejected, fmt.Sprintf("%s %s is older than %s, which last ran the world", sw.Type, sw.Version, last))
		}
	}
	rt, request, problem := selectBuild(in, sw, entry, same)
	if problem != "" {
		return reject(v1alpha1.ServerReasonVersionNotInCatalog, problem)
	}
	if w := in.World; w != nil && rt.DataVersion < w.DataVersion && (request == "" || rt.DataVersion > 0) {
		return reject(v1alpha1.ServerReasonDowngradeRejected, fmt.Sprintf("%s %s writes data version %d, older than the world's %d", sw.Type, sw.Version, rt.DataVersion, w.DataVersion))
	}
	return rt, request, nil
}

func catalogEntry(cat *v1alpha1.MinecraftRuntimeCatalog, sw v1alpha1.Software) *v1alpha1.RuntimeImage {
	for i := range cat.Spec.Images {
		if e := &cat.Spec.Images[i]; e.Type == sw.Type && e.Version == sw.Version {
			return e
		}
	}
	return nil
}

// selectBuild picks the catalog's build of sw (entry, nil when it has none),
// or an upstream one. A request means that a Job must verify the upstream
// build first; problem says why the catalog allows none. same means the
// server already runs sw.
func selectBuild(in Input, sw v1alpha1.Software, entry *v1alpha1.RuntimeImage, same bool) (rt v1alpha1.RuntimeStatus, request, problem string) {
	if entry != nil {
		rt = v1alpha1.RuntimeStatus{Type: sw.Type, Version: sw.Version, Image: entry.Image, DataVersion: entry.DataVersion, LoaderVersion: entry.LoaderVersion, Build: entry.Build}
	}
	otherBuild := sw.Build != "" || sw.LoaderVersion != "" && sw.LoaderVersion != rt.LoaderVersion
	if entry != nil && !otherBuild && in.Server.Spec.Modpack == nil {
		return rt, "", ""
	}
	// The applied installation, when it still is what the spec asks for.
	unchanged := same && SameModpack(in.Applied.Server.Modpack, modpackOf(in.Server.Spec.Modpack))
	if entry == nil && unchanged && in.Applied.Runtime.InstallSHA256 == "" {
		// Removing a formerly bundled selection cannot silently
		// switch a working world to a newly resolved upstream build.
		return RuntimeStatus(in.Applied.Runtime), "", ""
	}
	if image := UpstreamImage(in.Catalog, sw); image != "" {
		rt.Type, rt.Version, rt.Image = sw.Type, sw.Version, image
		request = runtimeRequest(in, rt)
		if cached := in.Server.Status.CheckedRuntime; cached != nil && cached.Request == request && ValidSelection(sw, rt, cached.Runtime) {
			return cached.Runtime, "", ""
		}
		return rt, request, ""
	}
	switch {
	case unchanged && (entry == nil || entry.Deprecated):
		// A withdrawn default must not break an existing deployment.
		return RuntimeStatus(in.Applied.Runtime), "", ""
	case entry == nil:
		return rt, "", fmt.Sprintf("catalog %q has no image for %s %s", in.Catalog.Name, sw.Type, sw.Version)
	case otherBuild:
		return rt, "", "the catalog does not allow that build or loader version"
	}
	return rt, "", ""
}

// releaseLine is a release's first two numbers, such as 1.8 of 1.8.9.
func releaseLine(version string) string {
	parts := strings.SplitN(version, ".", 3)
	return strings.Join(parts[:min(len(parts), 2)], ".")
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
		return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.Name, b.Name))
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
