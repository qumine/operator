package resolve

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
	runtimev1 "github.com/qumine/operator/api/runtime/v1"
)

const (
	paperImage    = "ghcr.io/qumine/runtime@sha256:1111111111111111111111111111111111111111111111111111111111111111"
	paperOldImage = "ghcr.io/qumine/runtime@sha256:3333333333333333333333333333333333333333333333333333333333333333"
	fabricImage   = "ghcr.io/qumine/runtime@sha256:4444444444444444444444444444444444444444444444444444444444444444"
	fabric5Image  = "ghcr.io/qumine/runtime@sha256:7777777777777777777777777777777777777777777777777777777777777777"
	neoForgeImage = "ghcr.io/qumine/runtime@sha256:8888888888888888888888888888888888888888888888888888888888888888"
)

func class() *v1alpha1.MinecraftServerClass {
	return &v1alpha1.MinecraftServerClass{
		Name: "standard",
		Spec: v1alpha1.MinecraftServerClassSpec{
			CatalogName: "default",
			Exposure: &v1alpha1.Exposure{Gateway: &v1alpha1.ExposureGateway{
				ParentRef:     gwapiv1.ParentReference{Name: "minecraft"},
				ProxyProtocol: v1alpha1.ProxyProtocolV2,
			}},
		},
	}
}

func catalog() *v1alpha1.MinecraftRuntimeCatalog {
	return &v1alpha1.MinecraftRuntimeCatalog{
		Name: "default",
		Spec: v1alpha1.MinecraftRuntimeCatalogSpec{Images: []v1alpha1.RuntimeImage{
			{Type: v1alpha1.SoftwarePaper, Version: "1.21.4", Image: paperImage, DataVersion: 4189},
			{Type: v1alpha1.SoftwarePaper, Version: "1.20.4", Image: paperOldImage, DataVersion: 3700, Deprecated: true},
			{Type: v1alpha1.SoftwareFabric, Version: "1.21.4", Image: fabricImage, DataVersion: 4189, LoaderVersion: "0.16.10"},
			{Type: v1alpha1.SoftwareFabric, Version: "1.21.5", Image: fabric5Image, DataVersion: 4325, LoaderVersion: "0.16.14"},
			{Type: v1alpha1.SoftwareNeoForge, Version: "1.21.4", Image: neoForgeImage, DataVersion: 4189, LoaderVersion: "21.4.156"},
		}},
	}
}

func server() *v1alpha1.MinecraftServer {
	return &v1alpha1.MinecraftServer{
		Name: "srv", Namespace: "games",
		Spec: v1alpha1.MinecraftServerSpec{
			ClassName:   "standard",
			EULA:        &v1alpha1.EULA{Accepted: true},
			RunStrategy: v1alpha1.RunAlways,
			Software:    v1alpha1.Software{Type: v1alpha1.SoftwarePaper, Version: "1.21.4"},
			Hostnames:   []gwapiv1.PreciseHostname{"a.example.com"},
		},
	}
}

func input() Input {
	return Input{Server: server(), Class: class(), Catalog: catalog()}
}

// applied returns what a server was started from under the given input.
func applied(t *testing.T, in Input) *Applied {
	t.Helper()
	r := Compute(in)
	if r.Blocked != nil || r.Desired == nil {
		t.Fatalf("expected a configuration, got blocked: %+v", r.Blocked)
	}
	return r.Desired
}

func onlyViolation(t *testing.T, r Result, path, reason string) Violation {
	t.Helper()
	if len(r.Violations) != 1 || r.Violations[0].Path != path || r.Violations[0].Reason != reason {
		t.Fatalf("violations = %+v, want one %s on %s", r.Violations, reason, path)
	}
	return r.Violations[0]
}

func TestComputeEULA(t *testing.T) {
	in := input()
	in.Server.Spec.EULA = nil
	if r := Compute(in); r.Blocked == nil || r.Blocked.Reason != v1alpha1.ServerReasonEULANotAccepted {
		t.Fatalf("a server that never ran must wait for the EULA: %+v", r.Blocked)
	}

	// Withdrawn after the server ran: it stops and keeps its configuration.
	in.Applied = applied(t, input())
	in.Server.Spec.EULA = &v1alpha1.EULA{Accepted: false}
	r := Compute(in)
	if v := onlyViolation(t, r, "spec.eula", v1alpha1.ServerReasonEULANotAccepted); v.EffectiveValue != "Stopped" {
		t.Errorf("effective value = %q", v.EffectiveValue)
	}
	if r.Blocked != nil || r.Accepted.RunStrategy != v1alpha1.RunStopped || r.Desired.Server.EULAAccepted {
		t.Errorf("blocked = %+v, run = %s, eula = %v", r.Blocked, r.Accepted.RunStrategy, r.Desired.Server.EULAAccepted)
	}
}

