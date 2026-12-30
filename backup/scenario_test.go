package backup

import (
	"bytes"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	agentv1 "github.com/qumine/operator/api/agent/v1"
	gatewayv1alpha1 "github.com/qumine/operator/api/gateway/v1alpha1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/optest"
	"github.com/qumine/operator/resolve"
	"github.com/qumine/operator/server"
	"github.com/qumine/operator/workload"
)

// world is a cluster with the server and backup controllers, the bucket
// they back up to and the servers' agents.
type world struct {
	*optest.Cluster
	store  *optest.MemoryStore
	agents *optest.Agents
}

func scenario(t *testing.T) *world {
	c := optest.NewCluster(t, indexes)
	w := &world{Cluster: c, store: optest.NewMemoryStore()}
	w.agents = optest.NewAgents(w.store)
	c.Run(&v1alpha1.MinecraftServerList{}, &server.Reconciler{Client: c, APIReader: c, OperatorNamespace: optest.OperatorNamespace,
		Agents: optest.Keyring, AgentClient: w.agents, Events: &events.FakeRecorder{}, Network: optest.Network})
	c.Run(&v1alpha1.MinecraftBackupList{}, backupReconciler(c, w.store, w.agents))
	return w
}

// A nil payload means the agent already supplied the archive. Otherwise
// simulate the capture Job before running verification.
func (w *world) completeObjectStoreBackup(t *testing.T, k types.NamespacedName, data []byte) {
	t.Helper()
	w.Settle()
	b := w.Backup(k)
	if b.Status.Phase != v1alpha1.OperationRunning || b.Annotations[AnnotationUploadID] == "" {
		t.Fatalf("the backup does not run: phase %q: %+v", b.Status.Phase, b.Status.Conditions)
	}
	viaAgent := data == nil
	if viaAgent {
		data = optest.AgentArchive
	} else {
		if err := w.store.PutPart(b.Annotations[AnnotationUploadID], 1, data); err != nil {
			t.Fatal(err)
		}
		w.RunJob(b.Namespace, CaptureJobName(b), true, agentv1.JobResult{Phase: agentv1.PhaseSucceeded, Backup: new(optest.Captured(string(b.UID), data))})
		w.Settle()
	}
	sum := sha256.Sum256(data)
	tag := md5.Sum(data)
	w.RunJob(optest.OperatorNamespace, verifyJobName(b), true, VerifyResult{
		SizeBytes: int64(len(data)), SHA256: hex.EncodeToString(sum[:]), ETag: hex.EncodeToString(tag[:])})
	w.Settle()
	if b = w.Backup(k); b.Status.Phase != v1alpha1.OperationCompleted {
		t.Fatalf("the backup does not complete: phase %q: %+v", b.Status.Phase, b.Status.Conditions)
	}
	// Its Pod would keep the volume in use (and a replaced volume from
	// being deleted) until the Job's TTL.
	if !viaAgent && !w.Gone(types.NamespacedName{Namespace: b.Namespace, Name: CaptureJobName(b)}, &batchv1.Job{}) {
		t.Fatal("the capture Job still exists")
	}
}

func (w *world) reportActivity(t *testing.T, f func(*gatewayv1alpha1.MinecraftRouteStatus, int64)) {
	t.Helper()
	var route gatewayv1alpha1.MinecraftRoute
	if err := w.Get(t.Context(), optest.Key("ondemand"), &route); err != nil {
		t.Fatal(err)
	}
	f(&route.Status, route.Generation)
	if err := w.Status().Update(t.Context(), &route); err != nil {
		t.Fatalf("reporting route status: %v", err)
	}
}

