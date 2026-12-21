package test

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// escaped is the costliest character the free-text fields allow: the API
// server stores JSON with HTML escaping, which writes '<' as the 6-byte
// \u003c (more than any UTF-8 sequence). URLs get '&', escaped the same way.
const escaped = "<"

// apply writes u with server-side apply, as tools that manage servers do.
func apply(t *testing.T, u *unstructured.Unstructured, manager string) error {
	t.Helper()
	obj := u.DeepCopy()
	obj.SetResourceVersion("")
	obj.SetManagedFields(nil)
	return k8s.Apply(t.Context(), client.ApplyConfigurationFromUnstructured(obj), client.FieldOwner(manager), client.ForceOwnership)
}

// maxServer returns the valid server with every list and free-text string at
// its maximum size, written in the costliest characters each field allows.
func maxServer(t *testing.T, name string) *unstructured.Unstructured {
	t.Helper()
	players := make([]any, 0, 256)
	for i := range 256 {
		// Names at the 16-character maximum make string comparison worst case.
		players = append(players, map[string]any{
			"name": fmt.Sprintf("player_%09d", i),
			"uuid": fmt.Sprintf("00000000-0000-4000-8000-%012d", i),
		})
	}
	operators := make([]any, 0, 64)
	for i := range 64 {
		operators = append(operators, map[string]any{
			"name": fmt.Sprintf("operator_%07d", i),
			"uuid": fmt.Sprintf("00000000-0000-4000-9000-%012d", i),
		})
	}
	properties := make([]any, 0, 64)
	for i := range 64 {
		properties = append(properties, map[string]any{
			"name": fmt.Sprintf("custom.key-%053d", i), "value": strings.Repeat(escaped, 512),
		})
	}
	sysProps := make([]any, 0, 32)
	for i := range 32 {
		sysProps = append(sysProps, map[string]any{
			"name": fmt.Sprintf("plugin.flag%0117d", i), "value": strings.Repeat(escaped, 256),
		})
	}
	addons := make([]any, 0, 128)
	for i := range 128 {
		url := fmt.Sprintf("https://cdn.example.com/%04d/?", i)
		addons = append(addons, map[string]any{
			"name": fmt.Sprintf("addon-%058d", i), "kind": "Datapack",
			"url": url + strings.Repeat("&", 768-len(url)), "checksum": sha512sum,
		})
	}
	exclude := make([]any, 0, 64)
	for i := range 64 {
		// No character a pattern allows is escaped in JSON.
		exclude = append(exclude, fmt.Sprintf("mods/%0123d", i))
	}
	// Every port at its longest name, all TCP so each can carry appProtocol.
	ports := make([]any, 0, 8)
	for i := range 8 {
		ports = append(ports, map[string]any{
			"name": fmt.Sprintf("port%011d", i), "protocol": "TCP", "port": int64(30000 + i), "appProtocol": "http",
		})
	}
	// The 16 keys allowed in all, two in each of the 8 files, at their
	// longest, with the 1024 characters of values allowed in all; paths and
	// keys allow no character JSON escapes.
	configs := make([]any, 0, 8)
	for i := range 8 {
		path := fmt.Sprintf("plugins/p%d/", i)
		path += strings.Repeat("c", 128-len(path)-len(".properties")) + ".properties"
		set := make([]any, 0, 2)
		for j := range 2 {
			set = append(set, map[string]any{
				"key": fmt.Sprintf("key.%d.%d.", i, j) + strings.Repeat("k", 128-len("key.0.0.")), "value": strings.Repeat(escaped, 1024/16),
			})
		}
		configs = append(configs, map[string]any{"path": path, "format": "Properties", "set": set})
	}
	modpackURL := "https://cdn.modrinth.com/pack.mrpack?"
	return variant(t, validServer, name, func(o map[string]any) {
		// A modpack needs a loader; the addons are all datapacks.
		set(o, "Fabric", "spec", "software", "type")
		set(o, map[string]any{
			"url":      modpackURL + strings.Repeat("&", 768-len(modpackURL)),
			"checksum": sha512sum,
			"exclude":  exclude,
		}, "spec", "modpack")
		set(o, players, "spec", "access", "allowlist", "players")
		set(o, operators, "spec", "access", "operators")
		set(o, addons, "spec", "addons")
		set(o, properties, "spec", "properties")
		set(o, sysProps, "spec", "jvm", "systemProperties")
		set(o, ports, "spec", "ports")
		set(o, configs, "spec", "configs")
		set(o, map[string]any{}, "spec", "bedrock")
		set(o, strings.Repeat(escaped, 255)+"\n"+strings.Repeat(escaped, 256), "spec", "game", "motd")
		set(o, map[string]any{"newWorld": map[string]any{
			"seed": strings.Repeat(escaped, 64), "generatorSettings": strings.Repeat(escaped, 8192),
		}}, "spec", "bootstrap")
		set(o, map[string]any{
			"motd":              strings.Repeat(escaped, 255) + "\n" + strings.Repeat(escaped, 256),
			"disconnectMessage": strings.Repeat(escaped, 512),
		}, "spec", "stoppedMessage")
		set(o, "America/Argentina/"+strings.Repeat("a", 64-len("America/Argentina/")), "spec", "timeZone")
		hostnames := make([]any, 0, 16)
		for i := range 16 {
			hostnames = append(hostnames, hostname(i))
		}
		set(o, hostnames, "spec", "hostnames")
		set(o, strings.Repeat("a", 64), "spec", "sleepRequest")
	})
}

