package restore

import (
	"context"
	"encoding/json"
	"maps"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentv1 "github.com/qumine/operator/api/agent/v1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
	runtimev1 "github.com/qumine/operator/api/runtime/v1"

	"github.com/qumine/operator/backup"
	"github.com/qumine/operator/optest"
	"github.com/qumine/operator/queue"
	"github.com/qumine/operator/resolve"
	"github.com/qumine/operator/server"
	"github.com/qumine/operator/workload"
)

// scenario is a cluster with the server, backup and restore controllers.
func scenario(t *testing.T) *optest.Cluster {
	c := optest.NewCluster(t, indexes)
	mem := optest.NewMemoryStore()
	agents := optest.NewAgents(mem)
	c.Run(&v1alpha1.MinecraftServerList{}, &server.Reconciler{Client: c, APIReader: c, OperatorNamespace: optest.OperatorNamespace,
		Agents: optest.Keyring, AgentClient: agents, Events: &events.FakeRecorder{}, Network: optest.Network})
	c.Run(&v1alpha1.MinecraftBackupList{}, backupReconciler(c, mem, agents))
	c.Run(&v1alpha1.MinecraftRestoreList{}, &Reconciler{Client: c, APIReader: c,
		Stores: func(context.Context, *v1alpha1.MinecraftBackupLocation) (Presigner, error) { return mem, nil }})
	return c
}

// archive is a restore of name from an archive, without a safety backup.
func archive(name, serverName string) *v1alpha1.MinecraftRestore {
	return &v1alpha1.MinecraftRestore{Name: name, Namespace: "games",
		Spec: v1alpha1.MinecraftRestoreSpec{ServerName: v1alpha1.ServerName(serverName), SafetyBackup: new(false),
			Source: v1alpha1.DataSource{Archive: &v1alpha1.ArchiveSource{URL: "https://example.com/world.tar.zst",
				Checksum: v1alpha1.Checksum("sha256:" + strings.Repeat("b", 64))}}}}
}

// A server that cannot be rendered yet (its EULA is not accepted) is held
// for a restore like any other: the restore works only under the hold.
func TestBlockedServerIsHeldForARestore(t *testing.T) {
	t.Parallel()
	c := scenario(t)
	c.Fixtures("seeding-class", false)
	srv := optest.NewServer("seeding", "seeding-class")
	srv.Spec.EULA.Accepted = false
	c.MustCreate(srv)
	rs := archive("seeding-seed", "seeding")
	c.MustCreate(rs)
	c.Settle()
	c.Read(rs)
	np := &networkingv1.NetworkPolicy{}
	if !c.Exists(optest.Key("seeding-jobs"), np) || np.Annotations[queue.AnnotationRestoreHold] != string(rs.UID) {
		t.Fatalf("the restore does not run under the hold: Jobs' NetworkPolicy %v", np.Annotations)
	}
	if !c.Exists(optest.Key(JobName(rs)), &batchv1.Job{}) {
		t.Fatal("the restore Job does not run under the hold")
	}
}

// The restore Job of a server that never started provisions its volume, which
// can bind the world to a node, so it runs where the server will: Bedrock
// needs amd64, on the nodes the class selects.
func TestFirstRestoreRunsWhereBedrockCan(t *testing.T) {
	t.Parallel()
	c := scenario(t)
	c.Fixtures("bedrock", false)
	optest.Edit(c, &v1alpha1.MinecraftServerClass{Name: "bedrock"}, func(cl *v1alpha1.MinecraftServerClass) {
		cl.Spec.Placement = &v1alpha1.Placement{NodeSelector: map[string]string{"pool": "games"}}
	})
	srv := optest.NewServer("bedrock", "bedrock")
	srv.Spec.Software = v1alpha1.Software{Type: v1alpha1.SoftwareBedrock, Version: "1.26.51.1"}
	srv.Spec.EULA.Accepted = false
	c.MustCreate(srv)
	rs := archive("bedrock-seed", "bedrock")
	c.MustCreate(rs)
	c.Settle()
	c.Read(rs)
	job := &batchv1.Job{}
	if !c.Exists(optest.Key(JobName(rs)), job) {
		t.Fatal("the restore Job does not exist")
	}
	want := map[string]string{"pool": "games", corev1.LabelArchStable: "amd64"}
	if got := job.Spec.Template.Spec.NodeSelector; !maps.Equal(got, want) {
		t.Errorf("the restore Job runs on nodes %v, want %v", got, want)
	}
}

