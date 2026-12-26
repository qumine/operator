package test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
	runtimev1 "github.com/qumine/operator/api/runtime/v1"
)

func port(name, protocol string, number int64) map[string]any {
	return map[string]any{"name": name, "protocol": protocol, "port": number}
}

func configFile(path, format string, keys ...string) map[string]any {
	set := make([]any, 0, len(keys)/2)
	for i := 0; i+1 < len(keys); i += 2 {
		set = append(set, map[string]any{"key": keys[i], "value": keys[i+1]})
	}
	return map[string]any{"path": path, "format": format, "set": set}
}

func TestBlueMapSpec(t *testing.T) {
	vanilla := func(name string, accept bool, f func(map[string]any)) *unstructured.Unstructured {
		return variant(t, validServer, name, func(o map[string]any) {
			unstructured.RemoveNestedField(o, "spec", "addons")
			set(o, map[string]any{"type": "Vanilla", "version": "26.4"}, "spec", "software")
			set(o, map[string]any{"acceptDownload": accept}, "spec", "blueMap")
			if f != nil {
				f(o)
			}
		})
	}
	mustCreate(t, vanilla("srv-map", true, nil))
	for want, u := range map[string]*unstructured.Unstructured{
		"own Java Edition": vanilla("srv-map-terms", false, nil),
		"blueMap is for Vanilla": vanilla("srv-map-paper", true, func(o map[string]any) {
			set(o, map[string]any{"type": "Paper", "version": "26.3"}, "spec", "software")
		}),
		"port 8100 and the name map are reserved": vanilla("srv-map-port", true, func(o map[string]any) {
			set(o, []any{port("map", "TCP", 9000)}, "spec", "ports")
		}),
	} {
		t.Run(want, func(t *testing.T) { expectRejected(t, u, want) })
	}
}

func TestMinecraftServerExtensionsValid(t *testing.T) {
	u := mustCreate(t, variant(t, validServer, "srv-ext-valid", func(o map[string]any) {
		mapPort := port("map", "TCP", 30002)
		mapPort["appProtocol"] = "http"
		set(o, []any{port("voice", "UDP", 30001), mapPort, port("geyser-tcp", "TCP", 1024), port("x", "UDP", 65535)}, "spec", "ports")
		set(o, []any{
			configFile("plugins/voicechat/voicechat-server.properties", "Properties",
				"port", "30001", "bind_address", "*", "voice_host", "acme.play.example.com:30001"),
			configFile("plugins/Geyser-Spigot/config.yml", "YAML", "remote.auth-type", "floodgate", "bedrock.port", "19132"),
			configFile("plugins/BlueMap/core.conf", "HOCON", "accept-download", "true"),
			configFile("config/bluemap/webserver.conf", "HOCON", "enabled", "true", "port", "30002"),
			// An empty value is a value.
			configFile("config/x.yaml", "YAML", "a", ""),
		}, "spec", "configs")
		set(o, map[string]any{}, "spec", "bedrock")
		// validServer's "20m" would come back as "20m0s" (see the round trip).
		set(o, "20m0s", "spec", "idleTimeout")
	}))
	var s v1alpha1.MinecraftServer
	get(t, u, &s)
	if s.Spec.Bedrock == nil {
		t.Error("spec.bedrock {} was not kept")
	}
	if len(s.Spec.Ports) != 4 || s.Spec.Ports[1].AppProtocol != v1alpha1.AppProtocolHTTP ||
		s.Spec.Ports[0].Protocol != v1alpha1.PortProtocolUDP {
		t.Errorf("spec.ports = %+v", s.Spec.Ports)
	}
	if len(s.Spec.Configs) != 5 || s.Spec.Configs[1].Format != v1alpha1.ConfigFormatYAML || s.Spec.Configs[0].Set[2].Value != "acme.play.example.com:30001" {
		t.Errorf("spec.configs = %+v", s.Spec.Configs)
	}
	expectStableRoundTrip(t, &s)

	if err := mutateStatus(t, u, func(o map[string]any) {
		set(o, []any{
			map[string]any{"name": "voice", "protocol": "UDP", "address": "192.0.2.10", "port": int64(30001)},
			map[string]any{"name": "map", "protocol": "TCP", "port": int64(31002)},
		}, "status", "ports")
		set(o, []any{map[string]any{"hostname": "acme.play.example.com", "port": int64(19132)}}, "status", "bedrockAddresses")
	}); err != nil {
		t.Fatalf("writing status.ports and status.bedrockAddresses: %v", err)
	}
	get(t, u, &s)
	if len(s.Status.Ports) != 2 || s.Status.Ports[0].Address != "192.0.2.10" || s.Status.Ports[1].Port != 31002 {
		t.Errorf("status.ports = %+v", s.Status.Ports)
	}
	if len(s.Status.BedrockAddresses) != 1 || s.Status.BedrockAddresses[0].Port != runtimev1.BedrockPort {
		t.Errorf("status.bedrockAddresses = %+v", s.Status.BedrockAddresses)
	}
	expectInvalid(t, mutateStatus(t, u, func(o map[string]any) {
		set(o, []any{map[string]any{"name": "voice", "protocol": "UDP", "address": strings.Repeat("a", 254), "port": int64(30001)}}, "status", "ports")
	}), "ports[0].address: Too long")

	// Without bedrock, 19132 is an ordinary port (a self-managed Geyser).
	mustCreate(t, variant(t, validServer, "srv-ext-19132", func(o map[string]any) {
		set(o, []any{port("geyser", "UDP", 19132), port("geyser-tcp", "TCP", 19132)}, "spec", "ports")
	}))
}

