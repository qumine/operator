package server

import (
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	agentv1 "github.com/qumine/operator/api/agent/v1"
	gatewayv1alpha1 "github.com/qumine/operator/api/gateway/v1alpha1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
	runtimev1 "github.com/qumine/operator/api/runtime/v1"

	"github.com/qumine/operator/optest"
	"github.com/qumine/operator/resolve"
	"github.com/qumine/operator/serverclass"
	"github.com/qumine/operator/workload"
)

// scenario is a cluster with the server controller.
func scenario(t *testing.T) *optest.Cluster {
	return scenarioWith(t, &events.FakeRecorder{})
}

// scenarioWith is a scenario whose server controller records events to rec.
func scenarioWith(t *testing.T, rec events.EventRecorder) *optest.Cluster {
	c := optest.NewCluster(t, indexes)
	c.Run(&v1alpha1.MinecraftServerList{}, scenarioReconciler(c, rec))
	return c
}

func scenarioReconciler(c *optest.Cluster, rec events.EventRecorder) *Reconciler {
	return &Reconciler{Client: c, APIReader: c, OperatorNamespace: optest.OperatorNamespace,
		Agents: optest.Keyring, AgentClient: optest.NewAgents(optest.NewMemoryStore()), Events: rec, Network: optest.Network}
}

func TestScheduledBackups(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := scenario(t)
		c.Fixtures("sched-class", true)
		c.RunningServer("sched", "sched-class", func(s *v1alpha1.MinecraftServer) {
			s.Spec.Backups = &v1alpha1.BackupPolicy{Schedule: "@hourly"}
		})
		if s := c.Server("sched"); s.Status.NextScheduledBackupTime == nil {
			t.Fatal("no next backup time")
		}
		time.Sleep(61 * time.Minute)
		c.Settle()
		var list v1alpha1.MinecraftBackupList
		if err := c.List(t.Context(), &list, client.InNamespace("games")); err != nil {
			t.Fatal(err)
		}
		for _, b := range list.Items {
			if b.Spec.ServerName == "sched" && b.Spec.Trigger == v1alpha1.BackupScheduled {
				return
			}
		}
		t.Error("no scheduled backup")
	})
}

// Pruning spares a scheduled backup that is held, and takes the others beyond
// keep.
func TestPruningSparesAHeldBackup(t *testing.T) {
	t.Parallel()
	c := scenario(t)
	var backups []v1alpha1.MinecraftBackup
	for i, name := range []string{"held", "older", "newest"} {
		b := &v1alpha1.MinecraftBackup{Name: name, Namespace: "games",
			Spec: v1alpha1.MinecraftBackupSpec{ServerName: "sched", ServerUID: "11111111-2222-4333-8444-555555555555", Trigger: v1alpha1.BackupScheduled}}
		if name == "held" {
			b.Spec.HoldUntil = &metav1.Time{Time: time.Now().Add(time.Hour)}
		}
		c.MustCreate(b)
		b.CreationTimestamp = metav1.NewTime(time.Now().Add(time.Duration(i-3) * time.Hour))
		b.Status.Phase = v1alpha1.OperationCompleted
		backups = append(backups, *b)
	}
	if _, err := scenarioReconciler(c, nil).pruneScheduled(t.Context(), backups, 1); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]bool{"held": true, "older": false, "newest": true} {
		if got := c.Exists(optest.Key(name), &v1alpha1.MinecraftBackup{}); got != want {
			t.Errorf("%s is there: %v, want %v", name, got, want)
		}
	}
}

// Withdrawing the EULA stops a server that runs.
func TestServerStopsWhenTheEULAIsWithdrawn(t *testing.T) {
	t.Parallel()
	c := scenario(t)
	c.Fixtures("eula-class", false)
	srv := optest.NewServer("eula", "eula-class")
	c.MustCreate(srv)
	c.Settle()
	c.StartPod("eula")
	optest.Edit(c, srv, func(s *v1alpha1.MinecraftServer) { s.Spec.EULA.Accepted = false })
	c.Settle()
	if sts := c.StatefulSet("eula"); *sts.Spec.Replicas != 0 {
		t.Errorf("replicas = %d; withdrawing the EULA must stop the server", *sts.Spec.Replicas)
	}
	if err := optest.ExpectCondition(c.Server("eula"), v1alpha1.ServerConditionAccepted, metav1.ConditionFalse, v1alpha1.ServerReasonEULANotAccepted); err != nil {
		t.Error(err)
	}
}