// A restore switches the stopped server to the restored volume and deletes
// the one it replaced. When the backup before the update the server waits
// for then fails, the server starts the template it keeps, which must
// mount the restored volume, not the replaced one.
func TestKeptTemplateMountsTheRestoredVolume(t *testing.T) {
	t.Parallel()
	c := scenario(t)
	c.Fixtures("kept", true)
	srv := c.RunningServer("kept", "kept", func(s *v1alpha1.MinecraftServer) { s.Spec.Software.Version = "1.21.1" })
	// The update waits for the server's next start.
	optest.Edit(c, srv, func(s *v1alpha1.MinecraftServer) { s.Spec.Software.Version = "1.21.4" })
	c.PassCheck(srv)
	rs := archive("kept-archive", "kept")
	rs.Spec.ServerUID = v1alpha1.UID(srv.UID)
	c.MustCreate(rs)
	c.Settle()
	c.StopPodWhenScaledDown("kept")
	c.Settle()
	c.RunJob("games", JobName(rs), true, agentv1.JobResult{Phase: agentv1.PhaseSucceeded,
		Restore: &agentv1.RestoreResult{World: agentv1.WorldInfo{SoftwareType: "Paper", DataVersion: 3955}}})
	c.Settle()
	var list v1alpha1.MinecraftBackupList
	if err := c.List(t.Context(), &list, client.InNamespace("games"), client.MatchingLabels{v1alpha1.LabelServerUID: string(srv.UID)}); err != nil {
		t.Fatal(err)
	}
	var gate *v1alpha1.MinecraftBackup
	for i, b := range list.Items {
		if b.Spec.Trigger == v1alpha1.BackupBeforeUpdate {
			gate = &list.Items[i]
		}
	}
	if gate == nil {
		t.Fatalf("the update does not wait for its backup: no BeforeUpdate backup among %d", len(list.Items))
	}
	c.RunJob("games", backup.CaptureJobName(gate), false, agentv1.JobResult{Phase: agentv1.PhaseFailed, Message: "the bucket is unreachable"})
	c.Settle()
	sts := c.StatefulSet("kept")
	if *sts.Spec.Replicas != 1 {
		t.Fatalf("the server does not start the template it keeps: replicas = %d", *sts.Spec.Replicas)
	}
	restored := "kept-data-" + string(rs.UID)[:8]
	if active, mounted := sts.Annotations[workload.AnnotationVolume], workload.TemplateClaim(sts); active != restored || mounted != restored {
		t.Errorf("active volume %q, the started template mounts %q; want %q", active, mounted, restored)
	}
	if img := sts.Spec.Template.Spec.Containers[0].Image; img != optest.OlderPaper {
		t.Errorf("the started template runs %s, not the kept Paper 1.21.1", img)
	}
}