func TestOnDemandSleepAndWake(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		w := scenario(t)
		w.Fixtures("ondemand-class", true)
		srv := w.RunningServer("ondemand", "ondemand-class", func(s *v1alpha1.MinecraftServer) {
			s.Spec.RunStrategy = v1alpha1.RunOnDemand
			s.Spec.IdleTimeout = &metav1.Duration{Duration: 5 * time.Minute}
		})
		route := &gatewayv1alpha1.MinecraftRoute{Namespace: "games", Name: "ondemand"}
		w.Read(route)
		if route.Spec.ActivityReportInterval == nil || route.Spec.Drain {
			t.Fatalf("the route does not ask for activity reports: %+v", route.Spec)
		}
		accepted := metav1.Condition{Type: "Accepted", Status: metav1.ConditionTrue, Reason: "Accepted", LastTransitionTime: metav1.Now()}
		parent := gwapiv1.RouteParentStatus{ParentRef: route.Spec.ParentRefs[0], ControllerName: gatewayv1alpha1.ControllerName,
			Conditions: []metav1.Condition{accepted}}
		w.reportActivity(t, func(s *gatewayv1alpha1.MinecraftRouteStatus, _ int64) {
			s.WakeRequests = 3
			s.Activity = &gatewayv1alpha1.RouteActivity{ReportSequence: 1}
			s.Parents = []gatewayv1alpha1.RouteParentStatus{{RouteParentStatus: parent}}
		})
		w.Settle()

		// Idle for longer than the timeout while the gateway keeps reporting.
		for i := int64(2); i < 6; i++ {
			time.Sleep(100 * time.Second)
			w.reportActivity(t, func(s *gatewayv1alpha1.MinecraftRouteStatus, _ int64) { s.Activity.ReportSequence = i })
			w.Settle()
		}
		w.Read(route)
		if !route.Spec.Drain || !route.Spec.Unavailable.WakeOnJoin {
			t.Fatalf("the route does not drain for sleep: %+v", route.Spec)
		}
		if wake := w.Server("ondemand").Status.Wake; wake == nil || wake.ObservedRequests != 3 {
			t.Fatalf("the wake baseline must be persisted before the drain: %+v", wake)
		}
		// The gateway acknowledges the drained generation.
		w.reportActivity(t, func(s *gatewayv1alpha1.MinecraftRouteStatus, gen int64) {
			p := parent
			p.Conditions = []metav1.Condition{accepted, {Type: gatewayv1alpha1.RouteConditionProgrammed, Status: metav1.ConditionTrue,
				Reason: "Programmed", ObservedGeneration: gen, LastTransitionTime: metav1.Now()}}
			s.Parents = []gatewayv1alpha1.RouteParentStatus{{RouteParentStatus: p}}
		})
		w.Settle()
		w.StopPodWhenScaledDown("ondemand")
		w.Settle()
		if s := w.Server("ondemand"); s.Status.Phase != v1alpha1.ServerSleeping {
			t.Fatalf("phase %s, want Sleeping", s.Status.Phase)
		}

		// A backup of the sleeping server is captured by a Job on its volume. A
		// join waits for it instead of starting the server next to the Job.
		b := &v1alpha1.MinecraftBackup{Name: "ondemand-asleep", Namespace: "games",
			Spec: v1alpha1.MinecraftBackupSpec{ServerName: "ondemand", ServerUID: v1alpha1.UID(srv.UID)}}
		w.MustCreate(b)
		w.Settle()
		if b := w.Backup(optest.Key(b.Name)); b.Status.Phase != v1alpha1.OperationRunning || b.Status.CapturedBy != v1alpha1.BackupCapturedByOperator {
			t.Fatalf("a Job does not capture the sleeping server: %+v", b.Status)
		}
		checkHold := func(status metav1.ConditionStatus, reason string) {
			t.Helper()
			if err := optest.ExpectCondition(w.Server("ondemand"), v1alpha1.ServerConditionVolumeHeld, status, reason); err != nil {
				t.Fatal(err)
			}
		}
		checkHold(metav1.ConditionTrue, v1alpha1.ServerReasonBackup)
		if s := w.Server("ondemand"); s.Status.Phase != v1alpha1.ServerSleeping {
			t.Fatalf("backup changed Sleeping to %s", s.Status.Phase)
		}
		w.reportActivity(t, func(s *gatewayv1alpha1.MinecraftRouteStatus, _ int64) { s.WakeRequests = 4 })
		w.Settle()
		if wake := w.Server("ondemand").Status.Wake; wake == nil || wake.ObservedRequests != 4 {
			t.Fatalf("the wake is not recorded: %+v", wake)
		}
		if sts := w.StatefulSet("ondemand"); *sts.Spec.Replicas != 0 {
			t.Fatal("the server must stay stopped while the Job captures its volume")
		}
		checkProvisioning := func(wait string) {
			t.Helper()
			s := w.Server("ondemand")
			progress := optest.Condition(s, v1alpha1.ServerConditionProgressing)
			if s.Status.Phase != v1alpha1.ServerProvisioning || progress.Status != metav1.ConditionTrue ||
				progress.Reason != "Provisioning" || !strings.Contains(progress.Message, wait) {
				t.Fatalf("wake waiting for %s: phase %s, Progressing %+v", wait, s.Status.Phase, progress)
			}
		}
		checkProvisioning("backup")
		checkHold(metav1.ConditionTrue, v1alpha1.ServerReasonBackup)
		// A files Pod started next to the Job is removed, and still mounts the
		// volume while it terminates (its finalizer stands in for kubelet).
		if !w.Exists(optest.Key(CaptureJobName(w.Backup(optest.Key(b.Name)))), &batchv1.Job{}) {
			t.Fatal("the capture Job does not exist")
		}
		files := workload.FilesPod(w.Server("ondemand"), "ondemand-data", &corev1.PodSpec{})
		files.Finalizers = []string{"test.qumine.io/unmount"}
		w.MustCreate(files)
		w.Settle()
		if w.Read(files); files.DeletionTimestamp == nil {
			t.Fatal("the files Pod is not deleted")
		}
		w.completeObjectStoreBackup(t, optest.Key(b.Name), []byte("sleeping world"))

		// The wake waits for the files Pod to be gone.
		if last := w.Server("ondemand").Status.LastBackup; last == nil || string(last.Name) != b.Name {
			t.Fatalf("the server did not see the completed backup: lastBackup = %+v", last)
		}
		if sts := w.StatefulSet("ondemand"); *sts.Spec.Replicas != 0 {
			t.Fatal("the server must not start while the files Pod terminates")
		}
		checkProvisioning("file manager")
		checkHold(metav1.ConditionTrue, v1alpha1.ServerReasonFileManager)
		optest.Edit(w.Cluster, files, func(p *corev1.Pod) { p.Finalizers = nil })

		// Once the capture finished and the files Pod is gone, the join wakes
		// it.
		w.Settle()
		if sts := w.StatefulSet("ondemand"); *sts.Spec.Replicas != 1 || sts.Annotations[server.AnnotationSleeping] != "" {
			t.Errorf("replicas %d, sleeping %q; want the server woken", *sts.Spec.Replicas, sts.Annotations[server.AnnotationSleeping])
		}
		if wake := w.Server("ondemand").Status.Wake; wake == nil || wake.ObservedRequests != 4 {
			t.Errorf("the baseline must move after waking: %+v", wake)
		}
		checkProvisioning("Pod to be created")
		checkHold(metav1.ConditionFalse, v1alpha1.ServerReasonReleased)
	})
}