// pumpkin turns validServer into a Pumpkin server, which keeps its access.
func pumpkin(o map[string]any) {
	set(o, map[string]any{"type": "Pumpkin", "version": "26.4"}, "spec", "software")
	for _, f := range []string{"addons", "configs", "jvm", "properties"} {
		unstructured.RemoveNestedField(o, "spec", f)
	}
}

func pumpkinProperty(names ...string) func(map[string]any) {
	return func(o map[string]any) {
		pumpkin(o)
		var props []any
		for _, n := range names {
			props = append(props, map[string]any{"name": n, "value": "1"})
		}
		set(o, props, "spec", "properties")
	}
}

func TestPumpkinServer(t *testing.T) {
	names := []string{"networking.java.view_distance", "spawn_protection", "pvp.enabled"}
	for i := len(names); i < 64; i++ {
		names = append(names, fmt.Sprintf("commands.overrides.command_%d.permission_level", i))
	}
	u := mustCreate(t, variant(t, validServer, "srv-pumpkin", func(o map[string]any) {
		pumpkinProperty(names...)(o)
		set(o, map[string]any{}, "spec", "bedrock")
	}))
	if ops, _, _ := unstructured.NestedSlice(u.Object, "spec", "access", "operators"); len(ops) == 0 {
		t.Error("Pumpkin lost its operators")
	}
}

// bedrock turns validServer into a Bedrock Dedicated Server with full lists.
func bedrock(o map[string]any) {
	set(o, map[string]any{"type": "Bedrock", "version": "1.26.71.1"}, "spec", "software")
	for _, f := range []string{"access", "addons", "configs", "jvm", "properties"} {
		unstructured.RemoveNestedField(o, "spec", f)
	}
	var ops, players []any
	for i := range 64 {
		ops = append(ops, map[string]any{"xuid": fmt.Sprintf("2535400000000%03d", i), "name": fmt.Sprintf("Good Player %d", i)})
	}
	for i := range 256 {
		// The rules must fit their cost budget with the longest names.
		players = append(players, map[string]any{"xuid": fmt.Sprintf("25354000000001%06d", i), "name": strings.Repeat("ø", 28) + fmt.Sprintf(" %03d", i)})
	}
	set(o, map[string]any{"operators": ops, "allowlist": map[string]any{"enabled": true, "players": players}}, "spec", "bedrockAccess")
}