// hostname returns the i-th of a set of distinct 252-character hostnames.
func hostname(i int) string {
	label := strings.Repeat("a", 63)
	return fmt.Sprintf("%s.%s.%s.h%059d", label, label, label, i)
}

// TestServerSideApplyWorstCaseFits applies the largest admissible spec with
// server-side apply, which also runs the O(n^2) uniqueness rules against the
// CEL cost budget, then writes the largest status the operator produces
// (condition messages cut to 1024 bytes). The stored object must stay within
// the 1.35 MB budget the docs give for it, well below etcd's 1.5 MiB request
// limit: a write above that limit makes the API server drop managedFields
// silently, and the apply manager loses its fields.
func TestServerSideApplyWorstCaseFits(t *testing.T) {
	u := maxServer(t, "srv-ssa-max")
	if err := apply(t, u, "gitops"); err != nil {
		t.Fatalf("applying the worst-case server: %v", err)
	}
	deleteWhenDone(t, u)
	applied := storedSize(t, refetch(t, u))

	conditions := make([]any, 0, 16)
	for i := range 16 {
		conditions = append(conditions, map[string]any{
			"type": fmt.Sprintf("Condition%02d", i), "status": "False", "reason": "SomeReason",
			"message": strings.Repeat(escaped, 1024), "observedGeneration": int64(1),
			"lastTransitionTime": "2026-12-04T10:00:00Z",
		})
	}
	unapplied := make([]any, 0, 16)
	for i := range 16 {
		unapplied = append(unapplied, map[string]any{
			"path":           fmt.Sprintf("spec.addons[%02d%s]", i, strings.Repeat(escaped, 241)),
			"reason":         "InvalidTimeZone",
			"message":        strings.Repeat(escaped, 256),
			"effectiveValue": strings.Repeat(escaped, 256),
		})
	}
	addresses := make([]any, 0, 64)
	for i := range 64 {
		addresses = append(addresses, map[string]any{
			"hostname": hostname(i),
			"port":     int64(25565),
		})
	}
	bedrockAddresses := make([]any, 0, 16)
	for i := range 16 {
		bedrockAddresses = append(bedrockAddresses, map[string]any{
			"hostname": hostname(i),
			"port":     int64(19132),
		})
	}
	portStatus := make([]any, 0, 8)
	for i := range 8 {
		// A load balancer hostname at the 253-character maximum.
		portStatus = append(portStatus, map[string]any{
			"name": fmt.Sprintf("port%011d", i), "protocol": "TCP", "address": hostname(i) + "x", "port": int64(30000 + i),
		})
	}
	// The agent's largest access drift, with 16-character names.
	drift := func(n int, group string) []any {
		out := make([]any, 0, n)
		for i := range n {
			out = append(out, map[string]any{
				"name": fmt.Sprintf("drift_%s_%05d", group, i),
				"uuid": fmt.Sprintf("00000000-0000-4000-%s-%012d", group, i),
			})
		}
		return out
	}
	operatorsAdded := drift(32, "a000")
	for _, o := range operatorsAdded {
		o.(map[string]any)["level"] = int64(4)
		o.(map[string]any)["bypassesPlayerLimit"] = true
	}
	if err := mutateStatus(t, u, func(o map[string]any) {
		set(o, map[string]any{
			"observedGeneration":   int64(1),
			"observedSleepRequest": strings.Repeat("a", 64),
			"access": map[string]any{
				"operatorsAdded":   operatorsAdded,
				"operatorsRemoved": drift(64, "b000"),
				"playersAdded":     drift(32, "c000"),
				"playersRemoved":   drift(256, "d000"),
				"allowlistEnabled": false,
				"moreAdded":        int64(2147483647),
				"invalid":          int64(2147483647),
				"generation":       int64(9223372036854775807),
				"observedTime":     "2026-12-15T10:00:00Z",
			},
			"phase":            "Running",
			"conditions":       conditions,
			"unappliedFields":  unapplied,
			"addresses":        addresses,
			"bedrockAddresses": bedrockAddresses,
			"ports":            portStatus,
			"lastTermination":  map[string]any{"reason": strings.Repeat(escaped, 64), "message": strings.Repeat(escaped, 1024)},
		}, "status")
	}); err != nil {
		t.Fatalf("writing the worst-case status: %v", err)
	}

	stored := refetch(t, u)
	// Fields the API server does not know are dropped, so check the largest
	// new ones were stored.
	if removed, _, _ := unstructured.NestedSlice(stored.Object, "status", "access", "playersRemoved"); len(removed) != 256 {
		t.Errorf("status.access.playersRemoved stored %d items, want 256", len(removed))
	}
	for _, c := range []struct {
		path []string
		want int
	}{
		{[]string{"spec", "ports"}, 8}, {[]string{"spec", "configs"}, 8},
		{[]string{"status", "bedrockAddresses"}, 16}, {[]string{"status", "ports"}, 8},
	} {
		if items, _, _ := unstructured.NestedSlice(stored.Object, c.path...); len(items) != c.want {
			t.Errorf("%s stored %d items, want %d", strings.Join(c.path, "."), len(items), c.want)
		}
	}
	for _, path := range [][]string{{"spec", "sleepRequest"}, {"status", "observedSleepRequest"}} {
		if v, _, _ := unstructured.NestedString(stored.Object, path...); len(v) != 64 {
			t.Errorf("%s stored %q, want the 64-character token", strings.Join(path, "."), v)
		}
	}
	if !slices.ContainsFunc(stored.GetManagedFields(), func(m metav1.ManagedFieldsEntry) bool {
		return m.Manager == "gitops" && m.Operation == metav1.ManagedFieldsOperationApply
	}) {
		t.Errorf("the status write dropped the apply manager from managedFields")
	}
	size := storedSize(t, stored)
	t.Logf("worst-case object: %d bytes after apply, %d bytes with status", applied, size)
	if size > 1_350_000 {
		t.Errorf("worst-case object is %d bytes; the documented budget is 1.35 MB", size)
	}
}

// storedSize is the size of u in JSON, as the API server stores it.
func storedSize(t *testing.T, u *unstructured.Unstructured) int {
	t.Helper()
	raw, err := json.Marshal(u.Object)
	if err != nil {
		t.Fatal(err)
	}
	return len(raw)
}