// gate is the BeforeUpdate backup of srv's update, in phase when phase is
// set.
func (w *world) gate(t *testing.T, srv *v1alpha1.MinecraftServer, phase v1alpha1.OperationPhase) *v1alpha1.MinecraftBackup {
	t.Helper()
	var list v1alpha1.MinecraftBackupList
	if err := w.List(t.Context(), &list, client.InNamespace("games"), client.MatchingLabels{v1alpha1.LabelServerUID: string(srv.UID)}); err != nil {
		t.Fatal(err)
	}
	for _, b := range list.Items {
		if b.Spec.Trigger == v1alpha1.BackupBeforeUpdate && (phase == "" || b.Status.Phase == phase) {
			return &b
		}
	}
	t.Fatalf("the update does not wait for its backup: no BeforeUpdate backup %s among %d", phase, len(list.Items))
	return nil
}

// A BeforeUpdate backup that has not started is cancelled when its update
// is reverted (or replaced): it would wait at the head of the server's
// queue for a stop that no longer comes, holding every later backup.
func TestRevertedUpdateCancelsItsBackup(t *testing.T) {
	t.Parallel()
	w := scenario(t)
	w.Fixtures("reverted", true)
	srv := w.RunningServer("revert", "reverted", func(s *v1alpha1.MinecraftServer) { s.Spec.Software.Version = "1.21.1" })
	// A newer world format waits for a backup of the stopped volume, which
	// waits for the Pod to go.
	optest.Edit(w.Cluster, srv, func(s *v1alpha1.MinecraftServer) { s.Spec.Software.Version, s.Spec.RestartRequest = "1.21.4", "r1" })
	w.PassCheck(srv)
	gate := w.gate(t, srv, v1alpha1.OperationPending)
	optest.Edit(w.Cluster, srv, func(s *v1alpha1.MinecraftServer) { s.Spec.Software.Version = "1.21.1" })
	w.Settle()
	if !w.Gone(client.ObjectKeyFromObject(gate), gate) {
		t.Errorf("the superseded backup is not cancelled: backup %s is %s", gate.Name, gate.Status.Phase)
	}
}