// TestDefaultClassWithServiceExposure runs a server without a class name on
// the default class, which gives each server its own LoadBalancer Service.
func TestDefaultClassWithServiceExposure(t *testing.T) {
	t.Parallel()
	c := scenario(t)
	cls := "default-service-class"
	catalog, class := optest.FixtureObjects(cls, false)
	class.Annotations = map[string]string{v1alpha1.AnnotationDefaultClass: "true"}
	class.Spec.Exposure = &v1alpha1.Exposure{Service: &v1alpha1.ExposureService{Annotations: map[string]string{"example.com/pool": "games"}}}
	c.MustCreate(catalog)
	c.MustCreate(class)
	srv := optest.NewServer("lb", "")
	srv.Spec.RunStrategy = v1alpha1.RunOnDemand
	c.MustCreate(srv)
	c.Settle()

	svc := &corev1.Service{Namespace: "games", Name: "lb"}
	c.Read(svc)
	if svc.Spec.Type != corev1.ServiceTypeLoadBalancer || svc.Annotations["example.com/pool"] != "games" {
		t.Fatalf("the server gets no LoadBalancer Service: %+v", svc.Spec)
	}
	s := c.Server("lb")
	if s.Status.AppliedClass == nil || string(s.Status.AppliedClass.Name) != cls {
		t.Fatalf("appliedClass = %+v", s.Status.AppliedClass)
	}
	if err := optest.ExpectCondition(s, v1alpha1.ServerConditionAccepted, metav1.ConditionFalse, v1alpha1.ServerReasonSleepRequiresGateway); err != nil {
		t.Fatal(err)
	}
	if fields := s.Status.UnappliedFields; len(fields) != 1 || fields[0].Path != "spec.runStrategy" || fields[0].EffectiveValue != "Always" {
		t.Fatalf("OnDemand without a gateway must fall back to Always: %+v", fields)
	}
	if *c.StatefulSet("lb").Spec.Replicas != 1 {
		t.Fatal("direct server did not start")
	}
	if err := optest.ExpectCondition(s, v1alpha1.ServerConditionRoutable, metav1.ConditionFalse, v1alpha1.ServerReasonAddressPending); err != nil {
		t.Fatal(err)
	}
	if c.Exists(optest.Key("lb"), &gatewayv1alpha1.MinecraftRoute{}) {
		t.Error("Service exposure needs no route")
	}

	svc.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: "203.0.113.7"}}
	if err := c.Status().Update(t.Context(), svc); err != nil {
		t.Fatal(err)
	}
	c.Settle()
	s = c.Server("lb")
	if len(s.Status.Addresses) != 1 || s.Status.Addresses[0] != (v1alpha1.ServerAddress{Hostname: "203.0.113.7", Port: 25565}) {
		t.Fatalf("the load balancer address is not reported: addresses = %+v", s.Status.Addresses)
	}
	if err := optest.ExpectCondition(s, v1alpha1.ServerConditionRoutable, metav1.ConditionTrue, "Routable"); err != nil {
		t.Fatal(err)
	}
}

// An in-game /stop (exit code 0) puts an OnDemand server to sleep. The
// container restarts at once, so its Pod is not ready when the exit shows.
func TestCleanExitSleeps(t *testing.T) {
	t.Parallel()
	c := scenario(t)
	c.Fixtures("exited-class", false)
	c.RunningServer("exited", "exited-class", func(s *v1alpha1.MinecraftServer) {
		s.Spec.RunStrategy = v1alpha1.RunOnDemand
		s.Spec.IdleTimeout = &metav1.Duration{Duration: time.Hour}
	})
	if !c.Exists(optest.Key("exited"), &gatewayv1alpha1.MinecraftRoute{}) {
		t.Fatal("the route does not exist")
	}
	pod := &corev1.Pod{Namespace: "games", Name: "exited-0"}
	c.Read(pod)
	now := metav1.Now()
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse, LastTransitionTime: now}}
	cs := &pod.Status.ContainerStatuses[0]
	cs.Ready, cs.RestartCount = false, 1
	cs.State = corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: now}}
	cs.LastTerminationState = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Reason: "Completed", FinishedAt: now}}
	if err := c.Status().Update(t.Context(), pod); err != nil {
		t.Fatal(err)
	}
	c.Settle()
	route := &gatewayv1alpha1.MinecraftRoute{Namespace: "games", Name: "exited"}
	c.Read(route)
	if !route.Spec.Drain || route.Spec.Unavailable == nil || !route.Spec.Unavailable.WakeOnJoin {
		t.Errorf("the route does not drain for sleep: %+v", route.Spec)
	}
	if c.Server("exited").Status.Wake == nil {
		t.Error("the wake baseline must be persisted before the drain")
	}
	if err := optest.ExpectCondition(c.Server("exited"), v1alpha1.ServerConditionProgressing, metav1.ConditionTrue,
		v1alpha1.ServerReasonGoingToSleep); err != nil {
		t.Error(err)
	}
}

