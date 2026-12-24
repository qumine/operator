package test

import (
	"fmt"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
)

var validClass = `
apiVersion: qumine.io/v1alpha1
kind: MinecraftServerClass
metadata:
  name: standard
  annotations:
    qumine.io/is-default-class: "true"
spec:
  catalogName: default
  storageClassName: fast-ssd
  exposure:
    gateway:
      parentRef:
        name: minecraft
        namespace: qumine-system
        sectionName: java
      proxyProtocol: V2
  placement:
    nodeSelector:
      qumine.io/pool: games
    tolerations:
    - key: qumine.io/games
      operator: Exists
      effect: NoSchedule
    runtimeClassName: gvisor
  lifecycle:
    maxUpdateDelay: 168h
  backups:
    locationName: eu-s3
  messages:
    sleeping:
      motd: "§7Sleeping\n§8Join to wake it up"
      disconnectMessage: "Starting the server. Try again in about 30 seconds."
    stopped:
      motd: "§cOffline"
`

func TestMinecraftServerClassValid(t *testing.T) {
	u := mustCreate(t, object(t, validClass))

	var c v1alpha1.MinecraftServerClass
	get(t, u, &c)
	lc := c.Spec.Lifecycle
	if lc.StopGracePeriod == nil || lc.StopGracePeriod.Duration.String() != "2m0s" {
		t.Errorf("stopGracePeriod default = %v, want 2m", lc.StopGracePeriod)
	}
	if lc.UpdatePolicy != v1alpha1.UpdateOnNextStart {
		t.Errorf("updatePolicy default = %q, want OnNextStart", lc.UpdatePolicy)
	}
	if lc.StartupTimeout == nil || lc.StartupTimeout.Duration.String() != "10m0s" {
		t.Errorf("startupTimeout default = %v, want 10m", lc.StartupTimeout)
	}
	if c.Spec.Backups.FinalBackupRetention == nil || c.Spec.Backups.FinalBackupRetention.Duration.String() != "720h0m0s" {
		t.Errorf("finalBackupRetention default = %v, want 720h", c.Spec.Backups.FinalBackupRetention)
	}
	if c.Spec.Backups.AutomaticBackupRetention == nil || c.Spec.Backups.AutomaticBackupRetention.Duration.String() != "168h0m0s" {
		t.Errorf("automaticBackupRetention default = %v, want 168h", c.Spec.Backups.AutomaticBackupRetention)
	}
	if c.Spec.Network == nil || c.Spec.Network.Egress != v1alpha1.EgressInternet {
		t.Errorf("network.egress default = %+v, want Internet", c.Spec.Network)
	}
}

// TestMinecraftServerClassMinimal checks that a class needs nothing but a
// catalog: no exposure (in-cluster only), no backups.
func TestMinecraftServerClassMinimal(t *testing.T) {
	mustCreate(t, object(t, `
apiVersion: qumine.io/v1alpha1
kind: MinecraftServerClass
metadata:
  name: minimal
spec:
  catalogName: default
`))
	u := mustCreate(t, object(t, `
apiVersion: qumine.io/v1alpha1
kind: MinecraftServerClass
metadata:
  name: home
spec:
  catalogName: default
  exposure:
    service:
      annotations:
        metallb.universe.tf/address-pool: home
  network:
    egress: Unrestricted
  backups:
    locationName: default
`))
	var c v1alpha1.MinecraftServerClass
	get(t, u, &c)
	if c.Spec.Exposure.Service.Type != "LoadBalancer" {
		t.Errorf("service.type default = %q, want LoadBalancer", c.Spec.Exposure.Service.Type)
	}
	expectStableRoundTrip(t, &c)
}