// A failed backup before an update keeps that update back, and the server
// starts the template it keeps, unless that cannot open the world on its
// volume (a restore brought back a newer world) or its configuration is
// missing or was edited. Then it stays stopped and says why.
func TestFailedUpdateBackupNeverStartsAnOlderRuntime(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		update func(t *testing.T, w *world, srv *v1alpha1.MinecraftServer)
		why    string
	}{
		{name: "a restored newer world", why: "4000", update: func(_ *testing.T, w *world, srv *v1alpha1.MinecraftServer) {
			optest.Edit(w.Cluster, &corev1.PersistentVolumeClaim{Namespace: "games", Name: srv.Name + "-data"},
				func(p *corev1.PersistentVolumeClaim) { p.Annotations[workload.AnnotationWorldDataVersion] = "4000" })
			optest.Edit(w.Cluster, srv, func(s *v1alpha1.MinecraftServer) { s.Spec.Software.Version, s.Spec.RestartRequest = "1.21.4", "r1" })
			w.PassCheck(srv)
		}},
		{name: "a deleted configuration", why: "missing", update: func(t *testing.T, w *world, srv *v1alpha1.MinecraftServer) {
			// The update waits for the next start; without its ConfigMap,
			// the template is rewritten now.
			optest.Edit(w.Cluster, srv, func(s *v1alpha1.MinecraftServer) { s.Spec.Software.Version = "1.21.4" })
			w.PassCheck(srv)
			if err := optest.ExpectCondition(w.Server(srv.Name), v1alpha1.ServerConditionUpdatePending, metav1.ConditionTrue, v1alpha1.ServerReasonSpecChanged); err != nil {
				t.Fatalf("the update does not wait for the next start: %v", err)
			}
			sts := w.StatefulSet(srv.Name)
			w.MustDelete(&corev1.ConfigMap{Namespace: "games",
				Name: server.ConfigName(srv, sts.Spec.Template.Annotations[server.AnnotationConfigHash])})
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			w := scenario(t)
			w.Fixtures("kept-back", true)
			srv := w.RunningServer("kept-back", "kept-back", func(s *v1alpha1.MinecraftServer) { s.Spec.Software.Version = "1.21.1" })
			tt.update(t, w, srv)
			w.Settle()
			gate := w.gate(t, srv, "")
			w.StopPodWhenScaledDown("kept-back")
			w.Settle()
			w.RunJob("games", CaptureJobName(gate), false, agentv1.JobResult{Phase: agentv1.PhaseFailed, Message: "the bucket is unreachable"})
			w.Settle()
			if err := optest.ExpectCondition(w.Server("kept-back"), v1alpha1.ServerConditionUpdatePending, metav1.ConditionTrue, v1alpha1.ServerReasonBackupFailed); err != nil {
				t.Fatalf("the server does not keep the update back: %v", err)
			}
			if sts := w.StatefulSet("kept-back"); *sts.Spec.Replicas != 0 {
				t.Errorf("replicas = %d: the server starts a template it cannot trust", *sts.Spec.Replicas)
			}
			if c := optest.Condition(w.Server("kept-back"), v1alpha1.ServerConditionReady); !strings.Contains(c.Message, tt.why) {
				t.Errorf("Ready = %s/%s, which does not say why the server stays stopped", c.Reason, c.Message)
			}
			// It stays stopped until someone acts, so joins are not held for
			// a start that never comes.
			route := &gatewayv1alpha1.MinecraftRoute{Namespace: "games", Name: "kept-back"}
			w.Read(route)
			if !route.Spec.Drain || route.Spec.Unavailable.MOTD != "Server failed to start" || route.Spec.Unavailable.HoldTimeout != nil {
				t.Errorf("route drain %v, motd %q, hold %v; want it stopped", route.Spec.Drain, route.Spec.Unavailable.MOTD, route.Spec.Unavailable.HoldTimeout)
			}
		})
	}
}