// A sleepRequest puts a running OnDemand server that is not idle to sleep at
// once: it drains like an idle sleep, sleeps once the gateway applied the
// drain, and a join wakes it as usual.
func TestSleepRequestSleeps(t *testing.T) {
	t.Parallel()
	rec := events.NewFakeRecorder(16)
	c := scenarioWith(t, rec)
	c.Fixtures("asked-class", false)
	srv := c.RunningServer("asked", "asked-class", func(s *v1alpha1.MinecraftServer) {
		s.Spec.RunStrategy = v1alpha1.RunOnDemand
		s.Spec.IdleTimeout = &metav1.Duration{Duration: time.Hour}
	})
	if srv.Status.Wake != nil {
		t.Fatal("a wake baseline before the request proves nothing")
	}
	optest.Edit(c, srv, func(s *v1alpha1.MinecraftServer) { s.Spec.SleepRequest = "2026-12-15T10.00.00Z" })
	c.Settle()

	route := &gatewayv1alpha1.MinecraftRoute{Namespace: "games", Name: "asked"}
	c.Read(route)
	if !route.Spec.Drain || route.Spec.Unavailable == nil || !route.Spec.Unavailable.WakeOnJoin {
		t.Fatalf("the route does not drain for sleep: %+v", route.Spec)
	}
	s := c.Server("asked")
	if s.Status.Wake == nil || string(s.Status.Wake.RouteUID) != string(route.UID) {
		t.Errorf("the wake baseline must be persisted before the drain: %+v", s.Status.Wake)
	}
	if *c.StatefulSet("asked").Spec.Replicas != 1 || s.Status.Phase != v1alpha1.ServerRunning {
		t.Fatalf("the server stopped before the gateway applied the drain: phase %s", s.Status.Phase)
	}
	if err := optest.ExpectCondition(s, v1alpha1.ServerConditionProgressing, metav1.ConditionTrue, v1alpha1.ServerReasonGoingToSleep); err != nil {
		t.Error(err)
	}
	if s.Status.ObservedSleepRequest != "2026-12-15T10.00.00Z" {
		t.Errorf("observedSleepRequest = %q once the drain started", s.Status.ObservedSleepRequest)
	}

	route.Status.Parents = []gatewayv1alpha1.RouteParentStatus{{
		ParentRef: route.Spec.ParentRefs[0], ControllerName: gatewayv1alpha1.ControllerName,
		Conditions: []metav1.Condition{{Type: gatewayv1alpha1.RouteConditionProgrammed, Status: metav1.ConditionTrue,
			Reason: "Programmed", ObservedGeneration: route.Generation, LastTransitionTime: metav1.Now()}}}}
	if err := c.Status().Update(t.Context(), route); err != nil {
		t.Fatal(err)
	}
	c.Settle()
	c.StopPodWhenScaledDown("asked")
	c.Settle()
	s = c.Server("asked")
	if s.Status.Phase != v1alpha1.ServerSleeping {
		t.Fatalf("phase = %s, want Sleeping", s.Status.Phase)
	}
	if s.Status.ObservedSleepRequest != "2026-12-15T10.00.00Z" {
		t.Errorf("observedSleepRequest = %q", s.Status.ObservedSleepRequest)
	}
	requested := 0
	for len(rec.Events) > 0 {
		e := <-rec.Events
		if strings.Contains(e, "SleepRequest") {
			if !strings.HasPrefix(e, "Normal SleepRequested ") {
				t.Errorf("event %q", e)
			}
			requested++
		}
	}
	if requested != 1 {
		t.Errorf("%d sleep events, want one SleepRequested", requested)
	}

	c.Read(route)
	route.Status.WakeRequests++
	if err := c.Status().Update(t.Context(), route); err != nil {
		t.Fatal(err)
	}
	c.Settle()
	if *c.StatefulSet("asked").Spec.Replicas != 1 {
		t.Error("a join does not wake the server")
	}
	if s := c.Server("asked"); s.Status.Phase != v1alpha1.ServerProvisioning {
		t.Fatalf("phase after a join = %s, want Provisioning", s.Status.Phase)
	}
	checkRoute := func(motd gatewayv1alpha1.MOTD, hold bool) {
		t.Helper()
		c.Read(route)
		u := route.Spec.Unavailable
		if u.MOTD != motd || (u.HoldTimeout != nil) != hold || u.WakeOnJoin || route.Spec.Drain || strings.Contains(string(u.DisconnectMessage), "private") {
			t.Fatalf("unexpected awake route: %+v", u)
		}
	}
	checkRoute("Preparing the server", true)
	pod := c.StartPod("asked")
	pod.Status.ContainerStatuses[0].Ready = false
	pod.Status.Conditions[0].Status = corev1.ConditionFalse
	if err := c.Status().Update(t.Context(), pod); err != nil {
		t.Fatal(err)
	}
	c.Settle()
	s = c.Server("asked")
	if s.Status.Phase != v1alpha1.ServerStarting {
		t.Fatalf("phase while Minecraft loads = %s, want Starting", s.Status.Phase)
	}
	if err := optest.ExpectCondition(s, v1alpha1.ServerConditionReady, metav1.ConditionFalse, reasonStarting); err != nil {
		t.Error(err)
	}
	checkRoute("Starting - try again in a moment", true)
	running := pod.Status.ContainerStatuses[0].State
	pod.Status.ContainerStatuses[0].State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff", Message: "private failure"}}
	pod.Status.ContainerStatuses[0].LastTerminationState.Terminated = &corev1.ContainerStateTerminated{ExitCode: 1, Message: "InvalidConfig: private details"}
	if err := c.Status().Update(t.Context(), pod); err != nil {
		t.Fatal(err)
	}
	c.Settle()
	checkRoute("Server failed to start", false)
	pod.Status.ContainerStatuses[0].State = running
	if err := c.Status().Update(t.Context(), pod); err != nil {
		t.Fatal(err)
	}
	c.Settle()
	checkRoute("Starting - try again in a moment", true)
	pod.Status.ContainerStatuses[0].Ready = true
	pod.Status.Conditions[0].Status = corev1.ConditionTrue
	if err := c.Status().Update(t.Context(), pod); err != nil {
		t.Fatal(err)
	}
	c.Settle()
	if s := c.Server("asked"); s.Status.Phase != v1alpha1.ServerRunning {
		t.Fatalf("phase after readiness = %s, want Running", s.Status.Phase)
	}
}

// A bootstrap restore's Job extracts data from outside the cluster before
// the server's first start, which is when its other objects are applied:
// it must still run under the Jobs' NetworkPolicy.
func TestBootstrapRestoreRunsUnderTheJobPolicy(t *testing.T) {
	t.Parallel()
	c := scenario(t)
	c.Fixtures("seeded", false)
	srv := optest.NewServer("seeded", "seeded")
	srv.Spec.Bootstrap = &v1alpha1.DataSource{Backup: &v1alpha1.LocalBackupReference{Name: "world", UID: "44444444-5555-4666-8777-888888888888"}}
	c.MustCreate(srv)
	c.Settle()
	if !c.Exists(optest.Key("seeded-bootstrap"), &v1alpha1.MinecraftRestore{}) {
		t.Fatal("the bootstrap restore does not exist")
	}
	if !c.Exists(optest.Key(PolicyName(c.Server("seeded"), "job")), &networkingv1.NetworkPolicy{}) {
		t.Error("the bootstrap restore runs without the Jobs' NetworkPolicy")
	}
}