func TestBedrockAccess(t *testing.T) {
	mustCreate(t, variant(t, validServer, "srv-bedrock-access", bedrock))
	player := func(fields map[string]any) func(map[string]any) {
		return func(o map[string]any) {
			bedrock(o)
			set(o, []any{map[string]any{"name": "Sam", "xuid": "2535400000000001"}, fields}, "spec", "bedrockAccess", "allowlist", "players")
		}
	}
	for i, tc := range []struct {
		name string
		f    func(map[string]any)
		want string
	}{
		{"on Java", func(o map[string]any) { set(o, map[string]any{}, "spec", "bedrockAccess") }, "bedrockAccess requires the Bedrock Dedicated Server"},
		{"Java's access on Bedrock", func(o map[string]any) { bedrock(o); set(o, map[string]any{}, "spec", "access") }, "takes its players from bedrockAccess"},
		{"two allowlist switches", func(o map[string]any) {
			bedrock(o)
			set(o, []any{map[string]any{"name": "allow-list", "value": "false"}}, "spec", "properties")
		}, "bedrockAccess.allowlist replaces the allow-list property"},
		{"an operator without an xuid", func(o map[string]any) {
			bedrock(o)
			set(o, []any{map[string]any{"name": "Sam"}}, "spec", "bedrockAccess", "operators")
		}, "spec.bedrockAccess.operators[0].xuid"},
		{"an xuid that isn't a number", player(map[string]any{"name": "Kim", "xuid": "0x1"}), "spec.bedrockAccess.allowlist.players[1].xuid"},
		{"a name that ends the argument", player(map[string]any{"name": `Kim" x`}), "spec.bedrockAccess.allowlist.players[1].name"},
		{"an xuid twice", player(map[string]any{"name": "Kim", "xuid": "2535400000000001"}), "allowlist xuids must be unique"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expectRejected(t, variant(t, validServer, fmt.Sprintf("srv-bedrock-access-%d", i), tc.f), tc.want)
		})
	}
}

