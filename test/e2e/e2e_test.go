//go:build e2e

// Package e2e runs Operator, Gateway and Server together on a disposable
// cluster. Start it with hack/e2e.sh, see docs/e2e-test.md.
package e2e

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	gatewayv1alpha1 "github.com/qumine/operator/api/gateway/v1alpha1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
	runtimev1 "github.com/qumine/operator/api/runtime/v1"
)

const (
	className  = "e2e"
	world      = "world"
	worldHost  = "world.e2e.example"
	idle       = 5 * time.Minute // the shortest the API allows
	startLimit = 12 * time.Minute
)

func location() *v1alpha1.MinecraftBackupLocation {
	return &v1alpha1.MinecraftBackupLocation{
		Name: className,
		Spec: v1alpha1.MinecraftBackupLocationSpec{Method: v1alpha1.BackupObjectStore, ObjectStore: &v1alpha1.ObjectStoreLocation{
			Endpoint: "https://store." + storeNS + ".svc:9000", Bucket: bucket, Region: "us-east-1", Prefix: "e2e", UsePathStyle: true,
			CredentialsSecretRef: v1alpha1.OperatorSecretReference{Name: "e2e-store"},
		}},
	}
}

func class() *v1alpha1.MinecraftServerClass {
	listener := func(gateway, section string) gwapiv1.ParentReference {
		return gwapiv1.ParentReference{Namespace: new(gwapiv1.Namespace(systemNS)), Name: gwapiv1.ObjectName(gateway), SectionName: new(gwapiv1.SectionName(section))}
	}
	return &v1alpha1.MinecraftServerClass{
		Name: className,
		Spec: v1alpha1.MinecraftServerClassSpec{
			CatalogName: "default",
			Backups:     &v1alpha1.ClassBackups{LocationName: className, LiveBackupTimeout: &metav1.Duration{Duration: 45 * time.Minute}},
			Lifecycle: &v1alpha1.ClassLifecycle{StartupTimeout: &metav1.Duration{Duration: 10 * time.Minute},
				// Saving the first world must not restart the server.
				UpdatePolicy: v1alpha1.UpdateImmediate},
			Exposure: &v1alpha1.Exposure{Gateway: &v1alpha1.ExposureGateway{
				ParentRef: listener("minecraft-java", "java"), BedrockParentRef: new(listener("minecraft-bedrock", "bedrock")),
			}},
		},
	}
}

func newServer(name, host string, eula bool) *v1alpha1.MinecraftServer {
	return &v1alpha1.MinecraftServer{
		Namespace: gamesNS, Name: name,
		Spec: v1alpha1.MinecraftServerSpec{
			ClassName: className, EULA: &v1alpha1.EULA{Accepted: eula},
			Software:    v1alpha1.Software{Type: v1alpha1.SoftwarePaper, Version: "26.3"},
			RunStrategy: v1alpha1.RunOnDemand, IdleTimeout: &metav1.Duration{Duration: idle},
			Hostnames:   []gwapiv1.PreciseHostname{gwapiv1.PreciseHostname(host)},
			WorldPolicy: v1alpha1.WorldPolicyRequireExisting,
			// Geyser puts the route on both Gateways.
			Bedrock:   &v1alpha1.Bedrock{},
			Resources: &v1alpha1.ServerResources{Memory: resource.MustParse("2Gi"), CPU: resource.MustParse("500m")},
			Storage:   &v1alpha1.Storage{Size: new(resource.MustParse("2Gi"))},
			Backups:   &v1alpha1.BackupPolicy{FinalBackup: new(false), BeforeUpdate: new(false)},
		},
	}
}

// install creates the shared location and class once.
func install(c *cluster) {
	c.t.Helper()
	c.createBucket()
	for _, o := range []client.Object{location(), class()} {
		if err := c.Create(c.t.Context(), o); err != nil && !apierrors.IsAlreadyExists(err) {
			c.t.Fatal(err)
		}
	}
	loc, cls := location(), class()
	c.waitCondition(loc, func() []metav1.Condition { return loc.Status.Conditions }, "Ready")
	c.waitCondition(cls, func() []metav1.Condition { return cls.Status.Conditions }, "Ready")
}

