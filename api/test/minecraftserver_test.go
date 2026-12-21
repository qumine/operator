package test

import (
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	quminev1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
)

var (
	sha256sum = "sha256:" + strings.Repeat("a", 64)
	sha512sum = "sha512:" + strings.Repeat("b", 128)
)

var validServer = `
apiVersion: qumine.io/v1alpha1
kind: MinecraftServer
metadata:
  name: srv-valid
  namespace: qumine-test
spec:
  className: standard
  eula:
    accepted: true
  runStrategy: OnDemand
  resources:
    memory: 4Gi
    cpu: "1"
    cpuLimit: "2"
  idleTimeout: 20m
  software:
    type: Paper
    version: "1.21.4"
  hostnames: [acme.play.example.com, play.acme.example]
  game:
    motd: "§aWelcome to Acme\n§7Survival since 2026"
    maxPlayers: 20
    difficulty: Hard
    gameMode: Survival
    hardcore: false
  access:
    operators:
    - name: Notch
      uuid: 069a79f4-44e9-4726-a5be-fca90e38aaf5
    allowlist:
      enabled: true
      players:
      - name: jeb_
      - name: .BedrockSteve
  properties:
  - name: spawn-protection
    value: "0"
  - name: view-distance
    value: "12"
  - name: resource-pack-prompt
    value: 'C:\packs\ends-with-backslash\'
  addons:
  - name: terralith
    kind: Plugin
    url: https://cdn.modrinth.com/data/8oi3bsk5/versions/abc/Terralith-paper.jar
    checksum: ` + sha512sum + `
  - name: terralith
    kind: Datapack
    url: https://cdn.modrinth.com/data/8oi3bsk5/versions/def/Terralith.zip
    checksum: ` + sha256sum + `
  jvm:
    garbageCollector: ZGC
    systemProperties:
    - name: IReallyKnowWhatIAmDoingISwear
      value: "true"
    - name: net.kyori.adventure.text.warnWhenLegacyFormattingDetected
      value: "false"
  storage:
    size: 20Gi
  backups:
    schedule: "0 4 * * 1-5"
    keep: 7
  bootstrap:
    newWorld:
      seed: "-4172144997902289642"
      levelType: minecraft:amplified
  timeZone: Europe/Berlin
  stoppedMessage:
    motd: "§cSuspended"
    disconnectMessage: "This server is suspended.\nVisit the panel to reactivate it."
  restartRequest: 6c1f0e6e-1d1b-4f4e-9d0a-2b5b8e0f2c11
`

func TestMinecraftServerModsOnLoaders(t *testing.T) {
	for i, software := range []string{"Fabric", "Forge", "NeoForge"} {
		t.Run(software, func(t *testing.T) {
			mustCreate(t, variant(t, validServer, fmt.Sprintf("srv-mods-%d", i), func(o map[string]any) {
				set(o, software, "spec", "software", "type")
				set(o, []any{
					// A datapack and a mod may share a name.
					map[string]any{"name": "terralith", "kind": "Mod",
						"url": "https://cdn.modrinth.com/data/8oi3bsk5/versions/abc/Terralith.jar", "checksum": sha512sum},
					map[string]any{"name": "terralith", "kind": "Datapack",
						"url": "https://cdn.modrinth.com/data/8oi3bsk5/versions/def/Terralith.zip", "checksum": sha256sum},
				}, "spec", "addons")
			}))
		})
	}
}

var validModpack = map[string]any{
	"url":      "https://cdn.modrinth.com/data/1KVo5zza/versions/abc/Fabulously%20Optimized-6.4.0.mrpack",
	"checksum": sha512sum,
	"exclude":  []any{"mods/journeymap-*.jar", "config/xaero/*", "[!a]?+^.toml"},
}