func TestMinecraftServerExtensionsInvalid(t *testing.T) {
	ports := func(p ...any) func(map[string]any) {
		return func(o map[string]any) { set(o, p, "spec", "ports") }
	}
	withApp := func(p map[string]any, app string) map[string]any {
		p["appProtocol"] = app
		return p
	}
	configs := func(f ...any) func(map[string]any) {
		return func(o map[string]any) { set(o, f, "spec", "configs") }
	}
	keys := func(n int, prefix string) []string {
		out := make([]string, 0, 2*n)
		for i := range n {
			out = append(out, fmt.Sprintf("%s%d", prefix, i), "v")
		}
		return out
	}
	nine := make([]any, 0, 9)
	for i := range 9 {
		nine = append(nine, port(fmt.Sprintf("p%d", i), "UDP", int64(30000+i)))
	}
	nineFiles := make([]any, 0, 9)
	for i := range 9 {
		nineFiles = append(nineFiles, configFile(fmt.Sprintf("plugins/p%d/c.yml", i), "YAML", "a", "1"))
	}
	for i, tc := range []struct {
		name string
		f    func(o map[string]any)
		want string
	}{
		{"port name too long", ports(port("abcdefghijklmnop", "UDP", 30000)), "spec.ports[0].name: Too long"},
		{"port name upper case", ports(port("Voice", "UDP", 30000)), "spec.ports[0].name"},
		{"port name starting with a digit", ports(port("1voice", "UDP", 30000)), "spec.ports[0].name"},
		{"port named minecraft", ports(port("minecraft", "UDP", 30000)), "port names minecraft, agent, bedrock and bedrock-rtc are the operator's"},
		{"port named agent", ports(port("agent", "TCP", 30000)), "are the operator's"},
		{"port named bedrock", ports(port("bedrock", "UDP", 30000)), "are the operator's"},
		{"port named bedrock-rtc", ports(port("bedrock-rtc", "UDP", 30000)), "are the operator's"},
		{"game port over UDP", ports(port("voice", "UDP", 25565)), "ports 25565 and 8080 are the game and agent ports"},
		{"agent port", ports(port("voice", "TCP", 8080)), "ports 25565 and 8080 are the game and agent ports"},
		{"privileged port", ports(port("voice", "UDP", 1023)), "spec.ports[0].port: Invalid value"},
		{"port above 65535", ports(port("voice", "UDP", 65536)), "spec.ports[0].port: Invalid value"},
		{"SCTP", ports(port("voice", "SCTP", 30000)), "spec.ports[0].protocol: Unsupported value"},
		{"no protocol", ports(map[string]any{"name": "voice", "port": int64(30000)}), "spec.ports[0].protocol: Required value"},
		{"appProtocol on UDP", ports(withApp(port("voice", "UDP", 30000), "http")), "appProtocol requires protocol TCP"},
		{"appProtocol https", ports(withApp(port("map", "TCP", 30000), "https")), "spec.ports[0].appProtocol: Unsupported value"},
		{"same port and protocol twice", ports(port("a", "UDP", 30000), port("b", "UDP", 30000)), "ports must be unique per protocol"},
		{"same name twice", ports(port("a", "UDP", 30000), port("a", "TCP", 30001)), "spec.ports[1]: Duplicate value"},
		{"too many ports", ports(nine...), "spec.ports: Too many"},
		{"Bedrock port while bedrock is set", func(o map[string]any) {
			ports(port("geyser", "UDP", 19132))(o)
			set(o, map[string]any{}, "spec", "bedrock")
		}, "port 19132 is reserved when Bedrock is enabled"},

		{"Bedrock dedicated port", func(o map[string]any) {
			ports(port("voice", "UDP", 19132))(o)
			set(o, "Bedrock", "spec", "software", "type")
		}, "port 19132 is reserved when Bedrock is enabled"},
		{"native JVM", func(o map[string]any) {
			set(o, "Pumpkin", "spec", "software", "type")
			set(o, map[string]any{"heapPercentage": int64(60)}, "spec", "jvm")
		}, "have no JVM"},
		{"Pumpkin with a Geyser build", func(o map[string]any) {
			pumpkin(o)
			set(o, map[string]any{"geyserURL": "https://download.geysermc.org/v2/projects/geyser/versions/2.9.0/builds/1/downloads/standalone", "geyserChecksum": "sha256:" + strings.Repeat("a", 64)}, "spec", "bedrock")
		}, "Pumpkin serves Bedrock players itself"},
		{"Pumpkin sign-in", pumpkinProperty("networking.java.online_mode"), "is managed by the operator"},
		{"Pumpkin forwarding", pumpkinProperty("networking.proxy.velocity.enabled"), "is managed by the operator"},
		{"Pumpkin key with an empty segment", pumpkinProperty("networking..java"), "is a dotted pumpkin.toml key"},
		{"unknown format", configs(configFile("config/a.toml", "TOML", "a", "1")), "spec.configs[0].format: Unsupported value"},
		{"no keys", configs(configFile("config/a.yml", "YAML")), "spec.configs[0].set"},
		{"HOCON nested key", configs(configFile("config/a.conf", "HOCON", "webserver.port", "1")), "HOCON keys must be top-level keys, without dots"},
		{"key with an empty segment", configs(configFile("config/a.yml", "YAML", "a..b", "1")), "spec.configs[0].set[0].key"},
		{"key too long", configs(configFile("config/a.yml", "YAML", strings.Repeat("k", 129), "1")), "spec.configs[0].set[0].key: Too long"},
		{"value with a newline", configs(configFile("config/a.properties", "Properties", "a", "1\nb=2")), "must not contain control characters"},
		{"value too long", configs(configFile("config/a.properties", "Properties", "a", strings.Repeat("v", 513))), "spec.configs[0].set[0].value: Too long"},
		{"same key twice", configs(configFile("config/a.yml", "YAML", "a", "1", "a", "2")), "spec.configs[0].set[1]: Duplicate value"},
		{"same path twice", configs(configFile("config/a.yml", "YAML", "a", "1"), configFile("config/a.yml", "YAML", "b", "1")), "spec.configs[1]: Duplicate value"},
		{"17 keys in one file", configs(configFile("config/a.yml", "YAML", keys(17, "k")...)), "spec.configs[0].set: Too many"},
		{"17 keys in all", configs(configFile("config/a.yml", "YAML", keys(9, "k")...), configFile("config/b.yml", "YAML", keys(8, "k")...)), "configs may set at most 16 keys in all"},
		{"1025 characters of values in all", configs(
			configFile("config/a.yml", "YAML", "a", strings.Repeat("v", 512), "b", strings.Repeat("v", 512)),
			configFile("config/b.yml", "YAML", "c", "v"),
		), "config values may have at most 1024 characters in all"},
		{"too many files", configs(nineFiles...), "spec.configs: Too many"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expectRejected(t, variant(t, validServer, fmt.Sprintf("srv-ext-invalid-%02d", i), tc.f), tc.want)
		})
	}

	// 16 keys and 1024 characters in all are allowed.
	mustCreate(t, variant(t, validServer, "srv-ext-max-configs", configs(
		configFile("config/a.yml", "YAML", "a", strings.Repeat("v", 512), "b", strings.Repeat("v", 512-14)),
		configFile("config/b.yml", "YAML", keys(14, "k")...),
	)))
}