// TestInstallation starts no game: the released Gateway and Server catalog
// work with this Operator, and nothing runs before the EULA is accepted.
func TestInstallation(t *testing.T) {
	c := connect(t)
	install(c)
	for name, section := range map[string]string{"minecraft-java": "java", "minecraft-bedrock": "bedrock"} {
		gw := &gwapiv1.Gateway{Namespace: systemNS, Name: name}
		c.waitCondition(gw, func() []metav1.Condition {
			for _, l := range gw.Status.Listeners {
				if string(l.Name) == section {
					return l.Conditions
				}
			}
			return nil
		}, "Programmed")
	}

	srv := newServer("unaccepted", "unaccepted.e2e.example", false)
	c.create(srv)
	defer c.remove(srv)
	c.waitFor(time.Minute, "EULA refusal", func() (bool, string) {
		got := meta.FindStatusCondition(c.server("unaccepted").Status.Conditions, v1alpha1.ServerConditionAccepted)
		return got != nil && got.Reason == v1alpha1.ServerReasonEULANotAccepted, fmt.Sprintf("%+v", got)
	})
	var sts appsv1.StatefulSet
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(srv), &sts); !apierrors.IsNotFound(err) {
		t.Fatalf("a server without an accepted EULA has a StatefulSet: %v", err)
	}
}