func TestVolumeHeldWithoutStarting(t *testing.T) {
	t.Parallel()
	c := scenario(t)
	c.Fixtures("files-class", false)
	srv := optest.NewServer("offline", "files-class")
	srv.Spec.RunStrategy = v1alpha1.RunStopped
	c.MustCreate(srv)
	c.Settle()
	srv = c.Server(srv.Name)
	files := workload.FilesPod(srv, "offline-data", &corev1.PodSpec{})
	c.MustCreate(files)
	c.Settle()
	check := func(status metav1.ConditionStatus, reason string) {
		t.Helper()
		s := c.Server(srv.Name)
		if s.Status.Phase != v1alpha1.ServerStopped || !s.Status.LastStopTime.Equal(srv.Status.LastStopTime) {
			t.Fatalf("file manager changed server lifecycle: %+v", s.Status)
		}
		if err := optest.ExpectCondition(s, v1alpha1.ServerConditionVolumeHeld, status, reason); err != nil {
			t.Fatal(err)
		}
	}
	check(metav1.ConditionTrue, v1alpha1.ServerReasonFileManager)
	if err := c.Delete(t.Context(), files); err != nil {
		t.Fatal(err)
	}
	c.Settle()
	check(metav1.ConditionFalse, v1alpha1.ServerReasonReleased)
}

// A failed preflight must leave a running server, including its restart
// token, alone. A different pack can still be checked and rolled out.
func TestCheckContentBeforeRestart(t *testing.T) {
	t.Parallel()
	c := scenario(t)
	c.Fixtures("packs", false)
	optest.Edit(c, &v1alpha1.MinecraftServerClass{Name: "packs"}, func(class *v1alpha1.MinecraftServerClass) { class.Spec.PackImportClaim = "packs-ro" })
	optest.Edit(c, &v1alpha1.MinecraftRuntimeCatalog{Name: "packs"}, func(cat *v1alpha1.MinecraftRuntimeCatalog) {
		cat.Spec.Images = append(cat.Spec.Images, v1alpha1.RuntimeImage{Type: v1alpha1.SoftwareFabric, Version: "1.21.4", Image: optest.PaperImage, DataVersion: 4189, LoaderVersion: "0.16.10"})
	})
	srv := c.RunningServer("modded", "packs", func(s *v1alpha1.MinecraftServer) { s.Spec.Software.Type = v1alpha1.SoftwareFabric })
	original := c.StatefulSet(srv.Name).Spec.Template.Annotations[AnnotationConfigHash]
	expectOld := func(reason string) {
		t.Helper()
		c.Settle()
		if err := optest.ExpectCondition(c.Server(srv.Name), v1alpha1.ServerConditionUpdatePending, metav1.ConditionTrue, reason); err != nil {
			t.Fatal(err)
		}
		set := c.StatefulSet(srv.Name)
		tmpl := set.Spec.Template.Annotations
		if *set.Spec.Replicas != 1 || tmpl[AnnotationConfigHash] != original || tmpl[AnnotationRestartRequest] != "" {
			t.Fatalf("preflight disturbed the running server: %v", tmpl)
		}
	}
	for _, id := range []string{"0", "a", "b"} {
		optest.Edit(c, srv, func(s *v1alpha1.MinecraftServer) {
			s.Spec.Modpack = &v1alpha1.Modpack{URL: "https://example.com/pack.mrpack", Checksum: v1alpha1.Checksum("sha512:" + strings.Repeat(id, 128))}
			if id == "b" {
				s.Spec.Software.LoaderVersion = "0.16.10"
				s.Spec.Modpack.Format = "ServerZip"
				s.Spec.Modpack.URL = ""
				s.Spec.Modpack.File = "pack.zip"
			}
			s.Spec.RestartRequest = id
		})
		expectOld(v1alpha1.ServerReasonCheckingContent)
		var jobs batchv1.JobList
		if err := c.List(t.Context(), &jobs); err != nil {
			t.Fatal(err)
		}
		var check *batchv1.Job
		for i := range jobs.Items {
			if len(jobs.Items[i].Status.Conditions) == 0 && jobs.Items[i].DeletionTimestamp.IsZero() {
				if check != nil {
					t.Fatal("a superseded content check can still consume the job quota")
				}
				check = &jobs.Items[i]
			}
		}
		if check == nil {
			t.Fatal("no active check")
		}
		pod := check.Spec.Template.Spec
		if pod.Containers[0].Args[0] != "check" || pod.Volumes[0].ConfigMap == nil || *pod.AutomountServiceAccountToken {
			t.Fatal("invalid check Pod")
		}
		for _, v := range pod.Volumes {
			if v.Secret != nil || v.PersistentVolumeClaim != nil && (id != "b" || v.PersistentVolumeClaim.ClaimName != "packs-ro" || !v.PersistentVolumeClaim.ReadOnly) {
				t.Fatal("upgrade check can access the world or backup credentials")
			}
		}
		if id == "0" {
			continue
		} // edit again before the first Pod mounts its config
		if id == "a" {
			c.RunJob(check.Namespace, check.Name, false, agentv1.JobResult{Phase: agentv1.PhaseFailed, Message: "incompatible loader"})
			expectOld(v1alpha1.ServerReasonContentCheckFailed)
		} else {
			checkImport := func(spec corev1.PodSpec) {
				t.Helper()
				for _, v := range spec.Volumes {
					if pvc := v.PersistentVolumeClaim; pvc != nil && pvc.ClaimName == "packs-ro" && pvc.ReadOnly {
						for _, m := range spec.Containers[0].VolumeMounts {
							if m.Name == v.Name && m.MountPath == "/imports" && m.ReadOnly {
								return
							}
						}
					}
				}
				t.Fatal("missing read-only ZIP import")
			}
			checkImport(pod)
			if pod.Containers[0].Resources.Limits.StorageEphemeral().Value() != 5<<30 {
				t.Error("insufficient staging space for wrapped ZIP")
			}
			c.RunJob(check.Namespace, check.Name, true, agentv1.JobResult{Phase: agentv1.PhaseSucceeded})
			c.Settle()
			checkImport(c.StatefulSet(srv.Name).Spec.Template.Spec)
			tmpl := c.StatefulSet(srv.Name).Spec.Template.Annotations
			if tmpl[AnnotationConfigHash] == original || tmpl[AnnotationRestartRequest] != id {
				t.Fatal("corrected update never reached the server")
			}
		}
	}
}