// TestConfigPathsMatchRuntime checks that admission and the runtime's
// ConfigPathAllowed, which the agent checks again before it writes, agree.
func TestConfigPathsMatchRuntime(t *testing.T) {
	for i, tc := range []struct {
		path, format string
		allowed      bool
	}{
		{"config/voicechat/voicechat-server.properties", "Properties", true},
		{"plugins/Geyser-Spigot/config.yml", "YAML", true},
		{"config/geyser/config.yaml", "YAML", true},
		{"config/paper-world-defaults.yml", "YAML", true},
		{"plugins/_a/-b/c.d.conf", "HOCON", true},
		{"plugins/" + strings.Repeat("a", runtimev1.MaxConfigPathLength-len("plugins/.yml")) + ".yml", "YAML", true},

		{"plugins/" + strings.Repeat("a", runtimev1.MaxConfigPathLength-len("plugins/.yml")+1) + ".yml", "YAML", false},
		{"config/paper-global.yml", "YAML", false},
		{"server.properties", "Properties", false},
		{"eula.properties", "Properties", false},
		{"mods/a.properties", "Properties", false},
		{"world/a.properties", "Properties", false},
		{"Plugins/a.properties", "Properties", false},
		{"/plugins/a.properties", "Properties", false},
		{"plugins/../server.properties", "Properties", false},
		{"plugins/./a.properties", "Properties", false},
		{"plugins/.hidden.properties", "Properties", false},
		{"plugins//a.properties", "Properties", false},
		{"plugins/a.properties/", "Properties", false},
		{"plugins/a b.properties", "Properties", false},
		{`plugins\a.properties`, "Properties", false},
		{"plugins", "Properties", false},
		{"plugins/a.yml", "Properties", false},
		{"plugins/a.properties", "YAML", false},
		{"plugins/a.yml", "HOCON", false},
		{"plugins/a.jar", "HOCON", false},
	} {
		t.Run(fmt.Sprintf("%s %s", tc.format, tc.path), func(t *testing.T) {
			if got := runtimev1.ConfigPathAllowed(tc.path, runtimev1.ConfigFormat(tc.format)); got != tc.allowed {
				t.Errorf("ConfigPathAllowed = %t, want %t", got, tc.allowed)
			}
			u := variant(t, validServer, fmt.Sprintf("srv-ext-path-%02d", i), func(o map[string]any) {
				set(o, []any{configFile(tc.path, tc.format, "a", "1")}, "spec", "configs")
			})
			err := k8s.Create(t.Context(), u)
			if err == nil {
				deleteWhenDone(t, u)
			}
			if (err == nil) != tc.allowed {
				t.Errorf("admission allowed = %t, want %t: %v", err == nil, tc.allowed, err)
			}
		})
	}
}