func TestMinecraftServerModpack(t *testing.T) {
	for i, software := range []string{"Fabric", "Forge", "NeoForge"} {
		t.Run(software, func(t *testing.T) {
			u := mustCreate(t, variant(t, validServer, fmt.Sprintf("srv-modpack-%d", i), func(o map[string]any) {
				set(o, software, "spec", "software", "type")
				remove(o, "spec", "addons")
				set(o, validModpack, "spec", "modpack")
			}))
			var s quminev1alpha1.MinecraftServer
			get(t, u, &s)
			if m := s.Spec.Modpack; m == nil || string(m.URL) != validModpack["url"] || len(m.Exclude) != 3 {
				t.Errorf("modpack = %+v", m)
			}
		})
	}

	modpack := func(software string, f func(m map[string]any)) func(o map[string]any) {
		return func(o map[string]any) {
			set(o, software, "spec", "software", "type")
			remove(o, "spec", "addons")
			m := maps.Clone(validModpack)
			if f != nil {
				f(m)
			}
			set(o, m, "spec", "modpack")
		}
	}
	zipPack := func(loader, file string, keepURL bool) func(map[string]any) {
		return func(o map[string]any) {
			modpack("Forge", func(m map[string]any) {
				m["format"] = "ServerZip"
				if !keepURL {
					delete(m, "url")
				}
				if file != "" {
					m["file"] = file
				}
			})(o)
			if loader != "" {
				set(o, loader, "spec", "software", "loaderVersion")
			}
		}
	}
	for i, file := range []string{"", "Pack 1.zip"} {
		u := mustCreate(t, variant(t, validServer, fmt.Sprintf("zip-%d", i), zipPack("47.4.28", file, file == "")))
		var s quminev1alpha1.MinecraftServer
		get(t, u, &s)
		if m := s.Spec.Modpack; m == nil || m.Format != "ServerZip" || m.File != file || (m.URL == "") != (file != "") {
			t.Fatalf("ZIP source did not round-trip: %+v", m)
		}
	}
	exclude := func(patterns ...any) func(m map[string]any) {
		return func(m map[string]any) { m["exclude"] = patterns }
	}
	many := make([]any, 0, 65)
	for i := range 65 {
		many = append(many, fmt.Sprintf("mods/%d.jar", i))
	}
	for i, tc := range []struct {
		name string
		f    func(o map[string]any)
		want string
	}{
		{"zip without loader", zipPack("", "pack.zip", false), "exact software.loaderVersion"},
		{"zip with floating loader", zipPack("latest", "", true), "exact software.loaderVersion"},
		{"zip with two sources", zipPack("47.4.28", "pack.zip", true), "exactly one"},
		{"zip without source", zipPack("47.4.28", "", false), "exactly one"},
		{"zip with parent path", zipPack("47.4.28", "../pack.zip", false), "spec.modpack.file"},
		{"zip with backslash", zipPack("47.4.28", `dir\pack.zip`, false), "spec.modpack.file"},
		{"file without ServerZip", modpack("Fabric", func(m map[string]any) { delete(m, "url"); m["file"] = "pack.zip" }), "file requires format ServerZip"},
		{"unknown archive format", modpack("Fabric", func(m map[string]any) { m["format"] = "Other" }), "spec.modpack.format"},
		{"modpack on Paper", modpack("Paper", nil), "modpacks require Fabric, Quilt, Forge or NeoForge"},

		{"modpack over http", modpack("Fabric", func(m map[string]any) { m["url"] = "http://cdn.modrinth.com/a.mrpack" }), "spec.modpack.url"},
		{"modpack without checksum", modpack("Fabric", func(m map[string]any) { delete(m, "checksum") }), "spec.modpack.checksum: Required value"},
		{"modpack checksum with sha1", modpack("Fabric", func(m map[string]any) { m["checksum"] = "sha1:" + strings.Repeat("c", 40) }), "spec.modpack.checksum"},
		{"absolute exclude pattern", modpack("Fabric", exclude("/etc/passwd")), "spec.modpack.exclude[0]"},
		{"exclude pattern with a backslash", modpack("Fabric", exclude(`mods\a.jar`)), "spec.modpack.exclude[0]"},
		{"empty exclude pattern", modpack("Fabric", exclude("")), "spec.modpack.exclude[0]"},
		{"exclude pattern too long", modpack("Fabric", exclude(strings.Repeat("a", 129))), "spec.modpack.exclude[0]: Too long"},
		{"duplicate exclude patterns", modpack("Fabric", exclude("mods/a.jar", "mods/a.jar")), "spec.modpack.exclude[1]: Duplicate value"},
		{"too many exclude patterns", modpack("Fabric", exclude(many...)), "spec.modpack.exclude: Too many"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expectRejected(t, variant(t, validServer, fmt.Sprintf("srv-modpack-invalid-%02d", i), tc.f), tc.want)
		})
	}
}