func TestComputeSoftware(t *testing.T) {
	t.Run("held back with addons after a start", func(t *testing.T) {
		in := input()
		in.Applied = applied(t, input())
		in.Server.Spec.Software = v1alpha1.Software{Type: v1alpha1.SoftwareFabric, Version: "1.21.4"}
		in.Server.Spec.Addons = []v1alpha1.Addon{{Name: "terralith", Kind: v1alpha1.AddonDatapack, URL: "https://x.example/t.zip", Checksum: v1alpha1.Checksum("sha256:" + strings.Repeat("a", 64))}}
		in.World = &v1alpha1.WorldStatus{SoftwareType: v1alpha1.SoftwarePaper, DataVersion: 4189}
		r := Compute(in)
		if r.Blocked != nil || len(r.Violations) != 2 ||
			r.Violations[0].Reason != "IncompatibleSoftware" || r.Violations[1].Path != "spec.addons" {
			t.Fatalf("violations = %+v", r.Violations)
		}
		if r.Desired.Runtime.Image != paperImage || len(r.Desired.Server.Addons) != 0 {
			t.Errorf("software and addons must keep their previous values: %+v", r.Desired.Server)
		}
	})
	t.Run("compatible type changes", func(t *testing.T) {
		for _, c := range []struct {
			from, to v1alpha1.SoftwareType
			ok       bool
		}{
			{v1alpha1.SoftwareVanilla, v1alpha1.SoftwareFabric, true},
			{v1alpha1.SoftwarePaper, v1alpha1.SoftwareFolia, true},
			{v1alpha1.SoftwarePaper, v1alpha1.SoftwareVanilla, false},
			{v1alpha1.SoftwareFabric, v1alpha1.SoftwareForge, false},
			{v1alpha1.SoftwareVanilla, v1alpha1.SoftwareNeoForge, true},
			{v1alpha1.SoftwareFabric, v1alpha1.SoftwareFabric, true},
			{v1alpha1.SoftwareNeoForge, v1alpha1.SoftwareNeoForge, true},
			{v1alpha1.SoftwareFabric, v1alpha1.SoftwareNeoForge, false},
			{v1alpha1.SoftwareNeoForge, v1alpha1.SoftwareFabric, false},
			{v1alpha1.SoftwareFabric, v1alpha1.SoftwareVanilla, false},
			{v1alpha1.SoftwareNeoForge, v1alpha1.SoftwareVanilla, false},
			{v1alpha1.SoftwareFabric, v1alpha1.SoftwarePaper, false},
			{v1alpha1.SoftwarePaper, v1alpha1.SoftwareFabric, false},
			{v1alpha1.SoftwarePaper, v1alpha1.SoftwareNeoForge, false},
		} {
			if got := CompatibleSoftware(c.from, c.to); got != c.ok {
				t.Errorf("CompatibleSoftware(%s, %s) = %v, want %v", c.from, c.to, got, c.ok)
			}
		}
	})
	t.Run("deprecated entries cannot be selected", func(t *testing.T) {
		in := input()
		in.Server.Spec.Software.Version = "1.20.4"
		if r := Compute(in); r.Blocked == nil || r.Blocked.Reason != v1alpha1.ServerReasonVersionDeprecated {
			t.Fatalf("blocked = %+v", r.Blocked)
		}
	})
	t.Run("servers on a removed entry keep it", func(t *testing.T) {
		in := input()
		in.Applied = applied(t, input())
		in.Catalog.Spec.Images = in.Catalog.Spec.Images[1:]
		r := Compute(in)
		if len(r.Violations) != 0 || r.Desired.Runtime.Image != paperImage {
			t.Fatalf("violations = %+v, runtime = %+v", r.Violations, r.Desired.Runtime)
		}
	})
	t.Run("only Paper-like software gets the gateway's PROXY protocol", func(t *testing.T) {
		// Paper took the header during 1.18.2.
		for version, want := range map[string]runtimev1.ProxyProtocol{"1.17.1": runtimev1.ProxyProtocolNone, "1.18": runtimev1.ProxyProtocolNone, "1.18.1": runtimev1.ProxyProtocolNone, "1.18.2": runtimev1.ProxyProtocolV2} {
			if got := proxyProtocol(input().Class, runtimev1.Software{Type: runtimev1.SoftwarePaper, Version: version}, ""); got != want {
				t.Errorf("Paper %s: %s", version, got)
			}
		}
		if got := proxyProtocol(input().Class, runtimev1.Software{Type: runtimev1.SoftwarePaper, Version: "1.8.8"}, ""); got != runtimev1.ProxyProtocolNone {
			t.Fatalf("legacy Paper cannot read a PROXY header: %s", got)
		}
		// The catalog's build counts when the server names none.
		for _, c := range []struct {
			software v1alpha1.SoftwareType
			build    string
			want     runtimev1.ProxyProtocol
		}{
			{v1alpha1.SoftwarePaper, "359", runtimev1.ProxyProtocolNone},
			{v1alpha1.SoftwarePaper, "360", runtimev1.ProxyProtocolV2},
			{v1alpha1.SoftwarePurpur, "1629", runtimev1.ProxyProtocolNone},
			{v1alpha1.SoftwarePurpur, "1630", runtimev1.ProxyProtocolV2},
		} {
			in := input()
			in.Server.Spec.Software = v1alpha1.Software{Type: c.software, Version: "1.18.2"}
			in.Catalog.Spec.Images = append(in.Catalog.Spec.Images, v1alpha1.RuntimeImage{Type: c.software, Version: "1.18.2", Image: paperImage, DataVersion: 2975, Build: c.build})
			r := Compute(in)
			if r.Desired == nil {
				t.Fatalf("%s build %s: %+v", c.software, c.build, r.Blocked)
			}
			if got := r.Desired.Server; got.ProxyProtocol != c.want || got.Software.Build != "" {
				t.Errorf("%s build %s from the catalog: %s, software %+v", c.software, c.build, got.ProxyProtocol, got.Software)
			}
		}
		for sw, want := range map[v1alpha1.SoftwareType]runtimev1.ProxyProtocol{
			v1alpha1.SoftwarePaper: runtimev1.ProxyProtocolV2, v1alpha1.SoftwareFabric: runtimev1.ProxyProtocolNone,
		} {
			in := input()
			in.Server.Spec.Software.Type = sw
			if r := Compute(in); r.Desired.Server.ProxyProtocol != want {
				t.Errorf("%s: proxy protocol = %q, want %q", sw, r.Desired.Server.ProxyProtocol, want)
			}
		}
	})
}

// Catalog keys are exact game versions. Upgrade safety depends on the
// world_version from the jar, even when "1.21.11" sorts before "1.21.9".
func TestMinecraftWorldUpgrades(t *testing.T) {
	images := []v1alpha1.RuntimeImage{
		{Version: "1.18.2", DataVersion: 2975},
		{Version: "1.21.9", DataVersion: 4554},
		{Version: "1.21.11", DataVersion: 4671},
		{Version: "26.1", DataVersion: 4786},
	}
	for i := range images {
		images[i].Type = v1alpha1.SoftwareVanilla
		images[i].Image = fmt.Sprintf("ghcr.io/qumine/server@sha256:%064x", i+1)
	}
	for i, target := range images {
		t.Run(string(target.Version), func(t *testing.T) {
			in := input()
			in.Catalog.Spec.Images = images
			in.Server.Spec.Software = v1alpha1.Software{Type: target.Type, Version: target.Version}
			// Reopen the oldest world in place, then try each upgrade.
			from := images[max(0, i-1)]
			in.World = &v1alpha1.WorldStatus{SoftwareType: from.Type, DataVersion: from.DataVersion}
			r := Compute(in)
			if r.Blocked != nil || len(r.Violations) != 0 || r.Desired == nil {
				t.Fatalf("opening %s world: blocked=%v, violations=%v", from.Version, r.Blocked, r.Violations)
			}
			rt := r.Desired.Runtime
			if rt.Version != string(target.Version) || rt.Image != target.Image || rt.DataVersion != target.DataVersion ||
				r.Desired.Server.Software.Version != rt.Version {
				t.Fatalf("wrong image or server config for %s: %+v, %+v", target.Version, rt, r.Desired.Server.Software)
			}
			if i == 0 {
				return
			}
			// Once the new server saves, reverting the spec must leave the
			// running image and config intact.
			in.Applied = r.Desired
			in.World.DataVersion = target.DataVersion
			in.Server.Spec.Software.Version = from.Version
			rollback := Compute(in)
			onlyViolation(t, rollback, "spec.software", v1alpha1.ServerReasonDowngradeRejected)
			if rollback.Desired == nil || rollback.Desired.Hash() != in.Applied.Hash() {
				t.Fatalf("rollback to %s changed the applied configuration", from.Version)
			}
		})
	}
}

func mod(name string) v1alpha1.Addon {
	return v1alpha1.Addon{Name: name, Kind: v1alpha1.AddonMod, URL: v1alpha1.HTTPSURL("https://cdn.modrinth.com/" + name + ".jar"),
		Checksum: v1alpha1.Checksum("sha512:" + strings.Repeat("a", 128))}
}

func modpack(version string, exclude ...v1alpha1.ModpackPattern) *v1alpha1.Modpack {
	return &v1alpha1.Modpack{URL: v1alpha1.HTTPSURL("https://cdn.modrinth.com/pack-" + version + ".mrpack"),
		Checksum: v1alpha1.Checksum("sha512:" + strings.Repeat("e", 128)), Exclude: exclude}
}