// The same Java image can serve two exact loaders. Resolve a new selection
// without mounting the world. A bad receipt must not become the Pod template.
func TestResolvePackBeforeFirstStart(t *testing.T) {
	t.Parallel()
	c := scenario(t)
	c.Fixtures("flex", false)
	optest.Edit(c, &v1alpha1.MinecraftRuntimeCatalog{Name: "flex"}, func(cat *v1alpha1.MinecraftRuntimeCatalog) {
		cat.Spec.Images = append(cat.Spec.Images, v1alpha1.RuntimeImage{Type: v1alpha1.SoftwareFabric, Version: "1.21.1", Image: optest.PaperImage, DataVersion: 3955, LoaderVersion: "0.20.1"})
		cat.Spec.JavaRuntimes = []v1alpha1.JavaRuntime{{JavaMajor: 21, Image: optest.PaperImage}}
	})
	srv := optest.NewServer("flexible", "flex")
	srv.Spec.Software = v1alpha1.Software{Type: v1alpha1.SoftwareFabric, Version: "1.21.1"}
	srv.Spec.Modpack = &v1alpha1.Modpack{URL: "https://example.org/server.mrpack", Checksum: v1alpha1.Checksum("sha512:" + strings.Repeat("a", 128))}
	c.MustCreate(srv)
	jobs := func() []batchv1.Job {
		t.Helper()
		var list batchv1.JobList
		if err := c.List(t.Context(), &list); err != nil {
			t.Fatal(err)
		}
		return list.Items
	}
	run := func(loader string, version int32) {
		t.Helper()
		c.Settle()
		for _, j := range jobs() {
			if len(j.Status.Conditions) != 0 {
				continue
			}
			pod := j.Spec.Template.Spec
			if !slices.Contains(pod.Containers[0].Args, "--prepare-runtime") || pod.Volumes[0].ConfigMap == nil {
				t.Fatal("missing candidate runtime check")
			}
			c.RunJob(j.Namespace, j.Name, true, agentv1.JobResult{Phase: agentv1.PhaseSucceeded, Runtime: &agentv1.RuntimeSelection{
				Type: "Fabric", Version: "1.21.1", LoaderVersion: loader, JavaMajor: 21, DataVersion: version, InstallSHA256: strings.Repeat("e", 64),
			}})
			c.Settle()
			return
		}
		t.Fatalf("expected a resolution Job, status: %+v", c.Server(srv.Name).Status)
	}
	run("0.18.2", 3955)
	first := c.Server(srv.Name)
	if first.Status.Runtime == nil || first.Status.Runtime.LoaderVersion != "0.18.2" || first.Status.Runtime.InstallSHA256 == "" {
		t.Fatalf("expected pack loader and digest, status %+v", first.Status)
	}
	original := c.StatefulSet(srv.Name)
	cfg, _, err := AppliedConfig(t.Context(), c, first, original)
	if err != nil || cfg == nil || cfg.Runtime.Resolve || cfg.Runtime.InstallSHA256 != first.Status.Runtime.InstallSHA256 {
		t.Fatalf("unverified template: %+v, %v", cfg, err)
	}
	c.StartPod(srv.Name)
	c.Settle()
	optest.Edit(c, srv, func(s *v1alpha1.MinecraftServer) { s.Spec.RestartRequest = "again" })
	c.Settle()
	if len(jobs()) != 1 {
		t.Fatal("rechecked a previously verified restart")
	}
	optest.Edit(c, srv, func(s *v1alpha1.MinecraftServer) {
		s.Spec.Software.LoaderVersion = "0.19.0"
		s.Spec.RestartRequest = "other"
	})
	run("0.20.1", 3955)
	if err := optest.ExpectCondition(c.Server(srv.Name), v1alpha1.ServerConditionUpdatePending, metav1.ConditionTrue, v1alpha1.ServerReasonContentCheckFailed); err != nil {
		t.Fatal(err)
	}
	if c.StatefulSet(srv.Name).Spec.Template.Annotations[AnnotationConfigHash] != original.Spec.Template.Annotations[AnnotationConfigHash] {
		t.Fatal("accepted a different loader from the one requested")
	}
}

// Saving the first world turns the check on without an edit. A class that
// applies platform changes immediately must not restart the server for it.
func TestWorldPolicyStartsAfterTheFirstBoot(t *testing.T) {
	t.Parallel()
	c := scenario(t)
	c.Fixtures("guarded-class", false)
	class := &v1alpha1.MinecraftServerClass{Name: "guarded-class"}
	optest.Edit(c, class, func(k *v1alpha1.MinecraftServerClass) {
		k.Spec.Lifecycle = &v1alpha1.ClassLifecycle{UpdatePolicy: v1alpha1.UpdateImmediate}
	})
	policy := func() runtimev1.WorldPolicy {
		t.Helper()
		a, _, err := AppliedConfig(t.Context(), c, c.Server("guarded"), c.StatefulSet("guarded"))
		if err != nil || a == nil {
			t.Fatalf("applied configuration: %v, %v", a, err)
		}
		return a.Server.WorldPolicy
	}
	srv := c.RunningServer("guarded", "guarded-class", func(s *v1alpha1.MinecraftServer) {
		s.Spec.WorldPolicy = v1alpha1.WorldPolicyRequireExisting
	})
	if got := policy(); got != "" {
		t.Fatalf("saving the first world changed the running template to worldPolicy %q", got)
	}
	if err := optest.ExpectCondition(srv, v1alpha1.ServerConditionUpdatePending, metav1.ConditionFalse, reasonUpToDate); err != nil {
		t.Error(err)
	}
	optest.Edit(c, srv, func(s *v1alpha1.MinecraftServer) { s.Spec.RunStrategy = v1alpha1.RunStopped })
	c.Settle()
	c.StopPodWhenScaledDown("guarded")
	c.Settle()
	optest.Edit(c, srv, func(s *v1alpha1.MinecraftServer) { s.Spec.RunStrategy = v1alpha1.RunAlways })
	c.Settle()
	if got := policy(); got != runtimev1.WorldPolicyRequireExisting {
		t.Fatalf("the next start uses worldPolicy %q", got)
	}
}