func TestMinecraftServerMinimalDefaults(t *testing.T) {
	u := mustCreate(t, object(t, `
apiVersion: qumine.io/v1alpha1
kind: MinecraftServer
metadata:
  name: srv-minimal
  namespace: qumine-test
spec:
  software:
    type: Vanilla
    version: "1.21.4"
`))
	var s quminev1alpha1.MinecraftServer
	get(t, u, &s)
	// A server needs nothing but software: sizes have defaults, the class
	// is the default class.
	if s.Spec.ClassName != "" || s.Spec.RunStrategy != quminev1alpha1.RunAlways {
		t.Errorf("className %q, runStrategy %q", s.Spec.ClassName, s.Spec.RunStrategy)
	}
	r := s.Spec.Resources
	if r == nil || r.Memory.String() != "2Gi" || r.CPU.String() != "1" || r.EphemeralStorage.String() != "2Gi" || r.CPULimit != nil {
		t.Errorf("resources defaults = %+v", r)
	}
	if s.Spec.Storage == nil || s.Spec.Storage.Size == nil || s.Spec.Storage.Size.String() != "10Gi" {
		t.Errorf("storage default = %+v", s.Spec.Storage)
	}
	if s.Spec.JVM == nil || s.Spec.JVM.HeapPercentage != 0 || s.Spec.JVM.GarbageCollector != quminev1alpha1.GarbageCollectorG1 {
		t.Errorf("jvm defaults = %+v", s.Spec.JVM)
	}
	if s.Spec.IdleTimeout == nil || s.Spec.IdleTimeout.Duration.String() != "15m0s" {
		t.Errorf("idleTimeout default = %v", s.Spec.IdleTimeout)
	}
	if s.Spec.Backups == nil || s.Spec.Backups.Keep == nil || *s.Spec.Backups.Keep != 7 {
		t.Errorf("backups.keep default = %+v", s.Spec.Backups)
	}
	if s.Spec.EULA != nil {
		t.Error("the EULA is never accepted by default")
	}
	if s.Spec.Backups == nil || s.Spec.Backups.FinalBackup == nil || !*s.Spec.Backups.FinalBackup ||
		s.Spec.Backups.BeforeUpdate == nil || !*s.Spec.Backups.BeforeUpdate {
		t.Errorf("backups defaults not applied: %+v", s.Spec.Backups)
	}
	if s.Spec.Bootstrap != nil {
		t.Errorf("bootstrap should stay unset, got %+v", s.Spec.Bootstrap)
	}
	expectStableRoundTrip(t, &s)

	// A Go client that sets only some quantities must get the defaults for
	// the others, not send zero values the CEL rules reject.
	typed := &quminev1alpha1.MinecraftServer{
		Name: "srv-minimal-typed", Namespace: namespace,
		Spec: quminev1alpha1.MinecraftServerSpec{
			Software:  quminev1alpha1.Software{Type: quminev1alpha1.SoftwareVanilla, Version: "1.21.4"},
			Resources: &quminev1alpha1.ServerResources{Memory: resource.MustParse("4Gi")},
		},
	}
	if err := k8s.Create(t.Context(), typed); err != nil {
		t.Fatalf("creating a server with only memory set through the Go type: %v", err)
	}
	deleteWhenDone(t, typed)
	if r := typed.Spec.Resources; r.CPU.String() != "1" || r.EphemeralStorage.String() != "2Gi" {
		t.Errorf("typed partial resources = %+v, want the cpu and ephemeralStorage defaults", r)
	}
}