// A MinecraftRestore of another server under the bootstrap restore's name
// (a server recreated while its predecessor's terminates, or one a user
// created) is never taken for this server's: the bootstrap waits while it
// terminates and fails with a clear message while it lives.
func TestBootstrapRestoreOfAnotherServer(t *testing.T) {
	t.Parallel()
	c := scenario(t)
	c.Fixtures("reborn", false)
	foreign := &v1alpha1.MinecraftRestore{
		Name: "reborn-bootstrap", Namespace: "games", Finalizers: []string{"test.qumine.io/hold"},
		Spec: v1alpha1.MinecraftRestoreSpec{ServerName: "reborn", ServerUID: "00000000-0000-4000-8000-000000000000",
			Source: v1alpha1.DataSource{Backup: &v1alpha1.LocalBackupReference{Name: "world", UID: "44444444-5555-4666-8777-888888888888"}}},
	}
	c.MustCreate(foreign)
	c.Settle()
	if c.Read(foreign); foreign.Status.Phase != v1alpha1.OperationFailed {
		t.Fatalf("the other server's restore does not fail: phase %q", foreign.Status.Phase)
	}
	srv := optest.NewServer("reborn", "reborn")
	srv.Spec.Bootstrap = &v1alpha1.DataSource{Backup: &v1alpha1.LocalBackupReference{Name: "world", UID: "44444444-5555-4666-8777-888888888888"}}
	c.MustCreate(srv)
	bootstrap := func(reason string) {
		t.Helper()
		c.Settle()
		cond := optest.Condition(c.Server("reborn"), v1alpha1.ServerConditionDataInitialized)
		if cond.Reason != reason || !strings.Contains(cond.Message, "another server") {
			t.Fatalf("DataInitialized = %s: %s, want %s", cond.Reason, cond.Message, reason)
		}
	}
	bootstrap(v1alpha1.ServerReasonBootstrapFailed)
	c.MustDelete(foreign)
	bootstrap(v1alpha1.ServerReasonBootstrapPending)
	optest.Edit(c, foreign, func(rs *v1alpha1.MinecraftRestore) { rs.Finalizers = nil })
	c.Settle()
	rs := &v1alpha1.MinecraftRestore{}
	if !c.Exists(optest.Key("reborn-bootstrap"), rs) {
		t.Fatal("the server does not bootstrap from its own restore")
	}
	if string(rs.Spec.ServerUID) != string(srv.UID) {
		t.Errorf("the bootstrap restore belongs to %s", rs.Spec.ServerUID)
	}
}

// A new-world restore generates the world with its own settings, and the
// server's first start on the empty volume does not run spec.bootstrap
// again: an archive there (whose URL may have expired) would be extracted
// instead of the new world.
func TestNewWorldRestoreUsesItsSettings(t *testing.T) {
	t.Parallel()
	c := scenario(t)
	c.Fixtures("reset-class", false)
	srv := c.RunningServer("reset", "reset-class", func(s *v1alpha1.MinecraftServer) {
		s.Spec.Bootstrap = &v1alpha1.DataSource{Archive: &v1alpha1.ArchiveSource{URL: "https://example.com/world.tar.zst",
			Checksum: v1alpha1.Checksum("sha256:" + strings.Repeat("b", 64))}}
	})
	nw := v1alpha1.NewWorld{Seed: "42", LevelType: "minecraft:flat"}
	rs := &v1alpha1.MinecraftRestore{Name: "reset-reset", Namespace: "games",
		Spec: v1alpha1.MinecraftRestoreSpec{ServerName: "reset", ServerUID: v1alpha1.UID(srv.UID), SafetyBackup: new(false),
			Source: v1alpha1.DataSource{NewWorld: &nw}}}
	c.MustCreate(rs)
	c.Settle()
	c.StopPodWhenScaledDown("reset")
	c.Settle()
	newClaim := "reset-data-" + string(rs.UID)[:8]
	pvc := &corev1.PersistentVolumeClaim{}
	if !c.Exists(optest.Key(newClaim), pvc) {
		t.Fatal("the new volume does not exist")
	}
	// Storage binds it for the restore's provisioning Job.
	pvc.Status.Phase = corev1.ClaimBound
	if err := c.Status().Update(t.Context(), pvc); err != nil {
		t.Fatal(err)
	}
	c.Settle()
	sts := c.StatefulSet("reset")
	if sts.Annotations[workload.AnnotationVolume] != newClaim {
		t.Fatalf("the server runs on %q", sts.Annotations[workload.AnnotationVolume])
	}
	cm := &corev1.ConfigMap{Namespace: "games", Name: server.ConfigName(srv, sts.Spec.Template.Annotations[server.AnnotationConfigHash])}
	c.Read(cm)
	var applied resolve.Applied
	if err := json.Unmarshal([]byte(cm.Data[server.ConfigFile]), &applied); err != nil {
		t.Fatal(err)
	}
	if b := applied.Server.Bootstrap; b == nil || b.Archive != nil || b.NewWorld == nil || *b.NewWorld != (runtimev1.NewWorld{Seed: nw.Seed, LevelType: nw.LevelType}) {
		t.Errorf("the server does not start the new world from its settings: bootstrap = %+v", b)
	}
}