// requireBeforeUpdate on a class without backup storage holds the update; the
// server keeps running.
func TestRequiredBackupHoldsTheRunningVersion(t *testing.T) {
	t.Parallel()
	c := scenario(t)
	c.Fixtures("no-storage", false)
	srv := c.RunningServer("protected", "no-storage", func(s *v1alpha1.MinecraftServer) {
		s.Spec.Software.Version = "1.21.1"
		s.Spec.Backups = &v1alpha1.BackupPolicy{RequireBeforeUpdate: true}
	})
	optest.Edit(c, srv, func(s *v1alpha1.MinecraftServer) {
		s.Spec.Software.Version = "1.21.4"
		s.Spec.RestartRequest = "upgrade"
	})
	c.PassCheck(srv)
	st := c.Server(srv.Name)
	if err := optest.ExpectCondition(st, v1alpha1.ServerConditionUpdatePending, metav1.ConditionTrue, v1alpha1.ServerReasonBackupFailed); err != nil {
		t.Fatal(err)
	}
	if st.Status.Phase != v1alpha1.ServerRunning || st.Status.Runtime.Version != "1.21.1" || *c.StatefulSet(srv.Name).Spec.Replicas != 1 {
		t.Fatalf("upgrade lost the running version: %+v", st.Status)
	}
}

func TestPackImportWithdrawal(t *testing.T) {
	t.Parallel()
	for _, change := range []string{"remove", "replace", "withdraw EULA with invalid import"} {
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			c := scenario(t)
			c.Fixtures("zip", false)
			class := &v1alpha1.MinecraftServerClass{Name: "zip"}
			optest.Edit(c, &v1alpha1.MinecraftRuntimeCatalog{Name: "zip"}, func(cat *v1alpha1.MinecraftRuntimeCatalog) {
				cat.Spec.Images = append(cat.Spec.Images, v1alpha1.RuntimeImage{Type: v1alpha1.SoftwareFabric, Version: "1.21.4", Image: optest.PaperImage, DataVersion: 4189, LoaderVersion: "0.16.10"})
			})
			pack := &v1alpha1.Modpack{Format: "ServerZip", File: "pack.zip", Checksum: v1alpha1.Checksum("sha256:" + strings.Repeat("a", 64))}
			eula := change == "withdraw EULA with invalid import"
			if !eula {
				optest.Edit(c, class, func(v *v1alpha1.MinecraftServerClass) { v.Spec.PackImportClaim = "imports-a" })
			}
			srv := c.RunningServer("zip-game", "zip", func(s *v1alpha1.MinecraftServer) {
				s.Spec.Software.Type = v1alpha1.SoftwareFabric
				s.Spec.Software.LoaderVersion = "0.16.10"
				if !eula {
					s.Spec.Modpack = pack
				}
			})
			if eula {
				optest.Edit(c, srv, func(s *v1alpha1.MinecraftServer) { s.Spec.Modpack = pack; s.Spec.EULA.Accepted = false })
			} else {
				optest.Edit(c, class, func(v *v1alpha1.MinecraftServerClass) {
					v.Spec.PackImportClaim = ""
					if change == "replace" {
						v.Spec.PackImportClaim = "imports-b"
					}
				})
			}
			c.Settle()
			if *c.StatefulSet(srv.Name).Spec.Replicas != 0 {
				t.Fatal("old mount or withdrawn EULA left the game running")
			}
			c.StopPodWhenScaledDown(srv.Name)
			c.Settle()
			if *c.StatefulSet(srv.Name).Spec.Replicas != 0 {
				t.Fatal("old template started while blocked or checking")
			}
			if change == "replace" {
				c.PassCheck(srv)
				sts := c.StatefulSet(srv.Name)
				if *sts.Spec.Replicas != 1 || revokedImport(sts.Spec.Template.Spec.Volumes, &v1alpha1.MinecraftServerClass{Spec: v1alpha1.MinecraftServerClassSpec{PackImportClaim: "imports-b"}}) {
					t.Fatal("replacement never started with new claim")
				}
			}
		})
	}
}

func TestRetainedPinDoesNotAuthorizeAnotherClaim(t *testing.T) {
	old := optest.Applied()
	old.Runtime.InstallSHA256 = strings.Repeat("a", 64)
	old.Pod.PackImportClaim = "imports-a"
	next := *old
	if needsContentCheck(old, &next) {
		t.Fatal("unchanged claim needs no new check")
	}
	next.Pod.PackImportClaim = "imports-b"
	if !needsContentCheck(old, &next) {
		t.Fatal("changed claim reused an installation pin")
	}
}

func TestRecoveryCheckDecision(t *testing.T) {
	next := optest.Applied()
	next.Runtime.InstallSHA256 = strings.Repeat("a", 64)
	next.Pod.PackImportClaim = "imports-b"
	obs := &observed{applied: next, pvc: &corev1.PersistentVolumeClaim{Annotations: map[string]string{}}}
	if needsContentCheck(next, next) {
		t.Fatal("fixture needs an unchanged pinned runtime")
	}
	for _, claim := range []string{"imports-a", "imports-b"} {
		obs.pvc.Annotations[workload.AnnotationPreparedSelection] = resolve.PreparedSelection(next.SelectionSHA256(), claim)
		plan := updatePlan{desired: next, same: true}
		prepared, check := plan.contentDecision(obs)
		if prepared != (claim == next.Pod.PackImportClaim) || check == prepared {
			t.Fatalf("claim %s: prepared=%t check=%t", claim, prepared, check)
		}
	}
}