func TestMinecraftServerClassInvalid(t *testing.T) {
	gw := func(field string, v any) func(map[string]any) {
		return func(o map[string]any) { set(o, v, "spec", "exposure", "gateway", field) }
	}
	cases := []struct {
		name string
		f    func(obj map[string]any)
		want string
	}{
		{"parentRef without namespace", gw("parentRef", map[string]any{"name": "minecraft", "sectionName": "java"}), "parentRef must set namespace"},
		{"parentRef to a Service", gw("parentRef", map[string]any{"name": "minecraft", "namespace": "qumine-system", "sectionName": "java", "group": "", "kind": "Service"}), "parentRef must reference a Gateway"},
		{"parentRef without listener", gw("parentRef", map[string]any{"name": "minecraft", "namespace": "qumine-system"}), "parentRef must select a listener with sectionName"},
		{"parentRef with a port", gw("parentRef", map[string]any{"name": "minecraft", "namespace": "qumine-system", "sectionName": "java", "port": int64(25565)}), "parentRef must select its listener by sectionName, not port"},
		{"bedrockParentRef without namespace", gw("bedrockParentRef", map[string]any{"name": "bedrock", "sectionName": "bedrock"}), "bedrockParentRef must set namespace"},
		{"bedrockParentRef to a Service", gw("bedrockParentRef", map[string]any{"name": "bedrock", "namespace": "qumine-system", "sectionName": "bedrock", "group": "", "kind": "Service"}), "bedrockParentRef must reference a Gateway"},
		{"bedrockParentRef without listener", gw("bedrockParentRef", map[string]any{"name": "bedrock", "namespace": "qumine-system"}), "bedrockParentRef must select a listener with sectionName"},
		{"bedrockParentRef with a port", gw("bedrockParentRef", map[string]any{"name": "bedrock", "namespace": "qumine-system", "sectionName": "bedrock", "port": int64(19132)}), "bedrockParentRef must select its listener by sectionName, not port"},
		{"gateway and service", func(o map[string]any) {
			set(o, map[string]any{"type": "NodePort"}, "spec", "exposure", "service")
		}, "set exactly one of gateway or service"},
		{"empty exposure", func(o map[string]any) { set(o, map[string]any{}, "spec", "exposure") }, "set exactly one of gateway or service"},
		{"unbounded update delay", func(o map[string]any) { set(o, "9000h", "spec", "lifecycle", "maxUpdateDelay") }, "maxUpdateDelay must be between 1h and 2160h"},
		{"tiny automatic backup retention", func(o map[string]any) {
			set(o, "10m", "spec", "backups", "automaticBackupRetention")
		}, "automaticBackupRetention must be between 1h and 8760h"},
		{"live backup longer than its upload URLs", func(o map[string]any) {
			set(o, "7h", "spec", "backups", "liveBackupTimeout")
		}, "liveBackupTimeout must be between 1m and 6h"},
		{"startup timeout too long", func(o map[string]any) { set(o, "3h", "spec", "lifecycle", "startupTimeout") }, "startupTimeout must be between 1m and 2h"},
		{"stop grace period too short", func(o map[string]any) {
			set(o, "5s", "spec", "lifecycle", "stopGracePeriod")
		}, "stopGracePeriod must be between 30s and 30m"},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			expectRejected(t, variant(t, validClass, fmt.Sprintf("class-invalid-%02d", i), tc.f), tc.want)
		})
	}
}

var validLocation = `
apiVersion: qumine.io/v1alpha1
kind: MinecraftBackupLocation
metadata:
  name: eu-s3
spec:
  method: ObjectStore
  objectStore:
    endpoint: https://s3.eu-central-1.amazonaws.com
    bucket: qumine-backups
    prefix: eu-1/standard
    region: eu-central-1
    usePathStyle: true
    credentialsSecretRef:
      name: backup-credentials
`