// Namespace editors can write a backup's metadata. Annotations that name
// another key, and an upload ID the operator did not start, must never
// steer the location's credentials to that key: not when the backup is
// deleted, and not when it is published.
func TestBackupIgnoresForgedStorageAnnotations(t *testing.T) {
	t.Parallel()
	w := scenario(t)
	w.Fixtures("forged-class", true)
	srv := w.RunningServer("forged", "forged-class", nil)
	victim := "exports/forged/world.zip"
	w.store.Put(victim, []byte("another tenant's world"), "")
	forged := func(suffix string) *v1alpha1.MinecraftBackup {
		b := &v1alpha1.MinecraftBackup{
			Name: "forged" + suffix, Namespace: "games",
			Annotations: map[string]string{"qumine.io/staging-key": victim, AnnotationUploadID: "forged"},
			Spec:        v1alpha1.MinecraftBackupSpec{ServerName: "forged", ServerUID: v1alpha1.UID(srv.UID)},
		}
		w.MustCreate(b)
		return b
	}
	deleted := func(b *v1alpha1.MinecraftBackup) {
		t.Helper()
		w.MustDelete(b)
		w.Settle()
		if w.Exists(optest.Key(b.Name), b) {
			t.Fatal("the backup is not deleted")
		}
	}

	cancelled := forged("-cancelled")
	w.Settle()
	if b := w.Backup(optest.Key(cancelled.Name)); b.Status.Phase != v1alpha1.OperationRunning {
		t.Fatalf("the backup does not run: phase %q", b.Status.Phase)
	}
	deleted(cancelled)
	if w.store.Used(victim) {
		t.Fatalf("deleting a backup used the forged key %s", victim)
	}

	published := forged("-published")
	w.completeObjectStoreBackup(t, optest.Key(published.Name), nil)
	published = w.Backup(optest.Key(published.Name))
	r, err := w.store.Open(t.Context(), published.Status.ObjectStore.Key)
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := io.ReadAll(r); !bytes.Equal(data, optest.AgentArchive) {
		t.Errorf("the archive holds %q, not what the agent uploaded", data)
	}
	deleted(published)
	if w.store.Used(victim) {
		t.Errorf("publishing a backup used the forged key %s", victim)
	}
}