// TestWorld follows one cross-play world through its life. The steps build
// on each other, so the first failure ends the test.
func TestWorld(t *testing.T) {
	if os.Getenv("ACCEPT_MINECRAFT_EULA") != "true" {
		t.Skip("review https://aka.ms/MinecraftEULA and set ACCEPT_MINECRAFT_EULA=true if you accept it")
	}
	c := connect(t)
	install(c)
	step := func(name string, f func(c *cluster)) {
		t.Helper()
		if !t.Run(name, func(t *testing.T) { f(c.with(t)) }) {
			t.FailNow()
		}
	}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("last server log:\n%s", c.logs(world, "--tail=60"))
		}
	})
	var firstPod corev1.Pod
	backup := &v1alpha1.MinecraftBackup{Namespace: gamesNS, Name: "live",
		Spec: v1alpha1.MinecraftBackupSpec{ServerName: world}}

	step("a new world starts and is routed", func(c *cluster) {
		c.create(newServer(world, worldHost, true))
		c.waitPhase(world, v1alpha1.ServerRunning, startLimit)
		c.get(world+"-0", &firstPod, gamesNS)
		if args := firstPod.Spec.Containers[0].Args; !slices.Contains(args, "--live-backup-timeout=45m0s") {
			c.t.Errorf("the class's live backup limit is missing from %q", args)
		}
		if got := c.applied(world).Server.WorldPolicy; got != "" {
			c.t.Errorf("the first boot already required a world: %q", got)
		}
		c.waitBedrock(world, metav1.ConditionTrue, "Ready")
		addr, stop := c.forward(systemNS, "service/java-gateway", "minecraft")
		defer stop()
		c.waitFor(2*time.Minute, "the live server list entry", func() (bool, string) {
			st, err := ping(addr, worldHost)
			return err == nil && strings.Contains(st.Version.Name, "26.3"), fmt.Sprintf("%+v %v", st, err)
		})
	})

	step("a live backup completes", func(c *cluster) {
		c.mark(world, "saved")
		c.create(backup)
		c.waitFor(10*time.Minute, "backup", func() (bool, string) {
			c.get(backup.Name, backup, gamesNS)
			if backup.Status.Phase == v1alpha1.OperationFailed {
				c.t.Fatalf("backup failed: %+v", backup.Status.Conditions)
			}
			return backup.Status.Phase == v1alpha1.OperationCompleted, fmt.Sprintf("%+v", backup.Status)
		})
		if backup.Status.CapturedBy != v1alpha1.BackupCapturedByAgent {
			c.t.Errorf("captured by %s, want the running agent", backup.Status.CapturedBy)
		}
		c.mark(world, "after-backup")
	})

	step("a silent Bedrock Gateway keeps the world awake", func(c *cluster) {
		c.scale("bedrock-gateway", 0)
		c.never(idle+3*time.Minute, func() string {
			if s := c.server(world).Status; s.Phase != v1alpha1.ServerRunning {
				return fmt.Sprintf("phase %s while one Gateway does not report", s.Phase)
			}
			return ""
		})
		c.scale("bedrock-gateway", 1)
	})

	step("the idle world sleeps once both Gateways report", func(c *cluster) {
		var pod corev1.Pod
		c.get(world+"-0", &pod, gamesNS)
		if pod.UID != firstPod.UID || pod.Status.ContainerStatuses[0].RestartCount != 0 {
			c.t.Error("the server restarted after its first boot")
		}
		c.waitPhase(world, v1alpha1.ServerSleeping, 2*idle+5*time.Minute)
	})

	step("a list ping does not wake it, a join does", func(c *cluster) {
		addr, stop := c.forward(systemNS, "service/java-gateway", "minecraft")
		defer stop()
		wakes := func() int64 {
			var route gatewayv1alpha1.MinecraftRoute
			c.get(world, &route, gamesNS)
			return route.Status.WakeRequests
		}
		before := wakes()
		st, err := ping(addr, worldHost)
		if err != nil || !strings.Contains(string(st.Description), "Sleeping") {
			c.t.Errorf("sleeping list entry = %s, %v", st.Description, err)
		}
		c.never(30*time.Second, func() string {
			if n := wakes(); n != before {
				return fmt.Sprintf("a list ping moved wakeRequests from %d to %d", before, n)
			}
			return ""
		})
		if err := join(addr, worldHost); err != nil {
			c.t.Fatal(err)
		}
		c.waitPhase(world, v1alpha1.ServerRunning, startLimit)
		if got := c.applied(world).Server.WorldPolicy; got != runtimev1.WorldPolicyRequireExisting {
			c.t.Errorf("worldPolicy after the first boot = %q", got)
		}
		c.expectMark(world, "after-backup")
	})

	step("a missing world is refused", func(c *cluster) {
		c.edit(world, func(s *v1alpha1.MinecraftServer) { s.Spec.RunStrategy = v1alpha1.RunStopped })
		c.waitPhase(world, v1alpha1.ServerStopped, 5*time.Minute)
		c.onVolume("wipe", "rm -rf /data/world && test ! -e /data/world")
		c.edit(world, func(s *v1alpha1.MinecraftServer) { s.Spec.RunStrategy = v1alpha1.RunAlways })
		c.waitFor(5*time.Minute, "refusal in the log", func() (bool, string) {
			out := c.logs(world) + c.logs(world, "--previous")
			return strings.Contains(out, "worldPolicy RequireExisting: missing world/level.dat"), out
		})
		if s := c.server(world).Status; s.Phase == v1alpha1.ServerRunning {
			c.t.Error("the server runs without its world")
		}
		c.edit(world, func(s *v1alpha1.MinecraftServer) { s.Spec.RunStrategy = v1alpha1.RunStopped })
		c.waitPhase(world, v1alpha1.ServerStopped, 5*time.Minute)
		c.onVolume("check", "test ! -e /data/world")
	})

	step("the backup brings the world back", func(c *cluster) {
		restore := &v1alpha1.MinecraftRestore{Namespace: gamesNS, Name: "live",
			Spec: v1alpha1.MinecraftRestoreSpec{ServerName: world, Source: v1alpha1.DataSource{
				Backup: &v1alpha1.LocalBackupReference{Name: v1alpha1.ObjectName(backup.Name), UID: v1alpha1.UID(backup.UID)}}}}
		c.create(restore)
		c.waitFor(10*time.Minute, "restore", func() (bool, string) {
			c.get(restore.Name, restore, gamesNS)
			if restore.Status.Phase == v1alpha1.OperationFailed {
				c.t.Fatalf("restore failed: %+v", restore.Status.Conditions)
			}
			return restore.Status.Phase == v1alpha1.OperationCompleted, fmt.Sprintf("%+v", restore.Status)
		})
		c.edit(world, func(s *v1alpha1.MinecraftServer) { s.Spec.RunStrategy = v1alpha1.RunAlways })
		c.waitPhase(world, v1alpha1.ServerRunning, startLimit)
		if got := c.applied(world).Server.WorldPolicy; got != runtimev1.WorldPolicyRequireExisting {
			c.t.Errorf("a restored world starts with worldPolicy %q", got)
		}
		c.expectMark(world, "saved")
	})
}