func TestMinecraftServerInvalid(t *testing.T) {
	sysProp := func(name, value string) func(map[string]any) {
		return func(o map[string]any) {
			set(o, []any{map[string]any{"name": name, "value": value}}, "spec", "jvm", "systemProperties")
		}
	}
	property := func(name, value string) func(map[string]any) {
		return func(o map[string]any) {
			set(o, []any{map[string]any{"name": name, "value": value}}, "spec", "properties")
		}
	}
	addonField := func(field, value string) func(map[string]any) {
		return func(o map[string]any) {
			addons, _, _ := unstructured.NestedSlice(o, "spec", "addons")
			addons[0].(map[string]any)[field] = value
			set(o, addons, "spec", "addons")
		}
	}
	op := func(name string) map[string]any {
		return map[string]any{"name": name, "uuid": "069a79f4-44e9-4726-a5be-fca90e38aaf5"}
	}

	cases := []struct {
		name string
		f    func(obj map[string]any)
		want string
	}{
		{"memory below 512Mi", func(o map[string]any) { set(o, "256Mi", "spec", "resources", "memory") }, "memory must be at least 512Mi"},
		{"zero cpu", func(o map[string]any) { set(o, "0", "spec", "resources", "cpu") }, "cpu must be positive"},
		{"cpuLimit below cpu", func(o map[string]any) { set(o, "500m", "spec", "resources", "cpuLimit") }, "cpuLimit must be at least cpu"},
		{"tiny ephemeral storage", func(o map[string]any) { set(o, "10Mi", "spec", "resources", "ephemeralStorage") }, "ephemeralStorage must be at least 256Mi"},
		{"padded memory", func(o map[string]any) { set(o, strings.Repeat("0", 32)+"4Gi", "spec", "resources", "memory") }, "spec.resources.memory: Too long"},
		{"name too long for a StatefulSet", func(o map[string]any) {
			set(o, "s"+strings.Repeat("a", 52), "metadata", "name")
		}, "DNS-1035 label of at most 52 characters"},
		{"plugin on Fabric", func(o map[string]any) {
			set(o, "Fabric", "spec", "software", "type")
		}, "plugins require Paper, Purpur, Leaf or Folia"},
		{"mod on Paper", addonField("kind", "Mod"), "mods require Fabric, Quilt, Forge or NeoForge"},
		{"mod name with upper case", func(o map[string]any) {
			set(o, "Fabric", "spec", "software", "type")
			addonField("kind", "Mod")(o)
			addonField("name", "Sodium")(o)
		}, "mod names must be lower case"},
		{"unknown addon kind", addonField("kind", "Shader"), `spec.addons[0].kind: Unsupported value: "Shader"`},
		{"idleTimeout too short", func(o map[string]any) { set(o, "1m", "spec", "idleTimeout") }, "idleTimeout must be between 5m and 168h"},
		{"idleTimeout not a duration", func(o map[string]any) { set(o, "soon", "spec", "idleTimeout") }, "spec.idleTimeout"},
		{"padded idleTimeout", func(o map[string]any) { set(o, "15m"+strings.Repeat("0s", 16), "spec", "idleTimeout") }, "spec.idleTimeout: Too long"},
		{"partial Bedrock hint", func(o map[string]any) { set(o, "1.21.0", "spec", "serverList", "bedrockVersion") }, "set bedrockVersion and bedrockProtocol together"},
		{"motd with three lines", func(o map[string]any) { set(o, "a\nb\nc", "spec", "game", "motd") }, "must be at most two lines"},
		{"motd with carriage return", func(o map[string]any) { set(o, "a\rserver-port=1", "spec", "game", "motd") }, "must be at most two lines"},
		{"property value injecting a line", property("pvp", "true\nenable-rcon=true"), "must not contain control characters"},
		{"operator names differ only in case", func(o map[string]any) {
			second := op("notch")
			second["uuid"] = "00000000-0000-4000-8000-000000000001"
			set(o, []any{op("Notch"), second}, "spec", "access", "operators")
		}, "operator names must be unique (case-insensitive)"},
		{"Floodgate name over 16 characters with its prefix", func(o map[string]any) {
			set(o, []any{map[string]any{"name": "." + strings.Repeat("a", 16)}}, "spec", "access", "allowlist", "players")
		}, "spec.access.allowlist.players[0].name: Too long"},
		{"allowlist names differ only in case", func(o map[string]any) {
			set(o, []any{map[string]any{"name": "jeb_"}, map[string]any{"name": "JEB_"}}, "spec", "access", "allowlist", "players")
		}, "allowlist names must be unique (case-insensitive)"},
		{"addon names differing only in case", func(o map[string]any) {
			addons, _, _ := unstructured.NestedSlice(o, "spec", "addons")
			addons[1].(map[string]any)["kind"] = "Plugin"
			addons[1].(map[string]any)["name"] = "Terralith"
			set(o, addons, "spec", "addons")
		}, "addon names must be unique per kind (case-insensitive)"},
		{"single-label hostname", func(o map[string]any) { set(o, []any{"localhost"}, "spec", "hostnames") }, "hostnames must be fully qualified DNS names"},
		{"IP address as hostname", func(o map[string]any) { set(o, []any{"203.0.113.7"}, "spec", "hostnames") }, "hostnames must be fully qualified DNS names, not IP addresses"},
		{"hostname label too long", func(o map[string]any) {
			set(o, []any{strings.Repeat("a", 64) + ".example.com"}, "spec", "hostnames")
		}, "labels of at most 63 characters"},
		{"addon over http", addonField("url", "http://example.com/plugin.jar"), "spec.addons[0].url"},
		{"addon url without host", addonField("url", "https:///plugin.jar"), "spec.addons[0].url"},
		{"addon url with credentials", addonField("url", "https://user:secret@example.com/plugin.jar"), "spec.addons[0].url"},
		{"addon checksum with sha1", addonField("checksum", "sha1:"+strings.Repeat("c", 40)), "spec.addons[0].checksum"},
		{"system property skipping the world version check", sysProp("Paper.ignoreWorldDataVersion", "true"), "is managed by the runtime"},
		{"system property name with a dash prefix", sysProp("-Xmx", "64G"), "spec.jvm.systemProperties[0].name"},
		{"system property value with newline", sysProp("foo", "a\nb"), "must not contain control characters"},
		{"storage below 1Gi", func(o map[string]any) { set(o, "512Mi", "spec", "storage", "size") }, "size must be at least 1Gi"},
		{"cron spanning lines", func(o map[string]any) { set(o, "0 4 * *\n*", "spec", "backups", "schedule") }, "spec.backups.schedule"},
		{"bootstrap with two sources", func(o map[string]any) {
			set(o, map[string]any{"name": "b1", "uid": backupUID}, "spec", "bootstrap", "backup")
		}, "exactly one of newWorld, backup or archive must be set"},
		{"bootstrap archive over http", func(o map[string]any) {
			set(o, map[string]any{"archive": map[string]any{"url": "http://x.example/w.zip", "checksum": sha256sum}}, "spec", "bootstrap")
		}, "spec.bootstrap.archive.url"},
		{"bootstrap backup without uid", func(o map[string]any) {
			set(o, map[string]any{"backup": map[string]any{"name": "b1"}}, "spec", "bootstrap")
		}, "spec.bootstrap.backup.uid: Required value"},
		{"time zone path traversal", func(o map[string]any) { set(o, "../../etc/passwd", "spec", "timeZone") }, "spec.timeZone"},
		{"seed with newline", func(o map[string]any) {
			set(o, "1\nlevel-name=other", "spec", "bootstrap", "newWorld", "seed")
		}, "must not contain control characters"},
		{"sleepRequest with a space", func(o map[string]any) { set(o, "sleep now", "spec", "sleepRequest") }, "spec.sleepRequest"},
		{"sleepRequest too long", func(o map[string]any) { set(o, strings.Repeat("a", 65), "spec", "sleepRequest") }, "spec.sleepRequest: Too long"},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			expectRejected(t, variant(t, validServer, fmt.Sprintf("srv-invalid-%02d", i), tc.f), tc.want)
		})
	}

	// One name per CEL rule and branch. The runtime/v1 tests check that the
	// rules list the names the runtime refuses.
	t.Run("reserved server properties", func(t *testing.T) {
		var props []any
		var wants []string
		for _, n := range []string{"online-mode", "rcon.password", "accepts-transfers"} {
			props = append(props, map[string]any{"name": n, "value": "1"})
			wants = append(wants, fmt.Sprintf("server property %q is managed by the operator or by a typed field", n))
		}
		expectRejected(t, variant(t, validServer, "srv-reserved-properties", func(o map[string]any) {
			set(o, props, "spec", "properties")
		}), wants...)
	})
	t.Run("reserved system properties", func(t *testing.T) {
		var props []any
		var wants []string
		// Not lower case, because the prefixes are compared case-insensitively.
		for _, name := range []string{"Java.home", "Paperclip.patchonly"} {
			props = append(props, map[string]any{"name": name, "value": "1"})
			wants = append(wants, fmt.Sprintf("system property %q is managed by the runtime", name))
		}
		expectRejected(t, variant(t, validServer, "srv-reserved-system-properties", func(o map[string]any) {
			set(o, props, "spec", "jvm", "systemProperties")
		}), wants...)
	})
}