// The loaders cannot open each other's worlds: a world Fabric saved fails
// to restore onto a NeoForge server before its data is replaced.
func TestRestoreRejectsFabricWorldOnNeoForge(t *testing.T) {
	t.Parallel()
	c := scenario(t)
	c.MustCreate(&v1alpha1.MinecraftRuntimeCatalog{Name: "neoforge",
		Spec: v1alpha1.MinecraftRuntimeCatalogSpec{Images: []v1alpha1.RuntimeImage{{Type: v1alpha1.SoftwareNeoForge, Version: "1.21.4",
			Image: optest.PaperImage, DataVersion: 4189, LoaderVersion: "21.4.156"}}}})
	c.MustCreate(&v1alpha1.MinecraftServerClass{Name: "neoforge",
		Spec: v1alpha1.MinecraftServerClassSpec{CatalogName: "neoforge", Backups: &v1alpha1.ClassBackups{LocationName: "default"}}})
	srv := c.RunningServer("neo", "neoforge", func(s *v1alpha1.MinecraftServer) {
		s.Spec.Software = v1alpha1.Software{Type: v1alpha1.SoftwareNeoForge, Version: "1.21.4"}
	})
	rs := archive("neo-fabric", "neo")
	rs.Spec.ServerUID = v1alpha1.UID(srv.UID)
	c.MustCreate(rs)
	c.Settle()
	c.StopPodWhenScaledDown("neo")
	c.Settle()
	c.RunJob("games", JobName(rs), true, agentv1.JobResult{Phase: agentv1.PhaseSucceeded,
		Restore: &agentv1.RestoreResult{World: agentv1.WorldInfo{DataVersion: 4189, SoftwareType: "Fabric"}}})
	c.Settle()
	c.Read(rs)
	failedFor(t, rs, v1alpha1.RestoreReasonIncompatibleSoftware, "saved by Fabric, which NeoForge cannot open; set spec.software to it first")
	sts := c.StatefulSet("neo")
	if !c.Exists(optest.Key("neo-data"), &corev1.PersistentVolumeClaim{}) {
		t.Fatal("incompatible restore removed the original volume")
	}
	if *sts.Spec.Replicas != 1 || (sts.Annotations[workload.AnnotationVolume] != "" && sts.Annotations[workload.AnnotationVolume] != "neo-data") {
		t.Fatalf("the server does not return to its own volume: replicas %d, volume %q", *sts.Spec.Replicas, sts.Annotations[workload.AnnotationVolume])
	}
}