func TestBackupPinsServerAndFailure(t *testing.T) {
	t.Parallel()
	w := scenario(t)
	w.Fixtures("pin-class", true)
	srv := w.RunningServer("pin", "pin-class", nil)

	// A backup that names only its server is pinned to the server's UID.
	w.MustCreate(&v1alpha1.MinecraftBackup{Name: "pin-a", Namespace: "games",
		Spec: v1alpha1.MinecraftBackupSpec{ServerName: "pin"}})
	w.Settle()
	if b := w.Backup(optest.Key("pin-a")); b.Spec.ServerUID != v1alpha1.UID(srv.UID) {
		t.Fatalf("the backup is not pinned to the server: serverUID = %q", b.Spec.ServerUID)
	}
	w.completeObjectStoreBackup(t, optest.Key("pin-a"), nil)

	w.MustCreate(&v1alpha1.MinecraftBackup{Name: "pin-other", Namespace: "games",
		Spec: v1alpha1.MinecraftBackupSpec{ServerName: "pin", ServerUID: "00000000-0000-4000-8000-000000000000"}})
	w.Settle()
	b := w.Backup(optest.Key("pin-other"))
	if c := meta.FindStatusCondition(b.Status.Conditions, v1alpha1.BackupConditionSucceeded); c == nil || c.Reason != v1alpha1.BackupReasonServerUIDMismatch {
		t.Fatalf("a backup pinned to another server does not fail: status = %+v", b.Status)
	}
	if b.Status.ExpirationTime == nil {
		t.Fatal("failed backups must expire")
	}
}

func TestFoliaBackupWaitsForTheStoppedVolume(t *testing.T) {
	t.Parallel()
	w := scenario(t)
	w.Fixtures("folia-class", true)
	srv := w.RunningServer("folia", "folia-class", func(s *v1alpha1.MinecraftServer) {
		s.Spec.Software = v1alpha1.Software{Type: v1alpha1.SoftwareFolia, Version: "1.21.4"}
	})
	b := &v1alpha1.MinecraftBackup{Name: "folia-manual", Namespace: "games",
		Spec: v1alpha1.MinecraftBackupSpec{ServerName: "folia", ServerUID: v1alpha1.UID(srv.UID)}}
	w.MustCreate(b)
	w.Settle()
	pending := func(why string) {
		t.Helper()
		b := w.Backup(optest.Key(b.Name))
		c := meta.FindStatusCondition(b.Status.Conditions, v1alpha1.BackupConditionSucceeded)
		if b.Status.Phase != v1alpha1.OperationPending || c == nil || !strings.Contains(c.Message, why) {
			t.Fatalf("the backup does not wait (%s): status = %+v", why, b.Status)
		}
	}
	pending("Folia")

	// A plain restart deletes the Pod while the StatefulSet keeps its
	// replica: a Job must not capture the volume the new Pod starts on.
	w.MustDelete(&corev1.Pod{Namespace: "games", Name: "folia-0"}, client.GracePeriodSeconds(0))
	w.Settle()
	pending("start or stop")

	optest.Edit(w.Cluster, &v1alpha1.MinecraftServer{Name: "folia", Namespace: "games"}, func(s *v1alpha1.MinecraftServer) {
		s.Spec.RunStrategy = v1alpha1.RunStopped
	})
	w.Settle()
	w.StopPodWhenScaledDown("folia")
	w.Settle()
	if b := w.Backup(optest.Key(b.Name)); b.Status.Phase != v1alpha1.OperationRunning || b.Status.CapturedBy != v1alpha1.BackupCapturedByOperator ||
		!w.Exists(optest.Key(CaptureJobName(b)), &batchv1.Job{}) {
		t.Fatalf("no Job captures the stopped volume: status = %+v", b.Status)
	}
	// A server Pod that appears anyway shares the volume with the Job, so
	// the archive cannot be trusted.
	w.StartPod("folia")
	w.Settle()
	b = w.Backup(optest.Key(b.Name))
	if c := meta.FindStatusCondition(b.Status.Conditions, v1alpha1.BackupConditionSucceeded); b.Status.Phase != v1alpha1.OperationFailed ||
		c == nil || c.Reason != v1alpha1.BackupReasonUploadFailed {
		t.Errorf("the backup does not fail: status = %+v", b.Status)
	}
}