// fabric is a Fabric server with mods and a modpack.
func fabric(version v1alpha1.GameVersion, mods string, pack *v1alpha1.Modpack) Input {
	in := input()
	in.Server.Spec.Software = v1alpha1.Software{Type: v1alpha1.SoftwareFabric, Version: version}
	in.Server.Spec.Addons = []v1alpha1.Addon{mod(mods)}
	in.Server.Spec.Modpack = pack
	return in
}

// The catalog's loader version reaches the runtime config and the status
// the server reports.
func TestComputeLoaderVersion(t *testing.T) {
	in := fabric("1.21.4", "lithium", nil)
	if rt := applied(t, in).Runtime; rt.Type != runtimev1.SoftwareFabric || rt.Image != fabricImage || rt.LoaderVersion != "0.16.10" {
		t.Errorf("runtime = %+v, want Fabric 1.21.4 with loader 0.16.10", rt)
	}
	rt := runtimev1.Runtime{Type: runtimev1.SoftwareNeoForge, Version: "1.21.4", Image: neoForgeImage, DataVersion: 4189, LoaderVersion: "21.4.156"}
	if got := runtimeOf(RuntimeStatus(rt)); got != rt {
		t.Errorf("the status and the runtime config map back and forth: %+v, want %+v", got, rt)
	}

	// A held-back software keeps the loader the server ran.
	in.Applied = applied(t, in)
	in.Server.Spec.Software = v1alpha1.Software{Type: v1alpha1.SoftwareNeoForge, Version: "1.21.4"}
	in.World = &v1alpha1.WorldStatus{SoftwareType: v1alpha1.SoftwareFabric, DataVersion: 4189}
	if rt, held, _ := SelectRuntime(in); held == nil || rt.LoaderVersion != "0.16.10" {
		t.Errorf("held back = %+v, runtime = %+v; want the applied loader 0.16.10", held, rt)
	}
}

func TestComputeModpack(t *testing.T) {
	t.Run("ZIP sources and runtime checks", func(t *testing.T) {
		in := fabric("1.21.4", "lithium", modpack("1"))
		mp := in.Server.Spec.Modpack
		legacy := applied(t, in)
		mp.Format = "Modrinth"
		if applied(t, in).Hash() != legacy.Hash() {
			t.Fatal("explicit default changed the template")
		}
		in.Server.Spec.Software.LoaderVersion = "0.16.10"
		mp.Format = "ServerZip"
		remote := applied(t, in)
		if remote.Server.Modpack.Format != "ServerZip" || remote.Pod.PackImportClaim != "" || SameModpack(legacy.Server.Modpack, remote.Server.Modpack) {
			t.Fatal("lost HTTPS ZIP format")
		}
		mp.URL, mp.File = "", "server.zip"
		in.WorldClaim = "active-world"
		for _, name := range []v1alpha1.ObjectName{"", "active-world"} {
			in.Class.Spec.PackImportClaim = name
			if r := Compute(in); r.Blocked == nil || r.Blocked.Path != "spec.modpack.file" {
				t.Fatalf("accepted import claim %q", name)
			}
		}
		in.Class.Spec.PackImportClaim = "imports"
		in.Catalog.Spec.JavaRuntimes = []v1alpha1.JavaRuntime{{JavaMajor: 21, Image: fabricImage}}
		local := applied(t, in)
		pin := Compute(in).RuntimeRequest
		in.Class.Spec.PackImportClaim = "other-imports"
		if pin == "" || Compute(in).RuntimeRequest == pin || applied(t, in).Hash() == local.Hash() {
			t.Fatal("claim change reused old runtime check")
		}
		mp.File = "other.zip"
		if SameModpack(local.Server.Modpack, applied(t, in).Server.Modpack) {
			t.Fatal("filename change missed")
		}
	})

	t.Run("rendered into the runtime config, exclude in order", func(t *testing.T) {
		in := fabric("1.21.4", "lithium", modpack("1", "mods/b-*.jar", "config/a/*"))
		want := &runtimev1.Modpack{URL: "https://cdn.modrinth.com/pack-1.mrpack", Checksum: "sha512:" + strings.Repeat("e", 128),
			Exclude: []string{"config/a/*", "mods/b-*.jar"}}
		got := applied(t, in).Server.Modpack
		if got == nil || got.URL != want.URL || got.Checksum != want.Checksum || !slices.Equal(got.Exclude, want.Exclude) {
			t.Fatalf("modpack = %+v, want %+v", got, want)
		}
		// exclude is a set: its order changes neither the config nor its hash.
		reordered := fabric("1.21.4", "lithium", modpack("1", "config/a/*", "mods/b-*.jar"))
		if applied(t, reordered).Hash() != applied(t, in).Hash() {
			t.Error("reordering spec.modpack.exclude changes the configuration")
		}
		if in.Server.Spec.Modpack.Exclude[0] != "mods/b-*.jar" {
			t.Error("rendering sorted the spec's own list")
		}
	})
	t.Run("held back with software and addons", func(t *testing.T) {
		in := fabric("1.21.4", "lithium", modpack("1"))
		in.Applied = applied(t, in)
		in.Server.Spec.Software = v1alpha1.Software{Type: v1alpha1.SoftwareNeoForge, Version: "1.21.4"}
		in.Server.Spec.Addons = []v1alpha1.Addon{mod("ferritecore")}
		in.Server.Spec.Modpack = modpack("2")
		in.World = &v1alpha1.WorldStatus{SoftwareType: v1alpha1.SoftwareFabric, DataVersion: 4189}
		r := Compute(in)
		if r.Blocked != nil || len(r.Violations) != 3 || r.Violations[0].Reason != v1alpha1.ServerReasonIncompatibleSoftware ||
			r.Violations[1].Path != "spec.addons" || r.Violations[2].Path != "spec.modpack" ||
			r.Violations[2].Reason != v1alpha1.ServerReasonIncompatibleSoftware {
			t.Fatalf("violations = %+v", r.Violations)
		}
		if r.Desired.Runtime.Image != fabricImage || r.Desired.Server.Addons[0].Name != "lithium" ||
			r.Desired.Server.Modpack == nil || r.Desired.Server.Modpack.URL != "https://cdn.modrinth.com/pack-1.mrpack" {
			t.Errorf("software, addons and modpack must keep their previous values: %+v", r.Desired.Server)
		}
	})
	t.Run("a removed modpack is held back too", func(t *testing.T) {
		in := fabric("1.21.4", "lithium", modpack("1"))
		in.Applied = applied(t, in)
		in.Server.Spec.Software = v1alpha1.Software{Type: v1alpha1.SoftwareNeoForge, Version: "1.21.4"}
		in.Server.Spec.Modpack = nil
		in.World = &v1alpha1.WorldStatus{SoftwareType: v1alpha1.SoftwareFabric, DataVersion: 4189}
		r := Compute(in)
		if len(r.Violations) != 2 || r.Violations[1].Path != "spec.modpack" || r.Desired.Server.Modpack == nil {
			t.Fatalf("violations = %+v, modpack = %+v", r.Violations, r.Desired.Server.Modpack)
		}
	})
	t.Run("an unchanged modpack is not reported", func(t *testing.T) {
		in := fabric("1.21.4", "lithium", modpack("1", "b", "a"))
		in.Applied = applied(t, in)
		in.Server.Spec.Software = v1alpha1.Software{Type: v1alpha1.SoftwareNeoForge, Version: "1.21.4"}
		in.Server.Spec.Modpack = modpack("1", "a", "b")
		in.World = &v1alpha1.WorldStatus{SoftwareType: v1alpha1.SoftwareFabric, DataVersion: 4189}
		onlyViolation(t, Compute(in), "spec.software", v1alpha1.ServerReasonIncompatibleSoftware)
	})
	t.Run("a newer game version takes the new mods and modpack", func(t *testing.T) {
		in := fabric("1.21.4", "lithium", modpack("1"))
		in.Applied = applied(t, in)
		in.World = &v1alpha1.WorldStatus{SoftwareType: v1alpha1.SoftwareFabric, DataVersion: 4189}
		next := fabric("1.21.5", "ferritecore", modpack("2"))
		in.Server = next.Server
		r := Compute(in)
		if len(r.Violations) != 0 {
			t.Fatalf("violations = %+v", r.Violations)
		}
		if s := r.Desired.Server; r.Desired.Runtime.Image != fabric5Image || r.Desired.Runtime.LoaderVersion != "0.16.14" ||
			s.Addons[0].Name != "ferritecore" || s.Modpack.URL != "https://cdn.modrinth.com/pack-2.mrpack" {
			t.Errorf("runtime = %+v, server = %+v", r.Desired.Runtime, s)
		}
	})
}