// Recovering an older game is legitimate with its original world. A catalog
// change during the download must still leave the active volume intact.
func TestRecoverVersionedWorld(t *testing.T) {
	t.Parallel()
	for _, change := range []string{"matching selection", "image changed during download", "matching ZIP", "ZIP claim changed during download", "ZIP missing check receipt"} {
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			zip := strings.Contains(change, "ZIP")
			drift := strings.Contains(change, "changed") || change == "ZIP missing check receipt"
			c := scenario(t)
			c.Fixtures("history", true)
			srv := c.RunningServer("world", "history", func(*v1alpha1.MinecraftServer) {})
			original := workload.TemplateClaim(c.StatefulSet(srv.Name))
			old := srv.Spec
			old.Software.Version = "1.21.1"
			if zip {
				old.Software.Type = v1alpha1.SoftwareFabric
				old.Software.LoaderVersion = "0.16.10"
				old.Modpack = &v1alpha1.Modpack{Format: "ServerZip", File: "pack.zip", Checksum: v1alpha1.Checksum("sha256:" + strings.Repeat("a", 64))}
				optest.Edit(c, &v1alpha1.MinecraftServerClass{Name: "history"}, func(class *v1alpha1.MinecraftServerClass) { class.Spec.PackImportClaim = "imports-a" })
				optest.Edit(c, &v1alpha1.MinecraftRuntimeCatalog{Name: "history"}, func(cat *v1alpha1.MinecraftRuntimeCatalog) {
					cat.Spec.Images = append(cat.Spec.Images, v1alpha1.RuntimeImage{Type: old.Software.Type, Version: old.Software.Version, LoaderVersion: old.Software.LoaderVersion, Image: optest.OlderPaper, DataVersion: 3955})
				})
			}
			b := &v1alpha1.MinecraftBackup{
				Namespace: srv.Namespace, Name: "known-good", Labels: map[string]string{v1alpha1.LabelServerUID: string(srv.UID)},
				Spec: v1alpha1.MinecraftBackupSpec{ServerName: v1alpha1.ServerName(srv.Name), ServerUID: v1alpha1.UID(srv.UID), Trigger: v1alpha1.BackupManual},
			}
			c.MustCreate(b)
			b.Status = v1alpha1.MinecraftBackupStatus{Phase: v1alpha1.OperationCompleted, LocationName: "default",
				ContentSHA256: resolve.RequestedContentSHA256(&old), Runtime: &v1alpha1.RuntimeStatus{Type: old.Software.Type, LoaderVersion: old.Software.LoaderVersion, Version: "1.21.1", Image: optest.OlderPaper, DataVersion: 3955},
				ObjectStore: &v1alpha1.BackupObjectStatus{Key: "archive", Checksum: v1alpha1.Checksum("sha256:" + strings.Repeat("d", 64))},
			}
			if err := c.Status().Update(t.Context(), b); err != nil {
				t.Fatal(err)
			}
			optest.Edit(c, srv, func(s *v1alpha1.MinecraftServer) {
				s.Spec.Recovery = &v1alpha1.RecoveryRequest{Name: "wrong", Backup: &v1alpha1.LocalBackupReference{Name: "known-good", UID: v1alpha1.UID(b.UID)}}
			})
			c.Settle()
			if status := c.Server("world").Status.Recovery; status == nil || status.Phase != v1alpha1.OperationFailed || *c.StatefulSet("world").Spec.Replicas != 1 {
				t.Fatalf("mismatched selection interrupted play: %+v", status)
			}
			optest.Edit(c, srv, func(s *v1alpha1.MinecraftServer) {
				s.Spec.Software = old.Software
				s.Spec.Modpack = old.Modpack
				s.Spec.Recovery.Name = "recover-old"
			})
			c.PassCheck(srv)
			rs := &v1alpha1.MinecraftRestore{}
			if !c.Exists(optest.Key("recover-old"), rs) || rs.Spec.ExpectedSelection == "" || !ptr.Deref(rs.Spec.SafetyBackup, false) {
				t.Fatalf("no guarded restore: %+v", c.Server("world").Status.Recovery)
			}
			c.StopPodWhenScaledDown("world")
			c.Settle()
			sb := c.Backup(optest.Key(queue.SafetyBackupName(rs)))
			if sb.Status.Phase != v1alpha1.OperationRunning || sb.Status.Runtime == nil || sb.Status.Runtime.Version != "1.21.4" {
				t.Fatalf("missing safety backup of current version: %+v", sb.Status)
			}
			sb.Status.Phase = v1alpha1.OperationCompleted
			sb.Status.CompletionTime = new(metav1.Now())
			if err := c.Status().Update(t.Context(), sb); err != nil {
				t.Fatal(err)
			}
			c.Settle()
			if zip && rs.Spec.ExpectedPackImportClaim != "imports-a" {
				t.Fatal("missing checked claim on restore")
			}
			switch {
			case change == "ZIP missing check receipt":
				current := c.Server(srv.Name)
				current.Status.Recovery.CheckedSelection = ""
				if err := c.Status().Update(t.Context(), current); err != nil {
					t.Fatal(err)
				}
			case drift && zip:
				optest.Edit(c, &v1alpha1.MinecraftServerClass{Name: "history"}, func(class *v1alpha1.MinecraftServerClass) { class.Spec.PackImportClaim = "imports-b" })
			case drift:
				optest.Edit(c, &v1alpha1.MinecraftRuntimeCatalog{Name: "history"}, func(cat *v1alpha1.MinecraftRuntimeCatalog) { cat.Spec.Images[1].Image = optest.PaperImage })
			}
			c.RunJob("games", JobName(rs), true, agentv1.JobResult{Phase: agentv1.PhaseSucceeded, Restore: &agentv1.RestoreResult{World: agentv1.WorldInfo{SoftwareType: string(old.Software.Type), DataVersion: 3955}}})
			c.Settle()
			sts := c.StatefulSet("world")
			status := c.Server("world").Status.Recovery
			if drift {
				if status.Phase != v1alpha1.OperationFailed || workload.TemplateClaim(sts) != original {
					t.Fatalf("a stale recovery changed the volume: %+v", status)
				}
				return
			}
			if status.Phase != v1alpha1.OperationCompleted || workload.TemplateClaim(sts) == original || sts.Spec.Template.Spec.Containers[0].Image != optest.OlderPaper {
				t.Fatalf("matched world and image did not switch together: %+v, %s", status, workload.TemplateClaim(sts))
			}
		})
	}
}