func TestMinecraftBackupLocation(t *testing.T) {
	u := mustCreate(t, object(t, validLocation))
	var l v1alpha1.MinecraftBackupLocation
	get(t, u, &l)
	if l.Spec.OrphanRetention == nil || l.Spec.OrphanRetention.Duration.String() != "720h0m0s" {
		t.Errorf("orphanRetention default = %v, want 720h", l.Spec.OrphanRetention)
	}

	// Storage can be migrated in place: everything but the method may change.
	if err := mutate(t, u, func(o map[string]any) {
		set(o, "https://minio.example.com", "spec", "objectStore", "endpoint")
		set(o, "qumine-backups-v2", "spec", "objectStore", "bucket")
		set(o, map[string]any{"name": "minio-credentials"}, "spec", "objectStore", "credentialsSecretRef")
	}); err != nil {
		t.Fatalf("migrating a location: %v", err)
	}
	expectInvalid(t, mutate(t, u, func(o map[string]any) {
		set(o, "VolumeSnapshot", "spec", "method")
		remove(o, "spec", "objectStore")
	}), "method is immutable")

	mustCreate(t, object(t, `
apiVersion: qumine.io/v1alpha1
kind: MinecraftBackupLocation
metadata:
  name: snapshots
spec:
  method: VolumeSnapshot
  volumeSnapshotClassName: csi-snapclass
`))

	cases := []struct {
		name string
		f    func(obj map[string]any)
		want string
	}{
		{"endpoint with credentials", func(o map[string]any) {
			set(o, "https://key:secret@minio.example.com", "spec", "objectStore", "endpoint")
		}, "spec.objectStore.endpoint"},
		{"http endpoint", func(o map[string]any) {
			set(o, "http://minio.local:9000", "spec", "objectStore", "endpoint")
		}, "spec.objectStore.endpoint"},
		{"object store method without bucket", func(o map[string]any) {
			remove(o, "spec", "objectStore")
		}, "objectStore must be set if and only if method is ObjectStore"},
		{"snapshot method with object store", func(o map[string]any) {
			set(o, "VolumeSnapshot", "spec", "method")
		}, "objectStore must be set if and only if method is ObjectStore"},
		{"snapshot class on object store", func(o map[string]any) {
			set(o, "csi-snapclass", "spec", "volumeSnapshotClassName")
		}, "volumeSnapshotClassName is only valid for method VolumeSnapshot"},
		{"prefix escaping upwards", func(o map[string]any) {
			set(o, "eu-1/../other", "spec", "objectStore", "prefix")
		}, "prefix must not contain . or .. segments"},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			expectRejected(t, variant(t, validLocation, fmt.Sprintf("location-invalid-%02d", i), tc.f), tc.want)
		})
	}
}

var validCatalog = `
apiVersion: qumine.io/v1alpha1
kind: MinecraftRuntimeCatalog
metadata:
  name: default
spec:
  images:
  - type: Paper
    version: "1.21.4"
    image: ghcr.io/qumine/runtime@sha256:` + strings.Repeat("1", 64) + `
    dataVersion: 4189
  - type: Vanilla
    version: "1.21.4"
    image: ghcr.io/qumine/runtime@sha256:` + strings.Repeat("2", 64) + `
    dataVersion: 4189
  - type: Paper
    version: "1.20.4"
    image: ghcr.io/qumine/runtime@sha256:` + strings.Repeat("3", 64) + `
    dataVersion: 3700
    deprecated: true
  - type: Fabric
    version: "1.21.1"
    image: ghcr.io/qumine/runtime@sha256:` + strings.Repeat("4", 64) + `
    dataVersion: 3955
    loaderVersion: 0.16.10
  - type: NeoForge
    version: "1.21.1"
    image: ghcr.io/qumine/runtime@sha256:` + strings.Repeat("5", 64) + `
    dataVersion: 3955
    loaderVersion: 21.1.77
  - type: Bedrock
    version: "1.26.71.1"
    image: ghcr.io/qumine/runtime@sha256:` + strings.Repeat("6", 64) + `
    dataVersion: 0
  - type: Pumpkin
    version: "26.4"
    image: ghcr.io/qumine/runtime@sha256:` + strings.Repeat("7", 64) + `
    dataVersion: 0
  javaRuntimes:
  - javaMajor: 21
    image: ghcr.io/qumine/server@sha256:` + strings.Repeat("c", 64) + `
  imagePullSecretRef:
    name: registry-pull
`

