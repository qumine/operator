package server

import (
	"bufio"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
	"github.com/qumine/operator/optest"
	"github.com/qumine/operator/resolve"
)

// The map must not be able to take the game offline or change its world.
func TestBlueMapCannotAffectTheGame(t *testing.T) {
	a := optest.Applied()
	a.Pod.BlueMap = true
	spec := StatefulSet(optest.Server(), StatefulSetInput{Applied: a, Replicas: 1, Hash: "map"}).Spec.Template.Spec
	if len(spec.Containers) != 2 {
		t.Fatalf("containers = %d, want the game and the map", len(spec.Containers))
	}
	game, side := spec.Containers[0], spec.Containers[1]
	if side.Image != game.Image {
		t.Errorf("a second image %s could keep the Pod unready", side.Image)
	}
	if side.ReadinessProbe != nil || side.StartupProbe != nil || side.LivenessProbe != nil {
		t.Error("a probe on the map gates the game")
	}
	for _, m := range side.VolumeMounts {
		switch {
		case m.Name == "bluemap-tmp":
		case m.Name == "data" && m.SubPath == "world" && m.ReadOnly:
		case m.Name == "data" && m.SubPath == "cache/bluemap":
		default:
			t.Errorf("unexpected mount %+v", m)
		}
	}
}

func TestBlueMapPortStaysPrivate(t *testing.T) {
	srv := optest.Server()
	srv.Spec.BlueMap = &v1alpha1.BlueMap{AcceptDownload: true}
	if ports := publishedPorts(srv); len(ports) != 0 {
		t.Errorf("published ports: %+v", ports)
	}
	var rules []networkingv1.NetworkPolicyIngressRule
	for _, r := range NetworkPolicy(srv, serviceClass(""), optest.Network).Spec.Ingress {
		for _, p := range r.Ports {
			if p.Port.IntValue() == resolve.BlueMapPort {
				rules = append(rules, r)
			}
		}
	}
	if len(rules) != 2 || len(rules[0].From) == 0 || len(rules[1].From) == 0 {
		t.Errorf("want the namespace and the operator only, got %+v", rules)
	}
}

// Server images before v0.4.0 exit on the unknown command, and an exited
// container would make the Pod unready.
func TestBlueMapOutlivesItsLauncher(t *testing.T) {
	cmd := exec.Command("/bin/sh", "-c", strings.ReplaceAll(blueMapScript, "/usr/local/bin/qumine-agent", "/nonexistent/qumine-agent"))
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	found := false
	for lines := bufio.NewScanner(stderr); !found && lines.Scan(); {
		found = strings.Contains(lines.Text(), "v0.4.0")
	}
	if !found {
		t.Fatal("the container exited, or did not say what it needs")
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Errorf("stopping the container: %v", err)
	}
}

func TestBlueMapReady(t *testing.T) {
	srv, now := optest.Server(), time.Now()
	srv.Spec.BlueMap = &v1alpha1.BlueMap{AcceptDownload: true}
	pod := &corev1.Pod{
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "server"}, {Name: "bluemap"}}},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning, PodIP: "10.0.0.1",
			Conditions:        []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			ContainerStatuses: []corev1.ContainerStatus{{Name: "server", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}},
		},
	}
	want := func(health sidecarHealth, status metav1.ConditionStatus, reason string) {
		t.Helper()
		b := newStatusBuilder(srv, &observed{class: optest.Class(), pod: pod}, now)
		b.replicas, b.blueMap = new(int32(1)), health
		next := b.build()
		if !meta.IsStatusConditionTrue(next.Conditions, v1alpha1.ServerConditionReady) {
			t.Fatalf("the game is not ready: %+v", next.Conditions)
		}
		got := meta.FindStatusCondition(next.Conditions, v1alpha1.ServerConditionBlueMapReady)
		if got == nil || got.Status != status || got.Reason != reason {
			t.Errorf("%+v, want %s/%s", got, status, reason)
		}
	}
	want(sidecarHealth{checked: true, ready: true}, metav1.ConditionTrue, reasonReady)
	want(sidecarHealth{checked: true}, metav1.ConditionFalse, "BlueMapUnavailable")
	want(sidecarHealth{}, metav1.ConditionUnknown, "BlueMapCheckPending")
	pod.Spec.Containers = pod.Spec.Containers[:1]
	want(sidecarHealth{}, metav1.ConditionFalse, "RestartRequired")
}

// An import needs an empty volume, which the map's mounts would fill. The map
// follows at the next start, without restarting the imported world.
func TestBlueMapWaitsForAnImport(t *testing.T) {
	t.Parallel()
	c := scenario(t)
	c.Fixtures("maps", false)
	optest.Edit(c, &v1alpha1.MinecraftRuntimeCatalog{Name: "maps"}, func(k *v1alpha1.MinecraftRuntimeCatalog) {
		k.Spec.Images = append(k.Spec.Images, v1alpha1.RuntimeImage{Type: v1alpha1.SoftwareVanilla, Version: "26.4", Image: optest.PaperImage, DataVersion: 5023})
	})
	optest.Edit(c, &v1alpha1.MinecraftServerClass{Name: "maps"}, func(k *v1alpha1.MinecraftServerClass) {
		k.Spec.Lifecycle = &v1alpha1.ClassLifecycle{UpdatePolicy: v1alpha1.UpdateImmediate}
	})
	hasMap := func() bool {
		t.Helper()
		return slices.ContainsFunc(c.StatefulSet("imported").Spec.Template.Spec.Containers, func(k corev1.Container) bool { return k.Name == "bluemap" })
	}
	srv := c.RunningServer("imported", "maps", func(s *v1alpha1.MinecraftServer) {
		s.Spec.Software = v1alpha1.Software{Type: v1alpha1.SoftwareVanilla, Version: "26.4"}
		s.Spec.BlueMap = &v1alpha1.BlueMap{AcceptDownload: true}
		s.Spec.Bootstrap = &v1alpha1.DataSource{Archive: &v1alpha1.ArchiveSource{URL: "https://worlds.example/w.zip", Checksum: v1alpha1.Checksum("sha256:" + strings.Repeat("a", 64))}}
	})
	if hasMap() {
		t.Fatal("the map's mounts are in the way of the import, or saving the world restarted the server")
	}
	if err := optest.ExpectCondition(srv, v1alpha1.ServerConditionUpdatePending, metav1.ConditionFalse, reasonUpToDate); err != nil {
		t.Error(err)
	}
	optest.Edit(c, srv, func(s *v1alpha1.MinecraftServer) { s.Spec.RunStrategy = v1alpha1.RunStopped })
	c.Settle()
	c.StopPodWhenScaledDown("imported")
	c.Settle()
	optest.Edit(c, srv, func(s *v1alpha1.MinecraftServer) { s.Spec.RunStrategy = v1alpha1.RunAlways })
	c.Settle()
	if !hasMap() {
		t.Error("the next start has no map")
	}
}