// A change confined to addons can remove blocks too. Its rollback point
// must be the last ready content, even when the game version is unchanged.
func TestAddonUpdateCapturesLastReadySelection(t *testing.T) {
	t.Parallel()
	w := scenario(t)
	w.Fixtures("plugins", true)
	srv := w.RunningServer("plugins", "plugins", func(s *v1alpha1.MinecraftServer) { s.Spec.RunStrategy = v1alpha1.RunOnDemand })
	original := resolve.RequestedContentSHA256(&srv.Spec)
	optest.Edit(w.Cluster, srv, func(s *v1alpha1.MinecraftServer) {
		s.Spec.Addons = []v1alpha1.Addon{{Kind: "Plugin", Name: "sample", URL: "https://example.org/sample.jar", Checksum: v1alpha1.Checksum("sha256:" + strings.Repeat("a", 64))}}
		s.Spec.RestartRequest = "plugins"
	})
	w.Settle()
	if *w.StatefulSet(srv.Name).Spec.Replicas != 1 {
		t.Fatal("preflight interrupted the game")
	}
	w.PassCheck(srv)
	gate := w.gate(t, srv, v1alpha1.OperationPending)
	w.StopPodWhenScaledDown(srv.Name)
	k := client.ObjectKeyFromObject(gate)
	w.completeObjectStoreBackup(t, k, []byte("world"))
	w.Settle()
	saved := w.Backup(k)
	if saved.Status.ContentSHA256 != original || saved.Status.Runtime == nil || saved.Status.Runtime.Version != "1.21.4" {
		t.Fatalf("wrong version saved: %+v", saved.Status)
	}
	point := w.Server(srv.Name).Status.Upgrade
	if point == nil || string(point.Backup.UID) != string(saved.UID) || point.TargetHash != resolve.SelectionSHA256(resolve.RequestedContentSHA256(&w.Server(srv.Name).Spec), *w.Server(srv.Name).Status.Runtime) {
		t.Fatalf("the replacement has no matching rollback: %+v", point)
	}
	pod := w.StartPod(srv.Name)
	pod.Status.Conditions[0].Status = corev1.ConditionFalse
	cs := &pod.Status.ContainerStatuses[0]
	cs.Ready = false
	cs.RestartCount = 3
	cs.State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}
	cs.LastTerminationState.Terminated = &corev1.ContainerStateTerminated{ExitCode: 0, Reason: "Completed", FinishedAt: metav1.Now()}
	if err := w.Status().Update(t.Context(), pod); err != nil {
		t.Fatal(err)
	}
	w.Settle()
	if failed := w.Server(srv.Name); failed.Status.Phase != v1alpha1.ServerFailed || failed.Status.Upgrade == nil || w.StatefulSet(srv.Name).Annotations[server.AnnotationSleeping] == "true" {
		t.Fatalf("zero exit before readiness hid the rollback: %+v", failed.Status)
	}
	// Correcting the update captures the world the broken plugin already
	// touched. The rollback point stays with the version that worked.
	optest.Edit(w.Cluster, srv, func(s *v1alpha1.MinecraftServer) {
		s.Spec.Addons[0].Checksum = v1alpha1.Checksum("sha256:" + strings.Repeat("b", 64))
		s.Spec.RestartRequest = "corrected"
	})
	w.PassCheck(srv)
	attempted := w.gate(t, srv, v1alpha1.OperationPending)
	w.StopPodWhenScaledDown(srv.Name)
	w.completeObjectStoreBackup(t, client.ObjectKeyFromObject(attempted), []byte("touched"))
	w.Settle()
	if b := w.Backup(client.ObjectKeyFromObject(attempted)); b.UID == saved.UID || !b.Status.Unready {
		t.Fatalf("the capture of a broken update is not marked: %+v", b.Status)
	}
	if next := w.Server(srv.Name).Status.Upgrade; next == nil || next.Backup.UID != point.Backup.UID || next.TargetHash == point.TargetHash {
		t.Fatalf("the corrected update lost the last working version: %+v, want backup %s", next, point.Backup.Name)
	}
	w.StartPod(srv.Name)
	w.Settle()
	if w.Server(srv.Name).Status.Upgrade != nil {
		t.Fatal("an established server must not suggest an old rollback after a later crash")
	}
}