func TestComputeStorage(t *testing.T) {
	in := input()
	cur := resource.MustParse("20Gi")
	in.VolumeSize = &cur
	small := resource.MustParse("5Gi")
	in.Server.Spec.Storage = &v1alpha1.Storage{Size: &small}
	r := Compute(in)
	if onlyViolation(t, r, "spec.storage.size", v1alpha1.ServerReasonStorageShrinkRejected); r.StorageSize.String() != "20Gi" {
		t.Errorf("storage = %s, want the current 20Gi", r.StorageSize.String())
	}

	grow := resource.MustParse("30Gi")
	in.Server.Spec.Storage.Size = &grow
	if r := Compute(in); len(r.Violations) != 0 || r.StorageSize.String() != "30Gi" {
		t.Errorf("growing: %+v %s", r.Violations, r.StorageSize.String())
	}
}

// A restore Job fills the volume of a backup source before the first
// start; the runtime refuses a bootstrap without a source it can apply.
func TestComputeBootstrapFromBackup(t *testing.T) {
	in := input()
	in.Server.Spec.Bootstrap = &v1alpha1.DataSource{Backup: &v1alpha1.LocalBackupReference{Name: "old", UID: "6f1c2b9e-3a4d-4e5f-8a7b-9c0d1e2f3a4b"}}
	if b := applied(t, in).Server.Bootstrap; b != nil {
		t.Errorf("bootstrap = %+v, want none", b)
	}
}

// The access generation changes only with the lists: the runtime re-asserts
// them when it changes, and a restart request or a MOTD change must not undo
// in-game changes. An access file written before generations (0) takes
// srv's.
func TestAccessGeneration(t *testing.T) {
	srv := server()
	srv.Generation = 7
	srv.Spec.Access = &v1alpha1.Access{Operators: []v1alpha1.ServerOperator{{UUID: "069a79f4-44e9-4726-a5be-fca90e38aaf5", Name: "Notch"}},
		Allowlist: &v1alpha1.Allowlist{Enabled: true, Players: []v1alpha1.Player{{Name: "Dinnerbone"}}}}
	live := Access(srv, nil)
	if live.Generation != 7 || live.Operators[0].Level != 4 || !live.Allowlist.Enforce {
		t.Fatalf("first access file must use the server generation and CRD defaults: %+v", live)
	}
	live.Generation = 3
	if a := Access(srv, &live); a.Generation != 3 {
		t.Errorf("unchanged lists: generation %d, want the live one, 3", a.Generation)
	}
	old := live
	old.Generation = 0
	if a := Access(srv, &old); a.Generation != 7 {
		t.Errorf("unchanged lists without a generation: generation %d, want the server's, 7", a.Generation)
	}
	for name, change := range map[string]func(*v1alpha1.Access){
		"operator level": func(a *v1alpha1.Access) { a.Operators[0].Level = 2 },
		"player removed": func(a *v1alpha1.Access) { a.Allowlist.Players = nil },
		"allowlist off":  func(a *v1alpha1.Access) { a.Allowlist.Enabled = false },
		"no access":      func(a *v1alpha1.Access) { *a = v1alpha1.Access{} },
	} {
		changed := srv.DeepCopy()
		change(changed.Spec.Access)
		if a := Access(changed, &live); a.Generation != 7 {
			t.Errorf("%s: generation %d, want the server's, 7", name, a.Generation)
		}
	}
}

// The Bedrock lists take part in the generation like the others, also after
// the round trip through the ConfigMap.
func TestBedrockAccessGeneration(t *testing.T) {
	srv := server()
	srv.Generation = 7
	srv.Spec.BedrockAccess = &v1alpha1.BedrockAccess{Operators: []v1alpha1.BedrockOperator{{XUID: "2535400000000001", Name: "Good Player"}},
		Allowlist: &v1alpha1.BedrockAllowlist{Enabled: true, Players: []v1alpha1.BedrockPlayer{{Name: "Sam"}}}}
	written := func() *runtimev1.Access {
		data, err := json.Marshal(Access(srv, nil))
		if err != nil {
			t.Fatal(err)
		}
		var a runtimev1.Access
		if err := json.Unmarshal(data, &a); err != nil {
			t.Fatal(err)
		}
		a.Generation = 3
		return &a
	}
	live := written()
	if a := Access(srv, live); a.Generation != 3 || a.Bedrock.Operators[0].XUID != "2535400000000001" || a.Bedrock.Allowlist.Players[0].Name != "Sam" {
		t.Errorf("unchanged lists: %+v", a)
	}
	srv.Spec.BedrockAccess.Allowlist.Players = nil
	if a := Access(srv, live); a.Generation != 7 {
		t.Errorf("player removed: generation %d, want 7", a.Generation)
	}
	srv.Spec.BedrockAccess = &v1alpha1.BedrockAccess{}
	if a := Access(srv, written()); a.Generation != 3 {
		t.Errorf("empty lists: generation %d, want the live one, 3", a.Generation)
	}
}

func TestHeapSizing(t *testing.T) {
	in := input()
	in.Server.Spec.JVM = &v1alpha1.JVM{GarbageCollector: v1alpha1.GarbageCollectorZGC}
	auto := applied(t, in)
	if j := auto.Server.JVM; !j.AdaptiveHeap || j.HeapPercentage != 75 || j.GarbageCollector != runtimev1.GarbageCollectorZGC {
		t.Fatalf("expected adaptive heap with a numeric fallback: %+v", j)
	}
	// Earlier CRDs persisted 75 even when users left the field unset.
	in.Server.Spec.JVM.HeapPercentage = 75
	fixed := applied(t, in)
	if j := fixed.Server.JVM; j.AdaptiveHeap || j.HeapPercentage != 75 || fixed.Hash() == auto.Hash() {
		t.Fatalf("stored 75 must remain fixed and distinct from adaptive sizing: %+v", j)
	}
}