// TestBrokenGeyser gives a server a Geyser download that cannot be verified.
// It needs a Server runtime that keeps the sidecar running (v0.3.2 or newer).
func TestBrokenGeyser(t *testing.T) {
	if os.Getenv("ACCEPT_MINECRAFT_EULA") != "true" {
		t.Skip("review https://aka.ms/MinecraftEULA and set ACCEPT_MINECRAFT_EULA=true if you accept it")
	}
	c := connect(t)
	install(c)
	const name, host = "java-only", "java-only.e2e.example"
	srv := newServer(name, host, true)
	srv.Spec.Bedrock = &v1alpha1.Bedrock{
		GeyserURL:      "https://download.geysermc.org/v2/projects/geyser/versions/2.12.2/builds/1344/downloads/standalone",
		GeyserChecksum: "sha256:" + strings.Repeat("0", 64),
	}
	c.create(srv)
	defer c.remove(srv)
	c.waitPhase(name, v1alpha1.ServerRunning, startLimit)
	c.waitBedrock(name, metav1.ConditionFalse, "GeyserUnavailable")
	addr, stop := c.forward(systemNS, "service/java-gateway", "minecraft")
	defer stop()
	c.waitFor(2*time.Minute, "the live server list entry", func() (bool, string) {
		st, err := ping(addr, host)
		return err == nil && strings.Contains(st.Version.Name, "26.3"), fmt.Sprintf("%+v %v", st, err)
	})
	// Longer than several retries: the Pod must not flap.
	c.never(90*time.Second, func() string {
		var pod corev1.Pod
		c.get(name+"-0", &pod, gamesNS)
		for _, s := range pod.Status.ContainerStatuses {
			if !s.Ready || s.RestartCount != 0 {
				return fmt.Sprintf("container %s: ready=%v restarts=%d", s.Name, s.Ready, s.RestartCount)
			}
		}
		return ""
	})
}

// TestVanillaMap draws a map beside a Vanilla server. It needs a Server
// runtime from v0.4.0.
func TestVanillaMap(t *testing.T) {
	if os.Getenv("ACCEPT_MINECRAFT_EULA") != "true" || os.Getenv("ACCEPT_BLUEMAP_DOWNLOAD") != "true" {
		t.Skip("set ACCEPT_BLUEMAP_DOWNLOAD=true as well if you accept Mojang's EULA for the Minecraft client and own Java Edition")
	}
	c := connect(t)
	install(c)
	const name = "mapped"
	srv := newServer(name, "mapped.e2e.example", true)
	srv.Spec.Bedrock = nil
	srv.Spec.Software = v1alpha1.Software{Type: v1alpha1.SoftwareVanilla, Version: "26.4"}
	srv.Spec.BlueMap = &v1alpha1.BlueMap{AcceptDownload: true}
	c.create(srv)
	defer c.remove(srv)
	c.waitPhase(name, v1alpha1.ServerRunning, startLimit)
	c.waitFor(5*time.Minute, "BlueMapReady", func() (bool, string) {
		got := meta.FindStatusCondition(c.server(name).Status.Conditions, v1alpha1.ServerConditionBlueMapReady)
		return got != nil && got.Status == metav1.ConditionTrue, fmt.Sprintf("%+v", got)
	})
	c.console(name, "forceload add 0 0 63 63")
	c.waitFor(3*time.Minute, "drawn terrain", func() (bool, string) {
		c.console(name, "save-all flush")
		out, err := c.exec(name, "find /data/cache/bluemap/web/maps/overworld/tiles/0 -type f | wc -l")
		return err == nil && strings.TrimSpace(out) != "0", fmt.Sprintf("%q %v", out, err)
	})
}

func (c *cluster) waitBedrock(name string, status metav1.ConditionStatus, reason string) {
	c.t.Helper()
	c.waitFor(3*time.Minute, fmt.Sprintf("BedrockReady=%s", status), func() (bool, string) {
		got := meta.FindStatusCondition(c.server(name).Status.Conditions, v1alpha1.ServerConditionBedrockReady)
		return got != nil && got.Status == status && got.Reason == reason, fmt.Sprintf("%+v", got)
	})
}

// onVolume runs a shell command on the stopped server's data.
func (c *cluster) onVolume(name, command string) {
	c.t.Helper()
	claim := c.server(world).Status.Storage.ClaimName
	pod := &corev1.Pod{Namespace: gamesNS, Name: "e2e-" + name, Spec: corev1.PodSpec{
		RestartPolicy: corev1.RestartPolicyNever, AutomountServiceAccountToken: new(false),
		Containers: []corev1.Container{{Name: "sh", Image: "busybox:1.37.0", Command: []string{"sh", "-c", command},
			VolumeMounts: []corev1.VolumeMount{{Name: "data", MountPath: "/data"}}}},
		Volumes: []corev1.Volume{{Name: "data", PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: string(claim)}}},
	}}
	c.create(pod)
	defer c.remove(pod)
	c.waitFor(2*time.Minute, name+" on the volume", func() (bool, string) {
		c.get(pod.Name, pod, gamesNS)
		if pod.Status.Phase == corev1.PodFailed {
			c.t.Fatalf("%q failed on the volume", command)
		}
		return pod.Status.Phase == corev1.PodSucceeded, string(pod.Status.Phase)
	})
}