// Ordinary reconciliation uses the cache index, while a restore's final
// check resolves the same default from the live API.
func TestDefaultClassIndexFollowsAnnotationChanges(t *testing.T) {
	c := fakeClient()
	srv := optest.NewServer("world", "")
	check := func(want string) {
		t.Helper()
		cached, problem, err := serverclass.ResolveCached(t.Context(), c, srv)
		if err != nil {
			t.Fatal(err)
		}
		live, liveProblem, err := serverclass.Resolve(t.Context(), c, srv)
		if err != nil || problem != liveProblem || (cached == nil) != (live == nil) || cached != nil && cached.Name != live.Name {
			t.Fatalf("cached and live defaults disagree: %v, %q vs %v, %q (%v)", cached, problem, live, liveProblem, err)
		}
		if want == "" && (cached != nil || problem == "") || want != "" && (cached == nil || cached.Name != want) {
			t.Fatalf("default = %v, %q, want %q", cached, problem, want)
		}
	}
	check("")
	for _, name := range []string{"first", "second"} {
		_, cl := optest.FixtureObjects(name, false)
		cl.Annotations = map[string]string{v1alpha1.AnnotationDefaultClass: "true"}
		if err := c.Create(t.Context(), cl); err != nil {
			t.Fatal(err)
		}
	}
	check("")
	first := &v1alpha1.MinecraftServerClass{Name: "first"}
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(first), first); err != nil {
		t.Fatal(err)
	}
	delete(first.Annotations, v1alpha1.AnnotationDefaultClass)
	if err := c.Update(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	check("second")
}

func TestCatalogEnqueuesEachAffectedServerOnce(t *testing.T) {
	catalog, first := optest.FixtureObjects("paper", false)
	second := first.DeepCopy()
	second.Name = "another"
	c := fakeClient(first, second, optest.NewServer("a", first.Name), optest.NewServer("b", second.Name), optest.NewServer("default", ""), optest.NewServer("unrelated", "other"))
	r := &Reconciler{Client: c}
	check := func(want ...string) {
		t.Helper()
		var names []string
		for _, req := range r.serversOfCatalog(t.Context(), catalog) {
			names = append(names, req.Name)
		}
		slices.Sort(names)
		if !slices.Equal(names, want) {
			t.Fatalf("catalog change queued %v, want %v", names, want)
		}
	}
	check("a", "b")
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(first), first); err != nil {
		t.Fatal(err)
	}
	first.Annotations = map[string]string{v1alpha1.AnnotationDefaultClass: "true"}
	if err := c.Update(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	check("a", "b", "default")
	catalog.Name = "unused"
	if got := r.serversOfCatalog(t.Context(), catalog); len(got) != 0 {
		t.Fatalf("unused catalog queued %v", got)
	}
}

func TestConfigCollectionStaysWithinServerAndComponent(t *testing.T) {
	srv := optest.NewServer("world", "class")
	srv.UID = "current"
	old, err := ConfigMap(srv, optest.Applied(), "old")
	if err != nil {
		t.Fatal(err)
	}
	access, _, err := AccessConfigMap(srv, nil)
	if err != nil {
		t.Fatal(err)
	}
	other := old.DeepCopy()
	other.Name = "other"
	other.Labels[v1alpha1.LabelServerUID] = "previous"
	c := fakeClient(old, access, other)
	r := &Reconciler{Client: c}
	if err := r.collectConfigMaps(t.Context(), srv, "new", "new", nil); err != nil {
		t.Fatal(err)
	}
	var left corev1.ConfigMapList
	if err := c.List(t.Context(), &left); err != nil {
		t.Fatal(err)
	}
	if len(left.Items) != 2 || slices.ContainsFunc(left.Items, func(cm corev1.ConfigMap) bool { return cm.Name == old.Name }) {
		t.Fatal("only the current server's obsolete config should be deleted")
	}
}

func TestFilesPodUseExtendsIdleTimer(t *testing.T) {
	srv := optest.NewServer("files", "class")
	srv.Status.Runtime = &v1alpha1.RuntimeStatus{Image: optest.PaperImage}
	old := workload.FilesPod(srv, "files-data", &corev1.PodSpec{})
	old.ResourceVersion = "1"
	old.Annotations = map[string]string{workload.AnnotationLastUsed: "2026-12-05T12:00:00Z"}
	next := old.DeepCopy()
	next.ResourceVersion = "2"
	next.Annotations[workload.AnnotationLastUsed] = "2026-12-05T12:01:00Z"
	update := event.UpdateEvent{ObjectOld: old, ObjectNew: next}
	if podChanged(update) {
		t.Fatal("extending the idle deadline queued a server reconcile")
	}
	next.DeletionTimestamp = new(metav1.Now())
	if !podChanged(update) {
		t.Fatal("a terminating files Pod still holds the volume")
	}
}

func TestRouteActivityKeepsOnlyTheAppliedRevision(t *testing.T) {
	srv := optest.NewServer("demo", "paper")
	srv.UID = "server"
	_, class := optest.FixtureObjects("paper", false)
	desired := Route(srv, class, []string{"demo.example.com"}, gatewayv1alpha1.ProxyProtocolNone, RouteOptions{State: RouteStarting})
	live := desired.DeepCopy()
	live.UID = "route"
	live.Generation = 1
	live.ResourceVersion = "2"
	live.Status.Activity = &gatewayv1alpha1.RouteActivity{ReportSequence: 5}
	prev := appliedObject{resourceVersion: "1", uid: live.UID, generation: 1}
	if !prev.matches(live, desired) {
		t.Fatal("a status-only heartbeat invalidated the applied route")
	}
	for reason, edit := range map[string]func(*gatewayv1alpha1.MinecraftRoute){
		"replacement":   func(r *gatewayv1alpha1.MinecraftRoute) { r.UID = "new" },
		"spec edit":     func(r *gatewayv1alpha1.MinecraftRoute) { r.Generation++ },
		"removed label": func(r *gatewayv1alpha1.MinecraftRoute) { delete(r.Labels, v1alpha1.LabelServerUID) },
		"owner change":  func(r *gatewayv1alpha1.MinecraftRoute) { r.OwnerReferences = nil },
	} {
		changed := live.DeepCopy()
		edit(changed)
		if prev.matches(changed, desired) {
			t.Errorf("%s did not invalidate the applied route", reason)
		}
	}
}