func TestMinecraftRuntimeCatalog(t *testing.T) {
	u := mustCreate(t, object(t, validCatalog))

	runtimes, found, err := unstructured.NestedSlice(u.Object, "spec", "javaRuntimes")
	if err != nil || !found || len(runtimes) != 1 {
		t.Fatalf("catalog lost approved Java runtime: %v %v", runtimes, err)
	}
	expectRejected(t, variant(t, validCatalog, "unpinned-java", func(o map[string]any) {
		set(o, []any{map[string]any{"javaMajor": int64(21), "image": "ghcr.io/qumine/server:java21"}}, "spec", "javaRuntimes")
	}), "image")

	image := func(field string, value any) func(o map[string]any) {
		return func(o map[string]any) {
			images, _, _ := unstructured.NestedSlice(o, "spec", "images")
			images[0].(map[string]any)[field] = value
			set(o, images, "spec", "images")
		}
	}
	expectRejected(t, variant(t, validCatalog, "zero-on-java", image("dataVersion", int64(0))), "dataVersion must be zero for native worlds")
	expectRejected(t, variant(t, validCatalog, "nonzero-on-native", image("type", "Bedrock")), "dataVersion must be zero for native worlds")
	expectRejected(t, variant(t, validCatalog, "tagged", image("image", "ghcr.io/qumine/runtime:paper-1.21.4")), "spec.images[0].image")

	var catalog v1alpha1.MinecraftRuntimeCatalog
	get(t, u, &catalog)
	if got := catalog.Spec.Images[3].LoaderVersion; got != "0.16.10" {
		t.Errorf("loaderVersion = %q, want 0.16.10", got)
	}
	loaderVersion := func(i int, value any) func(o map[string]any) {
		return func(o map[string]any) {
			images, _, _ := unstructured.NestedSlice(o, "spec", "images")
			if value == nil {
				delete(images[i].(map[string]any), "loaderVersion")
			} else {
				images[i].(map[string]any)["loaderVersion"] = value
			}
			set(o, images, "spec", "images")
		}
	}
	const loaderRule = "loaderVersion is required for Fabric, Quilt, Forge and NeoForge and forbidden otherwise"
	for i, tc := range []struct {
		name string
		f    func(o map[string]any)
		want string
	}{
		{"Fabric without loaderVersion", loaderVersion(3, nil), loaderRule},
		{"NeoForge without loaderVersion", loaderVersion(4, nil), loaderRule},
		{"Forge without loaderVersion", func(o map[string]any) {
			loaderVersion(4, nil)(o)
			image("type", "Forge")(o)
			loaderVersion(0, nil)(o)
		}, loaderRule},
		{"Paper with loaderVersion", loaderVersion(0, "0.16.10"), loaderRule},
		{"loaderVersion with a space", loaderVersion(3, "0.16 10"), "spec.images[3].loaderVersion"},
		{"loaderVersion too long", loaderVersion(3, strings.Repeat("1", 65)), "spec.images[3].loaderVersion: Too long"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expectRejected(t, variant(t, validCatalog, fmt.Sprintf("catalog-invalid-%02d", i), tc.f), tc.want)
		})
	}
	// Every character the pattern allows.
	if err := mutate(t, u, loaderVersion(4, "21.1.77-beta+build_"+strings.Repeat("Z", 45))); err != nil {
		t.Errorf("a loaderVersion of 64 allowed characters: %v", err)
	}

	// Defence in depth: the operator refuses downgrades against the world's
	// own data version.
	if err := mutate(t, u, image("dataVersion", int64(4190))); err != nil {
		t.Fatalf("raising dataVersion: %v", err)
	}
	expectInvalid(t, mutate(t, u, image("dataVersion", int64(4179))), "dataVersion of a catalog entry must not decrease")
}