func TestMinecraftServerUpdates(t *testing.T) {
	t.Run("bootstrap can be corrected until it is consumed", func(t *testing.T) {
		u := mustCreate(t, variant(t, validServer, "srv-upd-bootstrap", nil))

		// Before the data is initialized, bootstrap may be corrected, for
		// example to replace an expired archive URL.
		if err := mutate(t, u, func(o map[string]any) {
			set(o, "1", "spec", "bootstrap", "newWorld", "seed")
		}); err != nil {
			t.Fatalf("correcting bootstrap before initialization: %v", err)
		}
		// Removing it before the data was initialized would silently drop
		// the requested world.
		expectInvalid(t, mutate(t, u, func(o map[string]any) { remove(o, "spec", "bootstrap") }),
			"spec.bootstrap can only be removed after the data directory was initialized")
		// Once the operator reports the data initialized, bootstrap is fixed,
		// and a server-side apply that no longer carries it does not get stuck.
		if err := mutateStatus(t, u, func(o map[string]any) {
			set(o, "2026-12-04T10:00:00Z", "status", "dataInitializedTime")
		}); err != nil {
			t.Fatalf("writing dataInitializedTime: %v", err)
		}
		expectInvalid(t, mutate(t, u, func(o map[string]any) {
			set(o, "2", "spec", "bootstrap", "newWorld", "seed")
		}), "spec.bootstrap cannot be changed after the data directory was initialized")
		if err := mutate(t, u, func(o map[string]any) { remove(o, "spec", "bootstrap") }); err != nil {
			t.Fatalf("removing bootstrap after initialization: %v", err)
		}
		expectInvalid(t, mutate(t, u, func(o map[string]any) {
			set(o, map[string]any{"newWorld": map[string]any{}}, "spec", "bootstrap")
		}), "bootstrap can only be set when the server is created")
	})

	t.Run("a failed bootstrap can be removed", func(t *testing.T) {
		u := mustCreate(t, variant(t, validServer, "srv-upd-bootstrap-failed", nil))

		// The Accepted condition has many reasons; only the dedicated
		// DataInitialized condition decides whether bootstrapping failed.
		cond := func(typ, reason string) map[string]any {
			return map[string]any{
				"type": typ, "status": "False", "reason": reason,
				"message": "", "lastTransitionTime": "2026-12-04T10:00:00Z",
			}
		}
		if err := mutateStatus(t, u, func(o map[string]any) {
			set(o, []any{cond("Accepted", "BootstrapFailed"), cond("DataInitialized", "BootstrapPending")}, "status", "conditions")
		}); err != nil {
			t.Fatalf("writing conditions: %v", err)
		}
		expectInvalid(t, mutate(t, u, func(o map[string]any) { remove(o, "spec", "bootstrap") }),
			"spec.bootstrap can only be removed after the data directory was initialized")
		if err := mutateStatus(t, u, func(o map[string]any) {
			set(o, []any{cond("Accepted", "InvalidTimeZone"), cond("DataInitialized", "BootstrapFailed")}, "status", "conditions")
		}); err != nil {
			t.Fatalf("writing BootstrapFailed: %v", err)
		}
		if err := mutate(t, u, func(o map[string]any) { remove(o, "spec", "bootstrap") }); err != nil {
			t.Fatalf("removing a failed bootstrap: %v", err)
		}
	})

	t.Run("state-dependent changes are left to the operator", func(t *testing.T) {
		u := mustCreate(t, variant(t, validServer, "srv-upd-ordinary", nil))

		// The operator checks these against the server's actual world and
		// volume, so admission must never strand a correction.
		if err := mutate(t, u, func(o map[string]any) {
			remove(o, "spec", "hostnames") // the last hostname of an OnDemand server
			remove(o, "spec", "addons")
			set(o, "Fabric", "spec", "software", "type") // Paper to Fabric breaks the world
			set(o, "1.21.5", "spec", "software", "version")
			set(o, "5Gi", "spec", "storage", "size") // below the volume's size
			set(o, "second-restart", "spec", "restartRequest")
			set(o, "start-1", "spec", "startRequest")
			set(o, "2026-12-15T10:00:00Z", "spec", "sleepRequest") // an RFC 3339 timestamp
			set(o, "", "spec", "backups", "schedule")              // empty disables scheduled backups
		}); err != nil {
			t.Fatalf("updating server: %v", err)
		}
		var s quminev1alpha1.MinecraftServer
		get(t, u, &s)
		if s.Spec.SleepRequest != "2026-12-15T10:00:00Z" {
			t.Errorf("spec.sleepRequest = %q after the round trip", s.Spec.SleepRequest)
		}
		// The longest token is accepted, and clearing it is too.
		if err := mutate(t, u, func(o map[string]any) { set(o, strings.Repeat("a", 64), "spec", "sleepRequest") }); err != nil {
			t.Fatalf("a 64-character sleepRequest: %v", err)
		}
		if err := mutate(t, u, func(o map[string]any) { remove(o, "spec", "sleepRequest") }); err != nil {
			t.Fatalf("clearing sleepRequest: %v", err)
		}
	})

	t.Run("status the operator writes is accepted", func(t *testing.T) {
		u := mustCreate(t, variant(t, validServer, "srv-upd-status", func(o map[string]any) {
			set(o, "Fabric", "spec", "software", "type")
			remove(o, "spec", "addons")
		}))

		if err := mutateStatus(t, u, func(o map[string]any) {
			set(o, map[string]any{
				"appliedGeneration":    int64(1),
				"appliedClass":         map[string]any{"name": "standard", "uid": "11111111-2222-4333-8444-555555555555", "generation": int64(4)},
				"observedStartRequest": "start-1",
				"observedSleepRequest": "2026-12-15T10:00:00Z",
				"unappliedFields": []any{map[string]any{
					"path": "spec.runStrategy", "reason": "SleepRequiresGateway", "message": "OnDemand needs gateway exposure", "effectiveValue": "Always",
				}},
				"usage":                      map[string]any{"starts": int64(12), "runningSeconds": int64(86400)},
				"platformUpdatePendingSince": "2026-12-01T00:00:00Z",
				"world":                      map[string]any{"softwareType": "Fabric", "dataVersion": int64(4189)},
				"runtime": map[string]any{
					"type": "Fabric", "version": "1.21.4", "dataVersion": int64(4189), "loaderVersion": "0.16.10",
					"image": "ghcr.io/qumine/runtime@sha256:" + strings.Repeat("4", 64),
				},
				"lastTermination": map[string]any{"reason": "Error", "exitCode": int64(1), "finishedAt": "2026-12-04T09:00:00Z", "message": "addon terralith: checksum mismatch"},
				"activity":        map[string]any{"routeUID": "8f2b9a1e-4c3d-4e5f-9a6b-7c8d9e0f1a2b", "activeSequence": int64(42), "changeTime": "2026-12-04T09:30:00Z"},
				"wake":            map[string]any{"routeUID": "8f2b9a1e-4c3d-4e5f-9a6b-7c8d9e0f1a2b", "observedRequests": int64(3)},
				"players":         map[string]any{"online": int64(2), "max": int64(20)},
				"storage":         map[string]any{"claimName": "data-srv-upd-status", "capacity": "20Gi", "usedBytes": int64(1 << 30)},
				// The same hostname can be served on several listener ports.
				"addresses": []any{
					map[string]any{"hostname": "acme.play.example.com", "port": int64(25565)},
					map[string]any{"hostname": "acme.play.example.com", "port": int64(25566)},
				},
				"access": map[string]any{
					"operatorsAdded": []any{map[string]any{"uuid": "069a79f4-44e9-4726-a5be-fca90e38aaf5", "name": "Notch",
						"level": int64(2), "bypassesPlayerLimit": true}},
					"operatorsRemoved": []any{map[string]any{"uuid": "853c80ef-3c37-49fd-aa49-938b674adae6", "name": "jeb_"}},
					"playersAdded":     []any{map[string]any{"uuid": "00000000-0000-0000-0009-01f2b3c4d5e6", "name": ".BedrockPlayer"}},
					"playersRemoved":   []any{map[string]any{"uuid": "61699b2e-d327-4a01-9f1e-0ea8c3f06bc6", "name": "Dinnerbone"}},
					"allowlistEnabled": false,
					"moreAdded":        int64(3),
					"invalid":          int64(1),
					"generation":       int64(7),
					"observedTime":     "2026-12-15T10:00:00Z",
				},
			}, "status")
		}); err != nil {
			t.Fatalf("writing status: %v", err)
		}
		var s quminev1alpha1.MinecraftServer
		get(t, u, &s)
		if got := s.Spec.Access.Operators[0].Level; got != 4 {
			t.Errorf("operator level default = %d, want 4", got)
		}
		if s.Spec.Access.Allowlist.Enforce == nil || !*s.Spec.Access.Allowlist.Enforce {
			t.Error("allowlist.enforce should default to true")
		}
		if s.Status.Runtime == nil || s.Status.Runtime.LoaderVersion != "0.16.10" {
			t.Errorf("status.runtime = %+v, want loaderVersion 0.16.10 kept", s.Status.Runtime)
		}
		if s.Status.ObservedSleepRequest != "2026-12-15T10:00:00Z" {
			t.Errorf("status.observedSleepRequest = %q after the round trip", s.Status.ObservedSleepRequest)
		}
		a := s.Status.Access
		if a == nil || len(a.OperatorsAdded) != 1 || a.OperatorsAdded[0].Level != 2 || !a.OperatorsAdded[0].BypassesPlayerLimit ||
			len(a.OperatorsRemoved) != 1 || a.OperatorsRemoved[0].Name != "jeb_" ||
			len(a.PlayersAdded) != 1 || a.PlayersAdded[0].UUID != "00000000-0000-0000-0009-01f2b3c4d5e6" ||
			len(a.PlayersRemoved) != 1 || a.PlayersRemoved[0].Name != "Dinnerbone" ||
			a.AllowlistEnabled == nil || *a.AllowlistEnabled || a.MoreAdded != 3 || a.Invalid != 1 || a.Generation != 7 ||
			!a.ObservedTime.Equal(&metav1.Time{Time: time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)}) {
			t.Errorf("status.access after the round trip = %+v", a)
		}
	})

	t.Run("status.access is bounded and validated", func(t *testing.T) {
		u := mustCreate(t, variant(t, validServer, "srv-upd-status-access", nil))

		players := func(n int, group string) []any {
			out := make([]any, 0, n)
			for i := range n {
				out = append(out, map[string]any{
					"name": fmt.Sprintf("p%s_%d", group, i),
					"uuid": fmt.Sprintf("00000000-0000-4000-%s-%012d", group, i),
				})
			}
			return out
		}
		operators := func(n int) []any {
			out := players(n, "9000")
			for _, o := range out {
				o.(map[string]any)["level"] = int64(4)
			}
			return out
		}
		access := func(fields map[string]any) func(o map[string]any) {
			return func(o map[string]any) {
				fields["generation"] = int64(1)
				fields["observedTime"] = "2026-12-15T10:00:00Z"
				set(o, fields, "status", "access")
			}
		}

		// The largest drift the agent reports fits.
		if err := mutateStatus(t, u, access(map[string]any{
			"operatorsAdded":   operators(32),
			"operatorsRemoved": players(64, "a000"),
			"playersAdded":     players(32, "b000"),
			"playersRemoved":   players(256, "c000"),
		})); err != nil {
			t.Fatalf("writing the largest status.access: %v", err)
		}

		for _, tc := range []struct {
			name   string
			fields map[string]any
			want   string
		}{
			{"33 operators added", map[string]any{"operatorsAdded": operators(33)}, "status.access.operatorsAdded: Too many"},
			{"65 operators removed", map[string]any{"operatorsRemoved": players(65, "a000")}, "status.access.operatorsRemoved: Too many"},
			{"33 players added", map[string]any{"playersAdded": players(33, "b000")}, "status.access.playersAdded: Too many"},
			{"257 players removed", map[string]any{"playersRemoved": players(257, "c000")}, "status.access.playersRemoved: Too many"},
			{"operator with an upper-case uuid", map[string]any{"operatorsAdded": []any{map[string]any{
				"name": "Notch", "uuid": "069A79F4-44E9-4726-A5BE-FCA90E38AAF5", "level": int64(4)}}}, "status.access.operatorsAdded[0].uuid"},
			{"operator level 0", map[string]any{"operatorsAdded": []any{map[string]any{
				"name": "Notch", "uuid": "069a79f4-44e9-4726-a5be-fca90e38aaf5", "level": int64(0)}}}, "status.access.operatorsAdded[0].level"},
			{"removed operator without a uuid", map[string]any{"operatorsRemoved": []any{map[string]any{
				"name": "Notch", "uuid": "not-a-uuid"}}}, "status.access.operatorsRemoved[0].uuid"},
			{"player with an invalid name", map[string]any{"playersAdded": []any{map[string]any{
				"name": "bad name", "uuid": "069a79f4-44e9-4726-a5be-fca90e38aaf5"}}}, "status.access.playersAdded[0].name"},
			{"player with a short uuid", map[string]any{"playersRemoved": []any{map[string]any{
				"name": "jeb_", "uuid": "853c80ef"}}}, "status.access.playersRemoved[0].uuid"},
			{"negative moreAdded", map[string]any{"moreAdded": int64(-1)}, "status.access.moreAdded"},
			{"negative invalid", map[string]any{"invalid": int64(-1)}, "status.access.invalid"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// Older API servers report paths relative to the status subresource.
				expectInvalid(t, mutateStatus(t, u, access(tc.fields)), strings.TrimPrefix(tc.want, "status."))
			})
		}
	})
}