// TestHashIsPinned fixes the hash of a full configuration. The hash names
// the config a Pod runs, so any change to it (field names, order, JSON
// escaping) restarts every server on an Immediate class at upgrade.
func TestHashIsPinned(t *testing.T) {
	in := input()
	s := &in.Server.Spec
	s.Game = &v1alpha1.GameSettings{MOTD: new(v1alpha1.MOTD("Tom & Jerry <3> ünïcode")), MaxPlayers: new(int32(50)),
		Difficulty: new(v1alpha1.DifficultyHard), GameMode: new(v1alpha1.GameModeSurvival), Hardcore: new(true)}
	s.Properties = []v1alpha1.ServerProperty{{Name: "view-distance", Value: "12"}}
	s.Addons = []v1alpha1.Addon{{Name: "luckperms", Kind: v1alpha1.AddonPlugin, URL: "https://example.com/lp.jar?a=1&b=2",
		Checksum: v1alpha1.Checksum("sha256:" + strings.Repeat("a", 64))}}
	s.JVM = &v1alpha1.JVM{HeapPercentage: 80, SystemProperties: []v1alpha1.SystemProperty{{Name: "x", Value: "<y>"}}}
	s.TimeZone = "Europe/Berlin"
	cpuLimit := resource.MustParse("2")
	s.Resources = &v1alpha1.ServerResources{Memory: resource.MustParse("4Gi"), CPU: resource.MustParse("1500m"), CPULimit: &cpuLimit}
	in.Class.Spec.Placement = &v1alpha1.Placement{NodeSelector: map[string]string{"pool": "games"},
		Tolerations:      []corev1.Toleration{{Key: "games", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule}},
		RuntimeClassName: new(v1alpha1.ObjectName("gvisor"))}
	in.PullSecretName, in.CABundleName = "qumine-pull-default", "qumine-ca-bundle"
	if got := applied(t, in).Hash(); got != "1967a0bc30" {
		t.Errorf("Hash() = %q; a changed hash restarts servers on upgrade", got)
	}
}

func TestComputePortsAndConfigs(t *testing.T) {
	in := input()
	in.Server.Spec.Ports = []v1alpha1.ServerPort{
		{Name: "voice", Protocol: v1alpha1.PortProtocolUDP, Port: 30001},
		{Name: "map", Protocol: v1alpha1.PortProtocolTCP, Port: 30002, AppProtocol: v1alpha1.AppProtocolHTTP},
	}
	in.Server.Spec.Configs = []v1alpha1.ConfigFile{
		{Path: "plugins/voicechat/voicechat-server.properties", Format: v1alpha1.ConfigFormatProperties,
			Set: []v1alpha1.ConfigKey{{Key: "port", Value: "30001"}, {Key: "voice_host", Value: ""}}},
		{Path: "plugins/BlueMap/core.conf", Format: v1alpha1.ConfigFormatHOCON, Set: []v1alpha1.ConfigKey{{Key: "accept-download", Value: "true"}}},
	}
	s := applied(t, in).Server
	wantPorts := []runtimev1.Port{
		{Name: "voice", Protocol: runtimev1.PortProtocolUDP, Port: 30001},
		{Name: "map", Protocol: runtimev1.PortProtocolTCP, Port: 30002, AppProtocol: "http"},
	}
	if !slices.Equal(s.Ports, wantPorts) {
		t.Errorf("ports = %+v, want %+v", s.Ports, wantPorts)
	}
	wantConfigs := []runtimev1.ConfigFile{
		{Path: "plugins/voicechat/voicechat-server.properties", Format: runtimev1.ConfigFormatProperties,
			Set: []runtimev1.ConfigKey{{Key: "port", Value: "30001"}, {Key: "voice_host", Value: ""}}},
		{Path: "plugins/BlueMap/core.conf", Format: runtimev1.ConfigFormatHOCON, Set: []runtimev1.ConfigKey{{Key: "accept-download", Value: "true"}}},
	}
	if !slices.EqualFunc(s.Configs, wantConfigs, func(a, b runtimev1.ConfigFile) bool {
		return a.Path == b.Path && a.Format == b.Format && slices.Equal(a.Set, b.Set)
	}) {
		t.Errorf("configs = %+v, want %+v", s.Configs, wantConfigs)
	}
	// Ports and configs apply at the next start, like addons.
	if applied(t, in).Hash() == applied(t, input()).Hash() {
		t.Error("ports and configs need a restart and must change the hash")
	}
	// Without them the configuration leaves both out (TestHashIsPinned).
	if s := applied(t, input()).Server; s.Ports != nil || s.Configs != nil {
		t.Errorf("ports = %+v, configs = %+v, want nil", s.Ports, s.Configs)
	}
}

func TestGatewayUnavailable(t *testing.T) {
	in := input()
	in.GatewayProblem = "gateway integration disabled"
	got := Compute(in)
	if got.Blocked == nil || got.Blocked.Reason != v1alpha1.ServerReasonGatewayUnavailable || len(got.Hostnames) != 0 {
		t.Fatalf("gateway class must be blocked without publishing routes: %+v", got)
	}
	in.Class.Spec.Exposure = nil
	if result := Compute(in); result.Blocked != nil || result.Desired == nil || len(result.Hostnames) != 0 {
		t.Fatalf("private servers must work independently: %+v", result)
	}
}

// The gateway may send a PROXY header only to a Pumpkin that reads one, and
// only Pumpkin's configuration names the Bedrock listener: the hash of other
// servers with spec.bedrock stays as it was.
func TestPumpkinNetworking(t *testing.T) {
	in := input()
	in.Server.Spec.Bedrock = &v1alpha1.Bedrock{}
	for version, want := range map[string]runtimev1.ProxyProtocol{"26.3": runtimev1.ProxyProtocolNone, "26.4": runtimev1.ProxyProtocolV2, "26.10": runtimev1.ProxyProtocolV2} {
		if got := proxyProtocol(in.Class, runtimev1.Software{Type: runtimev1.SoftwarePumpkin, Version: version}, ""); got != want {
			t.Errorf("Pumpkin %s gets %s, want %s", version, got, want)
		}
	}
	for sw, want := range map[runtimev1.SoftwareType]bool{runtimev1.SoftwarePumpkin: true, runtimev1.SoftwarePaper: false} {
		cfg := serverConfig(in, runtimev1.ServerConfig{Software: runtimev1.Software{Type: sw, Version: "26.4"}}, &Result{})
		if cfg.Bedrock != want {
			t.Errorf("%s: bedrock = %v", sw, cfg.Bedrock)
		}
	}
}