// Recovering to a new world deletes the volume players know. The safety
// backup is then the only copy, and status.upgrade the only pointer to it.
func TestRecoverToANewWorld(t *testing.T) {
	t.Parallel()
	c := scenario(t)
	c.Fixtures("fresh", true)
	srv := c.RunningServer("fresh", "fresh", nil)
	original := workload.TemplateClaim(c.StatefulSet(srv.Name))
	optest.Edit(c, srv, func(s *v1alpha1.MinecraftServer) {
		s.Spec.Recovery = &v1alpha1.RecoveryRequest{Name: "start-over", NewWorld: true}
	})
	c.PassCheck(srv)
	rs := &v1alpha1.MinecraftRestore{}
	if !c.Exists(optest.Key("start-over"), rs) || rs.Spec.Source.NewWorld == nil || !ptr.Deref(rs.Spec.SafetyBackup, false) {
		t.Fatalf("no guarded restore: %+v", c.Server(srv.Name).Status.Recovery)
	}
	c.StopPodWhenScaledDown(srv.Name)
	c.Settle()
	newClaim := "fresh-data-" + string(rs.UID)[:8]
	if workload.TemplateClaim(c.StatefulSet(srv.Name)) != original || c.Exists(optest.Key(newClaim), &corev1.PersistentVolumeClaim{}) {
		t.Fatal("the world was replaced before its safety backup")
	}
	sb := c.Backup(optest.Key(queue.SafetyBackupName(rs)))
	sb.Status.Phase = v1alpha1.OperationCompleted
	sb.Status.CompletionTime = new(metav1.Now())
	if err := c.Status().Update(t.Context(), sb); err != nil {
		t.Fatal(err)
	}
	c.Settle()
	// Storage binds the new volume for the restore's provisioning Job.
	pvc := &corev1.PersistentVolumeClaim{Namespace: srv.Namespace, Name: newClaim}
	c.Read(pvc)
	pvc.Status.Phase = corev1.ClaimBound
	if err := c.Status().Update(t.Context(), pvc); err != nil {
		t.Fatal(err)
	}
	c.Settle()
	st := c.Server(srv.Name).Status
	if st.Recovery.Phase != v1alpha1.OperationCompleted || workload.TemplateClaim(c.StatefulSet(srv.Name)) != newClaim {
		t.Fatalf("the new world did not replace the old one: %+v", st.Recovery)
	}
	if st.Upgrade == nil || string(st.Upgrade.Backup.UID) != string(sb.UID) {
		t.Fatalf("nothing points to the old world: upgrade = %+v, want backup %s", st.Upgrade, sb.Name)
	}
}