func TestStoppedTemplateRepairsDrift(t *testing.T) {
	t.Parallel()
	c := scenario(t)
	c.Fixtures("standard", false)
	srv := c.RunningServer("idle", "standard", func(*v1alpha1.MinecraftServer) {})
	optest.Edit(c, srv, func(s *v1alpha1.MinecraftServer) { s.Spec.RunStrategy = v1alpha1.RunStopped })
	c.Settle()
	c.StopPodWhenScaledDown(srv.Name)
	c.Settle()
	sts := c.StatefulSet(srv.Name)
	hash := sts.Spec.Template.Annotations[AnnotationConfigHash]
	cm := &corev1.ConfigMap{Namespace: srv.Namespace, Name: ConfigName(srv, hash)}
	optest.Edit(c, cm, func(o *corev1.ConfigMap) { o.Labels[v1alpha1.LabelServerName] = "wrong" })
	c.Settle()
	c.Read(cm)
	if cm.Labels[v1alpha1.LabelServerName] != srv.Name {
		t.Fatal("config label not repaired while stopped")
	}

	image := sts.Spec.Template.Spec.Containers[0].Image
	optest.Edit(c, sts, func(o *appsv1.StatefulSet) { o.Spec.Template.Spec.Containers[0].Image = "wrong" })
	c.Settle()
	if c.StatefulSet(srv.Name).Spec.Template.Spec.Containers[0].Image != image {
		t.Fatal("template not repaired while stopped")
	}

	optest.Edit(c, srv, func(s *v1alpha1.MinecraftServer) { s.Spec.RestartRequest = "next" })
	c.Settle()
	sts = c.StatefulSet(srv.Name)
	if *sts.Spec.Replicas != 0 || sts.Spec.Template.Annotations[AnnotationRestartRequest] != "next" {
		t.Fatal("stopped server did not record the restart request without starting")
	}
	optest.Edit(c, srv, func(s *v1alpha1.MinecraftServer) {
		s.Spec.Game = &v1alpha1.GameSettings{MOTD: new(v1alpha1.MOTD("Welcome"))}
	})
	c.Settle()
	if c.StatefulSet(srv.Name).Spec.Template.Annotations[AnnotationConfigHash] == hash {
		t.Fatal("stopped server kept the old configuration")
	}
}

// A join can arrive in the same report that confirms the drain, before
// activeSequence reflects any players. Keep the world up for a full timeout.
func TestJoinCancelsIdleDrain(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := scenario(t)
		c.Fixtures("idle-class", false)
		c.RunningServer("idle", "idle-class", func(s *v1alpha1.MinecraftServer) {
			s.Spec.RunStrategy = v1alpha1.RunOnDemand
			s.Spec.IdleTimeout = &metav1.Duration{Duration: time.Hour}
		})
		route := &gatewayv1alpha1.MinecraftRoute{Namespace: "games", Name: "idle"}
		c.Read(route)
		report := func(seq int64) {
			t.Helper()
			route.Status.Activity = &gatewayv1alpha1.RouteActivity{ReportSequence: seq}
			if err := c.Status().Update(t.Context(), route); err != nil {
				t.Fatal(err)
			}
			c.Settle()
			c.Read(route)
		}
		time.Sleep(time.Hour)
		report(1)
		if !route.Spec.Drain || c.Server("idle").Status.Wake == nil {
			t.Fatal("expected an idle drain with a wake baseline")
		}
		route.Status.WakeRequests++
		route.Status.Parents = []gatewayv1alpha1.RouteParentStatus{{
			ParentRef: route.Spec.ParentRefs[0], ControllerName: gatewayv1alpha1.ControllerName,
			Conditions: []metav1.Condition{{Type: gatewayv1alpha1.RouteConditionProgrammed, Status: metav1.ConditionTrue,
				Reason: "Programmed", ObservedGeneration: route.Generation, LastTransitionTime: metav1.Now()}}}}
		// Reconcile once after a controller restart. Settling first could
		// hide a scale to zero followed by a wake.
		if err := c.Status().Update(t.Context(), route); err != nil {
			t.Fatal(err)
		}
		r := scenarioReconciler(c, &events.FakeRecorder{})
		if _, err := r.Reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key("idle")}); err != nil {
			t.Fatal(err)
		}
		c.Read(route)
		sts := c.StatefulSet("idle")
		s := c.Server("idle")
		if route.Spec.Drain || *sts.Spec.Replicas != 1 || sts.Annotations[AnnotationDrainStarted] != "" ||
			s.Status.Phase != v1alpha1.ServerRunning || s.Status.Wake == nil || s.Status.Wake.ObservedRequests != 1 {
			t.Fatalf("join did not keep the world running: drain=%v replicas=%d phase=%s wake=%+v", route.Spec.Drain, *sts.Spec.Replicas, s.Status.Phase, s.Status.Wake)
		}
		c.Settle()
		c.Read(route)
		if route.Spec.Drain {
			t.Fatal("drained again immediately after the join")
		}
		time.Sleep(59 * time.Minute)
		report(2)
		if route.Spec.Drain {
			t.Fatal("drained again before a full idle timeout")
		}
		time.Sleep(time.Minute)
		report(3)
		if !route.Spec.Drain {
			t.Fatal("idle sleep did not resume")
		}
	})
}