func TestNativeRuntime(t *testing.T) {
	in := input()
	in.Server.Spec.Software = v1alpha1.Software{Type: v1alpha1.SoftwareBedrock, Version: "1.26.71.1"}
	in.Catalog.Spec.Images = []v1alpha1.RuntimeImage{{Type: v1alpha1.SoftwareBedrock, Version: "1.26.71.1", Image: paperImage}}
	if r := Compute(in); r.Blocked == nil || r.Blocked.Reason != v1alpha1.ServerReasonUnsupportedExposure {
		t.Fatalf("a Java gateway cannot be the only way to reach Bedrock: %+v", r)
	}
	in.Class.Spec.Exposure.Gateway.BedrockSectionName = "bedrock"
	in.Server.Spec.RunStrategy = v1alpha1.RunOnDemand
	if a := applied(t, in); a.Pod.NodeSelector[corev1.LabelArchStable] != "amd64" || a.Server.ProxyProtocol != runtimev1.ProxyProtocolNone || Compute(in).Accepted.RunStrategy != v1alpha1.RunOnDemand {
		t.Fatal("native gateway exposure must keep amd64 placement, on-demand run mode and no Java PROXY header")
	}
	in.Class.Spec.Exposure = &v1alpha1.Exposure{Service: &v1alpha1.ExposureService{Type: corev1.ServiceTypeLoadBalancer}}
	in.Class.Spec.Placement = &v1alpha1.Placement{NodeSelector: map[string]string{"pool": "games"}}
	a := applied(t, in)
	if a.Pod.NodeSelector[corev1.LabelArchStable] != "amd64" || a.Pod.NodeSelector["pool"] != "games" || len(in.Class.Spec.Placement.NodeSelector) != 1 {
		t.Fatal("Bedrock placement must preserve the class and add amd64 only to the Pod")
	}
	for _, native := range []v1alpha1.SoftwareType{v1alpha1.SoftwareBedrock, v1alpha1.SoftwarePumpkin} {
		if !CompatibleSoftware(native, native) || CompatibleSoftware(v1alpha1.SoftwareVanilla, native) || CompatibleSoftware(native, v1alpha1.SoftwareVanilla) || CompatibleSoftware(native, v1alpha1.SoftwareFabric) {
			t.Fatalf("unsafe world compatibility for %s", native)
		}
	}
}

// Forge for 1.7.10 runs on Java 8, and on Java 21 with lwjgl3ify, which only
// the loader version tells. A pin that merely resembles one gets the ordinary
// image, where the agent refuses it.
func TestLwjgl3ifyImage(t *testing.T) {
	image := func(digit string) string { return "ghcr.io/qumine/server@sha256:" + strings.Repeat(digit, 64) }
	in := input()
	in.Catalog.Spec.Images = append(in.Catalog.Spec.Images, v1alpha1.RuntimeImage{Type: v1alpha1.SoftwareForge, Version: "1.7.10", LoaderVersion: "10.13.4.1614", DataVersion: 73, Image: image("8")})
	in.Catalog.Spec.JavaRuntimes = []v1alpha1.JavaRuntime{{JavaMajor: 8, Image: image("8")}, {JavaMajor: 21, Image: image("2")}, {JavaMajor: 25, Image: image("5")}}
	for loader, want := range map[string]string{
		"": "8", "10.13.4.1614": "8", "10.13.4.1558": "8", "10.13.4.1614+lwjgl3ify.3.1.0": "2", "10.13.4.1614+lwjgl3ify.9.9.9": "2",
		"10.13.4.1614+lwjgl3ify.3.1": "8", "10.13.4.1614-lwjgl3ify.3.1.0": "8",
	} {
		in.Server.Spec.Software = v1alpha1.Software{Type: v1alpha1.SoftwareForge, Version: "1.7.10", LoaderVersion: loader}
		if got := UpstreamImage(in.Catalog, in.Server.Spec.Software); got != image(want) {
			t.Errorf("%q: %s, want %s", loader, got, image(want))
		}
		r := Compute(in)
		if r.Desired == nil || r.Desired.Runtime.Image != image(want) {
			t.Fatalf("%q: %+v", loader, r)
		}
		// A new pin is always checked first.
		if checked := loader != "" && loader != "10.13.4.1614"; (r.RuntimeRequest != "") != checked {
			t.Errorf("%q: request %q", loader, r.RuntimeRequest)
		}
	}
}

// The controller may discover a version, but only inside a published
// family. Verify the returned data version before opening the old world.
func TestFlexibleCatalog(t *testing.T) {
	in := input()
	in.CatalogMirror = "http://game-mirror.qumine-cache.svc:8090"
	in.DownloadProxy = "https://other.example.net"
	in.Catalog.Spec.JavaRuntimes = []v1alpha1.JavaRuntime{{JavaMajor: 21, Image: fabricImage}}
	in.Server.Spec.Software = v1alpha1.Software{Type: v1alpha1.SoftwareFabric, Version: "1.21.1", LoaderVersion: "0.18.2"}
	r := Compute(in)
	if r.Desired == nil || !r.Desired.Runtime.Resolve || r.RuntimeRequest == "" || r.Desired.Runtime.Image != fabricImage {
		t.Fatalf("no check planned for an unlisted version: %+v", r)
	}
	if r.Desired.Pod.DownloadProxy != in.DownloadProxy {
		t.Fatal("custom loader was sent to the bundled-only cache")
	}
	if _, _, starts := SelectRuntime(in); starts {
		t.Fatal("restore accepted an unchecked runtime")
	}
	in.Server.Status.CheckedRuntime = &v1alpha1.CheckedRuntime{Request: r.RuntimeRequest, Runtime: v1alpha1.RuntimeStatus{
		Type: v1alpha1.SoftwareFabric, Version: "1.21.1", LoaderVersion: "0.18.2", Image: fabricImage, InstallSHA256: strings.Repeat("a", 64), DataVersion: 3955,
	}}
	in.World = &v1alpha1.WorldStatus{SoftwareType: v1alpha1.SoftwareFabric, DataVersion: 4189}
	if r := Compute(in); r.Blocked == nil || r.Blocked.Reason != v1alpha1.ServerReasonDowngradeRejected {
		t.Fatalf("accepted a downgrade: %+v", r)
	}
	in.World = nil
	if r := Compute(in); r.RuntimeRequest != "" || r.Desired == nil || r.Desired.Runtime.DataVersion != 3955 || r.Desired.Pod.DownloadProxy != in.DownloadProxy {
		t.Fatal("did not reuse the checked pin")
	}
	in.Server.Spec.Software.LoaderVersion = "0.18.4"
	if r := Compute(in); r.RuntimeRequest == "" || r.RuntimeRequest == in.Server.Status.CheckedRuntime.Request {
		t.Fatal("stale check authorized another loader")
	}
	for _, sw := range []v1alpha1.Software{
		{Type: v1alpha1.SoftwareQuilt, Version: "1.21.1"},
		{Type: v1alpha1.SoftwareBedrock, Version: "1.26.71.1"},
		{Type: v1alpha1.SoftwareFabric, Version: "26.4"},
	} {
		in.Server.Spec.Software = sw
		if r := Compute(in); r.Blocked == nil {
			t.Fatalf("unavailable selection was enabled: %+v", sw)
		}
	}
}