func TestMinecraftServerClassExtensions(t *testing.T) {
	u := mustCreate(t, variant(t, validClass, "class-ext-ports", func(o map[string]any) {
		set(o, map[string]any{"annotations": map[string]any{"metallb.io/allow-shared-ip": "qumine"}}, "spec", "exposure", "ports")
		set(o, "bedrock", "spec", "exposure", "gateway", "bedrockSectionName")
	}))
	var c v1alpha1.MinecraftServerClass
	get(t, u, &c)
	if p := c.Spec.Exposure.Ports; p == nil || p.Type != corev1.ServiceTypeLoadBalancer || p.Annotations["metallb.io/allow-shared-ip"] != "qumine" {
		t.Errorf("exposure.ports = %+v, want type LoadBalancer by default", p)
	}
	if got := c.Spec.Exposure.Gateway.VoiceSectionName; got != "voice" {
		t.Errorf("voiceSectionName = %q, want voice by default", got)
	}
	if got := c.Spec.Exposure.Gateway.BedrockSectionName; got != "bedrock" {
		t.Errorf("bedrockSectionName = %q", got)
	}
	split := func(o map[string]any) {
		set(o, map[string]any{"name": "other", "namespace": "edge", "sectionName": "java"}, "spec", "exposure", "gateway", "bedrockParentRef")
	}
	get(t, mustCreate(t, variant(t, validClass, "class-ext-split", func(o map[string]any) {
		split(o)
		set(o, "OnJoin", "spec", "exposure", "gateway", "bedrockWakePolicy")
		set(o, "30s", "spec", "exposure", "gateway", "bedrockJoinWaitTimeout")
	})), &c)
	if g := c.Spec.Exposure.Gateway; g.BedrockWakePolicy != "OnJoin" || g.BedrockJoinWaitTimeout == nil || g.BedrockJoinWaitTimeout.Duration != 30*time.Second {
		t.Fatalf("Bedrock join settings = %+v", g)
	}
	// With Service exposure, exposure.ports is allowed and ignored.
	mustCreate(t, variant(t, validClass, "class-ext-service", func(o map[string]any) {
		remove(o, "spec", "exposure", "gateway")
		set(o, map[string]any{"type": "NodePort"}, "spec", "exposure", "service")
		set(o, map[string]any{"type": "NodePort"}, "spec", "exposure", "ports")
	}))

	for i, tc := range []struct {
		name string
		f    func(o map[string]any)
		want string
	}{
		{"excessive Bedrock wait", func(o map[string]any) {
			set(o, "31s", "spec", "exposure", "gateway", "bedrockJoinWaitTimeout")
		}, "positive and at most 30s"},
		{"unknown Bedrock wake policy", func(o map[string]any) {
			set(o, "Always", "spec", "exposure", "gateway", "bedrockWakePolicy")
		}, "bedrockWakePolicy: Unsupported value"},
		{"ambiguous Bedrock parent", func(o map[string]any) {
			split(o)
			set(o, "bedrock", "spec", "exposure", "gateway", "bedrockSectionName")
		}, "choose only one"},
		{"duplicate parent", func(o map[string]any) {
			set(o, map[string]any{"name": "minecraft", "namespace": "qumine-system", "sectionName": "java"}, "spec", "exposure", "gateway", "bedrockParentRef")
		}, "must select a different listener"},
		{"ClusterIP ports", func(o map[string]any) {
			set(o, map[string]any{"type": "ClusterIP"}, "spec", "exposure", "ports")
		}, "spec.exposure.ports.type: Unsupported value"},
		{"bedrock listener is the Java listener", func(o map[string]any) {
			set(o, "java", "spec", "exposure", "gateway", "bedrockSectionName")
		}, "bedrockSectionName must differ from parentRef.sectionName"},
		{"bedrock listener not a section name", func(o map[string]any) {
			set(o, "Bedrock!", "spec", "exposure", "gateway", "bedrockSectionName")
		}, "spec.exposure.gateway.bedrockSectionName"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expectRejected(t, variant(t, validClass, fmt.Sprintf("class-ext-invalid-%02d", i), tc.f), tc.want)
		})
	}
}

func TestVoiceChatReservation(t *testing.T) {
	u := mustCreate(t, variant(t, validServer, "srv-voice", func(o map[string]any) {
		set(o, true, "spec", "voiceChat")
		set(o, "Paper", "spec", "software", "type")
	}))
	var server v1alpha1.MinecraftServer
	get(t, u, &server)
	if !server.Spec.VoiceChat {
		t.Fatal("voice opt-in was pruned")
	}
	for _, p := range []int64{24454, 24455} {
		expectRejected(t, variant(t, validServer, fmt.Sprintf("srv-voice-%d", p), func(o map[string]any) {
			set(o, "Paper", "spec", "software", "type")
			set(o, true, "spec", "voiceChat")
			set(o, []any{port("another", "UDP", p)}, "spec", "ports")
		}), "shared voice requires")
	}
}