// A previous agent may successfully extract a backup but ignore the reset.
func TestTerrainResetRequiresAgentConfirmation(t *testing.T) {
	t.Parallel()
	for _, ack := range []string{"", "nether"} {
		t.Run("agent-reports-"+ack, func(t *testing.T) {
			t.Parallel()
			c := scenario(t)
			c.Fixtures("terrain", true)
			srv := c.RunningServer("island", "terrain", func(*v1alpha1.MinecraftServer) {})
			original := workload.TemplateClaim(c.StatefulSet(srv.Name))
			b := &v1alpha1.MinecraftBackup{Name: "save", Namespace: "games", Labels: map[string]string{v1alpha1.LabelServerUID: string(srv.UID)},
				Spec: v1alpha1.MinecraftBackupSpec{ServerName: "island", ServerUID: v1alpha1.UID(srv.UID), Trigger: v1alpha1.BackupManual}}
			c.MustCreate(b)
			b.Status = v1alpha1.MinecraftBackupStatus{Phase: v1alpha1.OperationCompleted, LocationName: "default", ObjectStore: &v1alpha1.BackupObjectStatus{Key: "archive", Checksum: v1alpha1.Checksum("sha256:" + strings.Repeat("a", 64))}}
			if err := c.Status().Update(t.Context(), b); err != nil {
				t.Fatal(err)
			}
			rs := &v1alpha1.MinecraftRestore{Name: "fresh", Namespace: "games",
				Spec: v1alpha1.MinecraftRestoreSpec{ServerName: "island", ServerUID: v1alpha1.UID(srv.UID), SafetyBackup: new(true), ResetDimension: "nether", Source: v1alpha1.DataSource{Backup: &v1alpha1.LocalBackupReference{Name: "save", UID: v1alpha1.UID(b.UID)}}}}
			c.MustCreate(rs)
			c.Settle()
			c.StopPodWhenScaledDown("island")
			c.Settle()
			sb := c.Backup(optest.Key(queue.SafetyBackupName(rs)))
			sb.Status.Phase = v1alpha1.OperationCompleted
			sb.Status.CompletionTime = new(metav1.Now())
			if err := c.Status().Update(t.Context(), sb); err != nil {
				t.Fatal(err)
			}
			c.Settle()
			var secret corev1.Secret
			var request agentv1.JobRequest
			if !c.Exists(optest.Key(JobName(rs)), &secret) || json.Unmarshal(secret.Data[agentv1.JobRequestFile], &request) != nil || request.Restore == nil || request.Restore.ResetDimension != "nether" {
				t.Fatal("missing terrain reset request")
			}
			c.RunJob("games", JobName(rs), true, agentv1.JobResult{Phase: agentv1.PhaseSucceeded, Restore: &agentv1.RestoreResult{ResetDimension: ack, World: agentv1.WorldInfo{SoftwareType: "Paper", DataVersion: 4189}}})
			c.Settle()
			c.Read(rs)
			changed := workload.TemplateClaim(c.StatefulSet(srv.Name)) != original
			if ack == "" && (changed || rs.Status.Phase != v1alpha1.OperationFailed) || ack != "" && (!changed || rs.Status.Phase != v1alpha1.OperationCompleted) {
				t.Fatalf("volume changed=%t status=%+v", changed, rs.Status)
			}
		})
	}
}