// Java worlds have no data version before 1.9, so the applied release keeps an
// older line away from them.
func TestUndatedWorlds(t *testing.T) {
	in := input()
	const image = "ghcr.io/qumine/server@sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	in.Catalog.Spec.Images = nil
	for version, data := range map[v1alpha1.GameVersion]int32{"1.6.4": 64, "1.7.10": 73, "1.8.8": 94, "1.8.9": 95} {
		in.Catalog.Spec.Images = append(in.Catalog.Spec.Images, v1alpha1.RuntimeImage{Type: v1alpha1.SoftwareVanilla, Version: version, Image: image, DataVersion: data})
	}
	for _, tc := range []struct {
		from, to v1alpha1.GameVersion
		ok       bool
	}{{"1.7.10", "1.6.4", false}, {"1.6.4", "1.7.10", true}, {"1.8.9", "1.8.8", true}, {"1.8.9", "1.7.10", false}} {
		in.Applied, in.World = nil, nil
		in.Server.Spec.Software = v1alpha1.Software{Type: v1alpha1.SoftwareVanilla, Version: tc.from}
		r := Compute(in)
		if r.Desired == nil || len(r.Violations) != 0 {
			t.Fatalf("%s does not start: %+v", tc.from, r.Violations)
		}
		in.Applied, in.World = r.Desired, &v1alpha1.WorldStatus{SoftwareType: v1alpha1.SoftwareVanilla}
		in.Server.Spec.Software.Version = tc.to
		r = Compute(in)
		if rejected := len(r.Violations) == 1 && r.Violations[0].Reason == v1alpha1.ServerReasonDowngradeRejected; rejected == tc.ok || !rejected && len(r.Violations) != 0 {
			t.Errorf("%s to %s: %+v", tc.from, tc.to, r.Violations)
		}
	}
}

// BlueMap's version rule needs the data version, which a release newer than
// the catalog only has after its check Job.
func TestBlueMapVersions(t *testing.T) {
	const image = "ghcr.io/qumine/server@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	in := input()
	in.Server.Spec.BlueMap = &v1alpha1.BlueMap{AcceptDownload: true}
	in.Catalog.Spec.Images = append(in.Catalog.Spec.Images,
		v1alpha1.RuntimeImage{Type: v1alpha1.SoftwareVanilla, Version: "26.4", Image: image, DataVersion: 5023},
		v1alpha1.RuntimeImage{Type: v1alpha1.SoftwareVanilla, Version: "1.21.4", Image: paperImage, DataVersion: 4189})
	in.Catalog.Spec.JavaRuntimes = []v1alpha1.JavaRuntime{{JavaMajor: 25, Image: image}}
	for _, tt := range []struct {
		version v1alpha1.GameVersion
		checked int32 // what the check Job reported, 0 before it ran
		request bool
		blocked bool
	}{
		{version: "26.4"},
		{version: "1.21.4", blocked: true},
		{version: "26.4.1", request: true},
		{version: "26.4.1", checked: 5025},
		{version: "26.1.1", checked: 4788, blocked: true},
	} {
		in.Server.Spec.Software = v1alpha1.Software{Type: v1alpha1.SoftwareVanilla, Version: tt.version}
		in.Server.Status.CheckedRuntime = nil
		r := Compute(in)
		if tt.checked != 0 {
			in.Server.Status.CheckedRuntime = &v1alpha1.CheckedRuntime{Request: r.RuntimeRequest, Runtime: v1alpha1.RuntimeStatus{
				Type: v1alpha1.SoftwareVanilla, Version: tt.version, Image: image, InstallSHA256: strings.Repeat("a", 64), DataVersion: tt.checked,
			}}
			r = Compute(in)
		}
		if blocked := r.Blocked != nil && r.Blocked.Path == "spec.blueMap"; blocked != tt.blocked || !blocked && (r.Desired == nil || !r.Desired.Pod.BlueMap) {
			t.Errorf("%s with data version %d: %+v", tt.version, tt.checked, r)
		}
		if !tt.blocked && (r.RuntimeRequest != "") != tt.request {
			t.Errorf("%s with data version %d: check requested = %v", tt.version, tt.checked, r.RuntimeRequest != "")
		}
	}
}

func TestDownloadMirrorUsesEffectiveSoftware(t *testing.T) {
	in := input()
	in.DownloadProxy = "https://default.example/games"
	in.CatalogMirror = "http://game-mirror.qumine-cache.svc:8090"
	if got := applied(t, in).Pod.DownloadProxy; got != in.CatalogMirror {
		t.Fatal(got)
	}
	in.DownloadMirrors = map[string]string{"Paper": "https://paper.example", "Vanilla": ""}
	if got := applied(t, in).Pod.DownloadProxy; got != "https://paper.example" {
		t.Fatal(got)
	}
	in.DownloadMirrors["Paper"] = ""
	if got := applied(t, in).Pod.DownloadProxy; got != "" {
		t.Fatalf("explicit direct override: %s", got)
	}
	delete(in.DownloadMirrors, "Paper")
	in.CatalogMirror = ""
	if got := applied(t, in).Pod.DownloadProxy; got != in.DownloadProxy {
		t.Fatal(got)
	}
	// A Paper world holds the change to Fabric back.
	in.Applied = applied(t, in)
	in.World = &v1alpha1.WorldStatus{SoftwareType: v1alpha1.SoftwarePaper, DataVersion: 4189}
	in.Server.Spec.Software.Type = v1alpha1.SoftwareFabric
	in.DownloadMirrors = map[string]string{"Paper": "https://paper.example", "Fabric": "https://fabric.example"}
	if got := applied(t, in).Pod.DownloadProxy; got != "https://paper.example" {
		t.Fatalf("a held Paper server downloads from %q", got)
	}
}

// A cache is only asked first, so whatever is strict wins.
func TestDownloadCacheYieldsToStrictSettings(t *testing.T) {
	const cache = "http://downloads.cache.svc:8090"
	in := input()
	in.DownloadCache = cache
	if got := applied(t, in).Pod.DownloadCache; got != "" {
		t.Errorf("a class without the setting uses %q", got)
	}
	in.Class.Spec.Downloads = &v1alpha1.ClassDownloads{Cache: v1alpha1.DownloadCachePrefer}
	if got := applied(t, in).Pod; got.DownloadCache != cache || got.DownloadProxy != "" {
		t.Errorf("a class that prefers the cache has %+v", got)
	}
	in.DownloadMirrors = map[string]string{"Paper": ""}
	if got := applied(t, in).Pod.DownloadCache; got != "" {
		t.Errorf("Paper with a direct route uses %q", got)
	}
	in.DownloadMirrors = map[string]string{"Fabric": "https://fabric.example"}
	if got := applied(t, in).Pod.DownloadCache; got != cache {
		t.Errorf("Paper uses %q beside a mirror for Fabric", got)
	}
	in.DownloadMirrors["Paper"] = "https://paper.example"
	if got := applied(t, in).Pod.DownloadCache; got != "" {
		t.Errorf("Paper with a strict mirror also uses %q", got)
	}
}

func TestGeyserMigrationPreservesBackend(t *testing.T) {
	spec := v1alpha1.MinecraftServerSpec{
		Software: v1alpha1.Software{Type: v1alpha1.SoftwarePaper, Version: "26.3"},
		Addons:   []v1alpha1.Addon{{Kind: v1alpha1.AddonPlugin, Name: "mr-wKkoqHrH"}, {Kind: v1alpha1.AddonPlugin, Name: "geysermc-floodgate"}},
	}
	original := RequestedContentSHA256(&spec)
	spec.Bedrock = &v1alpha1.Bedrock{}
	migrated := requestedContent(&spec)
	if len(migrated.Addons) != 1 || migrated.Addons[0].Name != "geysermc-floodgate" || len(spec.Addons) != 2 || original == RequestedContentSHA256(&spec) {
		t.Fatal("the content update must retire only managed Geyser")
	}
	spec.Addons = spec.Addons[1:]
	if RequestedContentSHA256(&spec) != ContentSHA256(migrated) {
		t.Fatal("Hosting and Operator disagree about the migrated content")
	}
}

// Agents before Server 0.3.0 exit on the flag, and software that is only
// backed up while stopped has no use for it.
func TestLiveBackupTimeout(t *testing.T) {
	in := input()
	in.Class.Spec.Backups = &v1alpha1.ClassBackups{LocationName: "worlds"}
	if got := applied(t, in).Pod.LiveBackupTimeout; got != "" {
		t.Fatalf("an unset timeout reached the Pod as %q", got)
	}
	in.Class.Spec.Backups.LiveBackupTimeout = &metav1.Duration{Duration: 90 * time.Minute}
	if got := applied(t, in).Pod.LiveBackupTimeout; got != "1h30m0s" {
		t.Fatalf("timeout = %q", got)
	}
	in.Catalog.Spec.Images = append(in.Catalog.Spec.Images, v1alpha1.RuntimeImage{Type: v1alpha1.SoftwareFolia, Version: "1.21.4", Image: paperImage, DataVersion: 4189})
	in.Server.Spec.Software.Type = v1alpha1.SoftwareFolia
	if got := applied(t, in).Pod.LiveBackupTimeout; got != "" {
		t.Fatalf("Folia got a live backup timeout %q", got)
	}
}

func TestServerMetricsPort(t *testing.T) {
	in := input()
	before := applied(t, in)
	in.ServerMetrics = true
	after := applied(t, in)
	if !after.Pod.ServerMetrics || before.Pod.ServerMetrics {
		t.Fatal("metrics must be opt-in")
	}
	for _, p := range []v1alpha1.ServerPort{{Name: "web", Port: 9090, Protocol: "TCP"}, {Name: "metrics", Port: 9000, Protocol: "TCP"}} {
		in.Server.Spec.Ports = []v1alpha1.ServerPort{p}
		if r := Compute(in); r.Blocked == nil || r.Blocked.Path != "spec.ports" {
			t.Errorf("allowed conflict with %+v", p)
		}
	}
}

// The version that last ran a Bedrock world guards it from a downgrade, also
// while the catalog still offers the older one for restores.
func TestBedrockDowngrade(t *testing.T) {
	in := input()
	selectVersion := func(version v1alpha1.GameVersion) Result {
		in.Server.Spec.Software = v1alpha1.Software{Type: v1alpha1.SoftwareBedrock, Version: version}
		return Compute(in)
	}
	in.Class.Spec.Exposure.Gateway.BedrockSectionName = "bedrock"
	in.Catalog.Spec.Images = nil
	for _, v := range []v1alpha1.GameVersion{"1.26.51.1", "1.26.70.3", "1.26.71.1"} {
		in.Catalog.Spec.Images = append(in.Catalog.Spec.Images, v1alpha1.RuntimeImage{Type: v1alpha1.SoftwareBedrock, Version: v, Build: "1", Image: paperImage})
	}
	r := selectVersion("1.26.70.3")
	if r.Desired == nil {
		t.Fatalf("a new server was refused: %+v", r.Blocked)
	}
	in.Applied, in.World = r.Desired, &v1alpha1.WorldStatus{SoftwareType: v1alpha1.SoftwareBedrock}
	if r := selectVersion("1.26.71.1"); len(r.Violations) > 0 || r.Desired == nil || r.Desired.Runtime.Version != "1.26.71.1" {
		t.Errorf("update refused: %+v", r.Violations)
	}
	if r := selectVersion("1.26.51.1"); len(r.Violations) != 1 || r.Violations[0].Reason != v1alpha1.ServerReasonDowngradeRejected {
		t.Errorf("downgrade: %+v", r.Violations)
	}
}

// Pumpkin releases outside the catalog run in the catalog's native image,
// pinned by the check Job. Without a data version, the version that last ran
// the world is what guards it from a downgrade.
func TestFlexiblePumpkin(t *testing.T) {
	in := input()
	sw := v1alpha1.Software{Type: v1alpha1.SoftwarePumpkin, Version: "26.3"}
	in.Server.Spec.Software = sw
	in.Catalog.Spec.Images = []v1alpha1.RuntimeImage{{Type: v1alpha1.SoftwarePumpkin, Version: "26.4", Build: "0.3.0", Image: paperImage}}
	if r := Compute(in); r.Blocked == nil || r.Blocked.Reason != v1alpha1.ServerReasonVersionNotInCatalog {
		t.Fatalf("a strict catalog accepted another release: %+v", r)
	}
	in.Catalog.Spec.JavaRuntimes = []v1alpha1.JavaRuntime{{JavaMajor: 21, Image: fabricImage}}
	r := Compute(in)
	if r.Desired == nil || !r.Desired.Runtime.Resolve || r.Desired.Runtime.Image != paperImage {
		t.Fatalf("no check planned in the native image: %+v", r)
	}
	base := RuntimeStatus(r.Desired.Runtime)
	pin := v1alpha1.RuntimeStatus{Type: sw.Type, Version: sw.Version, Image: paperImage, Build: "0.2.2+26.3-26.60", InstallSHA256: strings.Repeat("a", 64)}
	for name, change := range map[string]func(*v1alpha1.RuntimeStatus){
		"no build":       func(rt *v1alpha1.RuntimeStatus) { rt.Build = "" },
		"a data version": func(rt *v1alpha1.RuntimeStatus) { rt.DataVersion = 4189 },
		"no pin":         func(rt *v1alpha1.RuntimeStatus) { rt.InstallSHA256 = "" },
	} {
		bad := pin
		change(&bad)
		if ValidSelection(sw, base, bad) {
			t.Errorf("accepted a selection with %s", name)
		}
	}
	in.Server.Status.CheckedRuntime = &v1alpha1.CheckedRuntime{Request: r.RuntimeRequest, Runtime: pin}
	if r = Compute(in); r.RuntimeRequest != "" || r.Desired == nil || r.Desired.Runtime.InstallSHA256 != pin.InstallSHA256 || r.Desired.Runtime.Build != pin.Build {
		t.Fatalf("did not reuse the checked pin: %+v", r)
	}

	in.World = &v1alpha1.WorldStatus{SoftwareType: v1alpha1.SoftwarePumpkin}
	in.Applied = r.Desired
	in.Server.Spec.Software.Version = "26.4"
	r = Compute(in)
	if len(r.Violations) != 0 || r.Desired.Server.Software.Version != "26.4" {
		t.Fatalf("held an upgrade: %+v", r.Violations)
	}
	in.Applied = r.Desired
	in.Server.Spec.Software.Version = "26.3"
	if r := Compute(in); len(r.Violations) == 0 || r.Violations[0].Reason != v1alpha1.ServerReasonDowngradeRejected || r.Desired.Server.Software.Version != "26.4" {
		t.Fatalf("accepted a downgrade: %+v", r)
	}
}