// After a Server release changes the catalog's runtime image digest, a backup
// taken on the previous digest must still restore with its saved versions on
// the new approved-successor image (same game, loader, build, data version and
// installation). A real difference stays refused without touching the volume.
func TestRecoverOnApprovedSuccessorImage(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		saved   func(*v1alpha1.RuntimeStatus)
		wantRun bool // reaches Completed and switches the volume+image
	}{
		{"successor image, same installation", func(*v1alpha1.RuntimeStatus) {}, true},
		{"incompatible data version", func(r *v1alpha1.RuntimeStatus) { r.DataVersion = 9999 }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := scenario(t)
			c.Fixtures("history", true)
			srv := c.RunningServer("world", "history", func(*v1alpha1.MinecraftServer) {})
			original := workload.TemplateClaim(c.StatefulSet(srv.Name))
			old := srv.Spec
			old.Software.Version = "1.21.1"
			// The catalog now pins a NEW digest for 1.21.1; the backup was
			// taken on the previous digest (OlderPaper). Same installation.
			optest.Edit(c, &v1alpha1.MinecraftRuntimeCatalog{Name: "history"}, func(cat *v1alpha1.MinecraftRuntimeCatalog) {
				for i := range cat.Spec.Images {
					if cat.Spec.Images[i].Version == "1.21.1" {
						cat.Spec.Images[i].Image = optest.PaperImage
					}
				}
			})
			saved := v1alpha1.RuntimeStatus{Type: old.Software.Type, Version: "1.21.1", Image: optest.OlderPaper, DataVersion: 3955}
			tc.saved(&saved)
			b := &v1alpha1.MinecraftBackup{
				Namespace: srv.Namespace, Name: "known-good", Labels: map[string]string{v1alpha1.LabelServerUID: string(srv.UID)},
				Spec: v1alpha1.MinecraftBackupSpec{ServerName: v1alpha1.ServerName(srv.Name), ServerUID: v1alpha1.UID(srv.UID), Trigger: v1alpha1.BackupManual},
			}
			c.MustCreate(b)
			b.Status = v1alpha1.MinecraftBackupStatus{Phase: v1alpha1.OperationCompleted, LocationName: "default",
				ContentSHA256: resolve.RequestedContentSHA256(&old), Runtime: &saved,
				ObjectStore: &v1alpha1.BackupObjectStatus{Key: "archive", Checksum: v1alpha1.Checksum("sha256:" + strings.Repeat("d", 64))},
			}
			if err := c.Status().Update(t.Context(), b); err != nil {
				t.Fatal(err)
			}
			optest.Edit(c, srv, func(s *v1alpha1.MinecraftServer) {
				s.Spec.Software = old.Software
				s.Spec.Recovery = &v1alpha1.RecoveryRequest{Name: "recover-old", Backup: &v1alpha1.LocalBackupReference{Name: "known-good", UID: v1alpha1.UID(b.UID)}}
			})
			c.Settle()
			if !tc.wantRun {
				// A mismatched installation is refused up front, leaving the world.
				if st := c.Server("world").Status.Recovery; st == nil || st.Phase != v1alpha1.OperationFailed || workload.TemplateClaim(c.StatefulSet("world")) != original {
					t.Fatalf("a mismatched installation must be refused without touching the world: %+v", st)
				}
				return
			}
			c.PassCheck(srv)
			rs := &v1alpha1.MinecraftRestore{}
			if !c.Exists(optest.Key("recover-old"), rs) {
				t.Fatalf("no restore for a valid successor: %+v", c.Server("world").Status.Recovery)
			}
			c.StopPodWhenScaledDown("world")
			c.Settle()
			sb := c.Backup(optest.Key(queue.SafetyBackupName(rs)))
			sb.Status.Phase = v1alpha1.OperationCompleted
			sb.Status.CompletionTime = new(metav1.Now())
			if err := c.Status().Update(t.Context(), sb); err != nil {
				t.Fatal(err)
			}
			c.Settle()
			c.RunJob("games", JobName(rs), true, agentv1.JobResult{Phase: agentv1.PhaseSucceeded, Restore: &agentv1.RestoreResult{World: agentv1.WorldInfo{SoftwareType: string(old.Software.Type), DataVersion: 3955}}})
			c.Settle()
			sts := c.StatefulSet("world")
			status := c.Server("world").Status.Recovery
			if status.Phase != v1alpha1.OperationCompleted || workload.TemplateClaim(sts) == original || sts.Spec.Template.Spec.Containers[0].Image != optest.PaperImage {
				t.Fatalf("successor restore did not switch the world onto the current image: %+v, %s", status, sts.Spec.Template.Spec.Containers[0].Image)
			}
		})
	}
}
