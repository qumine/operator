package scenario

import (
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentv1 "github.com/qumine/operator/api/agent/v1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/backup"
	"github.com/qumine/operator/kube"
	"github.com/qumine/operator/optest"
	"github.com/qumine/operator/restore"
	"github.com/qumine/operator/server"
	"github.com/qumine/operator/workload"
)

// Wait for the asynchronous reconciler to create the Job before reporting its result.
func runJob(t *testing.T, ns, name string, result any) {
	t.Helper()
	var job batchv1.Job
	eventually(t, "Job "+name+" is created", func() error {
		err := k8s.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, &job)
		if err != nil {
			var restores v1alpha1.MinecraftRestoreList
			_ = k8s.List(ctx, &restores, client.InNamespace("games"))
			for _, r := range restores.Items {
				err = fmt.Errorf("%w; restore %s: %s %+v %v", err, r.Name, r.Status.Phase, r.Status.Conditions, r.Annotations)
			}
		}
		return err
	})
	if err := optest.ReportJobResult(ctx, k8s, &job, true, result); err != nil {
		t.Fatal(err)
	}
}

// A nil payload means the agent already supplied the archive. Otherwise
// simulate the capture Job before running verification.
func completeObjectStoreBackup(t *testing.T, k types.NamespacedName, data []byte) {
	t.Helper()
	var b *v1alpha1.MinecraftBackup
	eventually(t, "the backup is running", func() error {
		b = &v1alpha1.MinecraftBackup{}
		if err := k8s.Get(ctx, k, b); err != nil {
			return err
		}
		if b.Status.Phase != v1alpha1.OperationRunning || b.Annotations[backup.AnnotationUploadID] == "" {
			return fmt.Errorf("phase %q: %+v", b.Status.Phase, b.Status.Conditions)
		}
		return nil
	})
	viaAgent := data == nil
	if viaAgent {
		data = optest.AgentArchive
	} else {
		if err := store.PutPart(b.Annotations[backup.AnnotationUploadID], 1, data); err != nil {
			t.Fatal(err)
		}
		runJob(t, b.Namespace, backup.CaptureJobName(b), agentv1.JobResult{Phase: agentv1.PhaseSucceeded, Backup: new(optest.Captured(string(b.UID), data))})
	}
	sum := sha256.Sum256(data)
	tag := md5.Sum(data)
	runJob(t, optest.OperatorNamespace, "qumine-verify-"+string(b.UID)[:13], backup.VerifyResult{
		SizeBytes: int64(len(data)), SHA256: hex.EncodeToString(sum[:]), ETag: hex.EncodeToString(tag[:])})
	eventually(t, "the backup completes", func() error {
		if b = optest.GetBackupFrom(t, k8s, k); b.Status.Phase != v1alpha1.OperationCompleted {
			return fmt.Errorf("phase %q: %+v", b.Status.Phase, b.Status.Conditions)
		}
		return nil
	})
	if !viaAgent {
		// Its Pod would keep the volume in use (and a replaced volume from
		// being deleted) until the Job's TTL.
		eventually(t, "the capture Job is deleted", func() error {
			var job batchv1.Job
			err := k8s.Get(ctx, types.NamespacedName{Namespace: b.Namespace, Name: backup.CaptureJobName(b)}, &job)
			if apierrors.IsNotFound(err) || (err == nil && job.DeletionTimestamp != nil) {
				return nil
			}
			return fmt.Errorf("capture Job still exists: %v", err)
		})
	}
}

// runningServer provisions a server and simulates its Pod running.
func runningServer(t *testing.T, name, class string, mutate func(*v1alpha1.MinecraftServer)) *v1alpha1.MinecraftServer {
	t.Helper()
	srv := optest.NewServer(name, class)
	if mutate != nil {
		mutate(srv)
	}
	mustCreate(t, srv)
	eventually(t, "the StatefulSet exists", func() error { return k8s.Get(ctx, optest.Key(name), &appsv1.StatefulSet{}) })
	startPod(t, name)
	eventually(t, "the server runs", func() error {
		if s := getServer(t, name); s.Status.Phase != v1alpha1.ServerRunning || s.Status.DataInitializedTime == nil {
			return fmt.Errorf("phase %s", s.Status.Phase)
		}
		return nil
	})
	return getServer(t, name)
}

// stopPodWhenScaledDown deletes the server's Pod once the StatefulSet asks
// for zero replicas, as the StatefulSet controller would.
func stopPodWhenScaledDown(t *testing.T, name string) {
	t.Helper()
	eventually(t, "the server is scaled down", func() error {
		var sts appsv1.StatefulSet
		if err := k8s.Get(ctx, optest.Key(name), &sts); err != nil {
			return err
		}
		if *sts.Spec.Replicas != 0 {
			return fmt.Errorf("replicas = %d", *sts.Spec.Replicas)
		}
		return nil
	})
	if err := k8s.Delete(ctx, &corev1.Pod{Namespace: "games", Name: name + "-0"}, client.GracePeriodSeconds(0)); err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
}

func TestBackupOfRunningServer(t *testing.T) {
	t.Parallel()
	name, cls := unique("live"), unique("live-class")
	fixtures(t, cls, true)
	srv := runningServer(t, name, cls, nil)

	b := &v1alpha1.MinecraftBackup{
		Name: name + "-manual", Namespace: "games",
		Spec: v1alpha1.MinecraftBackupSpec{ServerName: v1alpha1.ServerName(name), ServerUID: v1alpha1.UID(srv.UID)},
	}
	mustCreate(t, b)
	completeObjectStoreBackup(t, optest.Key(b.Name), nil)
	b = optest.GetBackupFrom(t, k8s, optest.Key(b.Name))
	if b.Status.CapturedBy != v1alpha1.BackupCapturedByAgent || b.Status.LocationName != "default" ||
		!strings.HasPrefix(string(b.Status.ObjectStore.Checksum), "sha256:") || b.Status.SizeBytes != 11 || b.Status.Runtime == nil {
		t.Errorf("backup status = %+v", b.Status)
	}
	// What a completed backup has here can't change, and an operator from
	// before the field would drop it with every status write.
	if b.Status.ObjectStore.Captured != nil {
		t.Errorf("captured = %+v after the backup completed, which no older operator could write again", b.Status.ObjectStore.Captured)
	}
	final := b.Status.ObjectStore.Key
	if want := fmt.Sprintf("games/%s/%s", srv.UID, b.UID); final != want {
		t.Errorf("final key = %q, want %q", final, want)
	}
	if obj, err := store.Stat(ctx, final); err != nil || obj.Checksum != string(b.Status.ObjectStore.Checksum) {
		t.Errorf("final archive: %+v %v", obj, err)
	}
	// Completed is recorded first, so that a failed status write can retry.
	eventually(t, "the staged archive is deleted after the copy", func() error {
		if _, err := store.Stat(ctx, ".staging/"+string(b.UID)+"/archive"); err == nil {
			return errors.New("it still exists")
		}
		return nil
	})
	eventually(t, "the server reports its last backup", func() error {
		if l := getServer(t, name).Status.LastBackup; l == nil || l.Name != v1alpha1.ObjectName(b.Name) || l.CompletionTime == nil {
			return fmt.Errorf("lastBackup = %+v", l)
		}
		return nil
	})

	// Deleting the backup deletes its archive.
	if err := k8s.Delete(ctx, b); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the archive is deleted", func() error {
		if _, err := store.Stat(ctx, final); err == nil {
			return fmt.Errorf("archive %s still exists", final)
		}
		return nil
	})
}

// The controller must observe the Pod deletion through its watch. Its
// normal Folia requeue (30s) is longer than the test deadline (20s).
// TestFoliaBackupWaitsForTheStoppedVolume covers the later offline capture.
func TestBackupWatchesItsPod(t *testing.T) {
	t.Parallel()
	name, cls := unique("watched"), unique("watched-class")
	fixtures(t, cls, true)
	srv := runningServer(t, name, cls, func(s *v1alpha1.MinecraftServer) {
		s.Spec.Software = v1alpha1.Software{Type: v1alpha1.SoftwareFolia, Version: "1.21.4"}
	})
	k := optest.Key(name + "-manual")
	mustCreate(t, &v1alpha1.MinecraftBackup{Name: k.Name, Namespace: "games",
		Spec: v1alpha1.MinecraftBackupSpec{ServerName: v1alpha1.ServerName(name), ServerUID: v1alpha1.UID(srv.UID)}})
	waits := func(what, msg string) {
		t.Helper()
		eventually(t, what, func() error {
			b := optest.GetBackupFrom(t, k8s, k)
			if c := meta.FindStatusCondition(b.Status.Conditions, v1alpha1.BackupConditionSucceeded); b.Status.Phase != v1alpha1.OperationPending ||
				c == nil || !strings.Contains(c.Message, msg) {
				return fmt.Errorf("status = %+v", b.Status)
			}
			return nil
		})
	}
	waits("the backup waits while Folia runs", "Folia")
	if err := k8s.Delete(ctx, &corev1.Pod{Namespace: "games", Name: name + "-0"}, client.GracePeriodSeconds(0)); err != nil {
		t.Fatal(err)
	}
	waits("the backup sees the Pod go", "start or stop")
	// Stop the pending backup from requeuing throughout the rest of this suite.
	if err := k8s.Delete(ctx, optest.GetBackupFrom(t, k8s, k)); err != nil {
		t.Fatal(err)
	}
}

func TestRestoreFromBackup(t *testing.T) {
	name, cls := unique("restore"), unique("restore-class")
	fixtures(t, cls, true)
	// Start with a known difference between the world and the access spec.
	srv := optest.NewServer(name, cls)
	srv.Spec.Access = &v1alpha1.Access{Operators: []v1alpha1.ServerOperator{{UUID: playerUUID(1, 0), Name: "Alice", Level: 4}}}
	report := &agentv1.AccessReport{OperatorsRemoved: []agentv1.AccessPlayer{{UUID: playerUUID(1, 0), Name: "Alice"}}}
	startWithAccessReport(t, srv, report)
	eventually(t, "the drift is published", func() error {
		s := getServer(t, name)
		if s.Status.Phase != v1alpha1.ServerRunning || s.Status.DataInitializedTime == nil || s.Status.Access == nil || len(s.Status.Access.OperatorsRemoved) != 1 {
			return fmt.Errorf("phase %s, status.access = %+v", s.Status.Phase, s.Status.Access)
		}
		return nil
	})
	b := &v1alpha1.MinecraftBackup{Name: name + "-before", Namespace: "games",
		Spec: v1alpha1.MinecraftBackupSpec{ServerName: v1alpha1.ServerName(name), ServerUID: v1alpha1.UID(srv.UID)}}
	mustCreate(t, b)
	completeObjectStoreBackup(t, optest.Key(b.Name), nil)
	b = optest.GetBackupFrom(t, k8s, optest.Key(b.Name))

	rs := &v1alpha1.MinecraftRestore{Name: name + "-rollback", Namespace: "games",
		Spec: v1alpha1.MinecraftRestoreSpec{ServerName: v1alpha1.ServerName(name), ServerUID: v1alpha1.UID(srv.UID),
			Source: v1alpha1.DataSource{Backup: &v1alpha1.LocalBackupReference{Name: v1alpha1.ObjectName(b.Name), UID: v1alpha1.UID(b.UID)}}}}
	mustCreate(t, rs)
	// The old Pod still runs and its agent still answers.
	eventually(t, "the restore clears the drift", func() error {
		if s := getServer(t, name); s.Status.Phase != v1alpha1.ServerRestoring || s.Status.Access != nil {
			return fmt.Errorf("phase %s, status.access = %+v", s.Status.Phase, s.Status.Access)
		}
		return nil
	})
	stopPodWhenScaledDown(t, name)
	eventually(t, "the server is restoring", func() error {
		s := getServer(t, name)
		if s.Status.Phase != v1alpha1.ServerRestoring {
			return fmt.Errorf("phase %s", s.Status.Phase)
		}
		return optest.ExpectCondition(s, v1alpha1.ServerConditionVolumeHeld, metav1.ConditionTrue, v1alpha1.ServerReasonRestore)
	})
	// A files Pod keeps the volume attached to its node, where the restore's
	// Jobs could not mount it.
	mustCreate(t, workload.FilesPod(getServer(t, name), name+"-data", &corev1.PodSpec{}))
	eventually(t, "the files Pod is removed", func() error {
		var pod corev1.Pod
		if err := k8s.Get(ctx, optest.Key(name+"-files"), &pod); apierrors.IsNotFound(err) || (err == nil && pod.DeletionTimestamp != nil) {
			return nil
		}
		return errors.New("the files Pod still exists")
	})
	// The safety backup is captured from the stopped volume.
	completeObjectStoreBackup(t, optest.Key(rs.Name+"-safety"), []byte("current world"))
	if err := k8s.Get(ctx, optest.Key(rs.Name), rs); err != nil {
		t.Fatal(err)
	}
	runJob(t, "games", restore.JobName(rs), agentv1.JobResult{Phase: agentv1.PhaseSucceeded,
		Restore: &agentv1.RestoreResult{World: agentv1.WorldInfo{DataVersion: 4189, SoftwareType: "Paper"}}})
	eventually(t, "the restore completes", func() error {
		if err := k8s.Get(ctx, optest.Key(rs.Name), rs); err != nil {
			return err
		}
		if rs.Status.Phase != v1alpha1.OperationCompleted || rs.Status.SafetyBackup == nil {
			return fmt.Errorf("restore status = %+v", rs.Status)
		}
		return nil
	})
	if sb := optest.GetBackupFrom(t, k8s, optest.Key(rs.Name+"-safety")); len(sb.OwnerReferences) != 0 {
		t.Errorf("the garbage collector would delete the safety backup with its restore: %+v", sb.OwnerReferences)
	}
	newClaim := name + "-data-" + string(rs.UID)[:8]
	eventually(t, "the server runs on the restored volume", func() error {
		var sts appsv1.StatefulSet
		if err := k8s.Get(ctx, optest.Key(name), &sts); err != nil {
			return err
		}
		claim := ""
		for _, v := range sts.Spec.Template.Spec.Volumes {
			if v.Name == "data" {
				claim = v.PersistentVolumeClaim.ClaimName
			}
		}
		if sts.Annotations[workload.AnnotationVolume] != newClaim || claim != newClaim || *sts.Spec.Replicas != 1 {
			return fmt.Errorf("volume annotation %q, claim %q, replicas %d", sts.Annotations[workload.AnnotationVolume], claim, *sts.Spec.Replicas)
		}
		var old corev1.PersistentVolumeClaim
		found, err := kube.Get(ctx, k8s, optest.Key(name+"-data"), &old)
		if err != nil {
			return err
		}
		if found && old.DeletionTimestamp == nil {
			return errors.New("the replaced volume must be deleted")
		}
		if s := getServer(t, name); s.Status.Storage == nil || string(s.Status.Storage.ClaimName) != newClaim {
			return fmt.Errorf("status.storage = %+v", s.Status.Storage)
		}
		return nil
	})

	if s := getServer(t, name); s.Status.Access != nil {
		t.Fatalf("status.access = %+v after the restore, before its agent reported; want none", s.Status.Access)
	}

	agents.reportAccess(srv, &agentv1.AccessReport{Generation: report.Generation, PlayersAdded: []agentv1.AccessPlayer{{UUID: playerUUID(2, 0), Name: "Carol"}}})
	startPod(t, name)
	eventually(t, "the restored agent's report is published", func() error {
		if a := getServer(t, name).Status.Access; a == nil || len(a.PlayersAdded) != 1 || a.OperatorsRemoved != nil {
			return fmt.Errorf("status.access = %+v", a)
		}
		return nil
	})

	// A completed manual backup has no scheduled requeue. Only its
	// server's deletion should wake it and bound its retention.
	manual := optest.Key(b.Name)
	if b := optest.GetBackupFrom(t, k8s, manual); b.Status.ExpirationTime != nil {
		t.Fatalf("manual backup expired before deletion: %v", b.Status.ExpirationTime)
	}
	if err := k8s.Delete(ctx, srv); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the backup expires after the server's deletion", func() error {
		if b := optest.GetBackupFrom(t, k8s, manual); b.Annotations[backup.AnnotationOrphanedAt] == "" || b.Status.ExpirationTime == nil {
			return fmt.Errorf("orphaned at %q, expiration %v", b.Annotations[backup.AnnotationOrphanedAt], b.Status.ExpirationTime)
		}
		return nil
	})
	finalKey := optest.Key(server.FinalBackupName(srv))
	eventually(t, "the final backup is requested", func() error {
		var final v1alpha1.MinecraftBackup
		if err := k8s.Get(ctx, finalKey, &final); err != nil {
			return err
		}
		if final.Spec.Trigger != v1alpha1.BackupFinal || final.Spec.ServerUID != v1alpha1.UID(srv.UID) {
			return fmt.Errorf("final backup spec = %+v", final.Spec)
		}
		var sts appsv1.StatefulSet
		if err := k8s.Get(ctx, optest.Key(name), &sts); err != nil {
			return err
		}
		if *sts.Spec.Replicas != 0 {
			return fmt.Errorf("server still requests %d replicas", *sts.Spec.Replicas)
		}
		return nil
	})
	// Under foreground cascading deletion the garbage collector deletes the
	// StatefulSet, and with it the volume annotation, while the finalizer
	// holds the server. The final backup must still capture the restored
	// volume, and the volume must stay until it completed.
	if err := k8s.Delete(ctx, &appsv1.StatefulSet{Namespace: "games", Name: name}); err != nil {
		t.Fatal(err)
	}
	if err := k8s.Delete(ctx, &corev1.Pod{Namespace: "games", Name: name + "-0"}, client.GracePeriodSeconds(0)); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the final backup captures the restored volume", func() error {
		b := optest.GetBackupFrom(t, k8s, finalKey)
		var job batchv1.Job
		if err := k8s.Get(ctx, optest.Key(backup.CaptureJobName(b)), &job); err != nil {
			return fmt.Errorf("%w (backup %s: %+v)", err, b.Status.Phase, b.Status.Conditions)
		}
		for _, v := range job.Spec.Template.Spec.Volumes {
			if v.Name == "data" && v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName == newClaim {
				return nil
			}
		}
		return fmt.Errorf("the capture Job does not mount the restored claim %s", newClaim)
	})
	if s := getServer(t, name); s.DeletionTimestamp == nil {
		t.Fatal("expected a terminating server held for its final backup")
	}
	var restored corev1.PersistentVolumeClaim
	if err := k8s.Get(ctx, optest.Key(newClaim), &restored); err != nil || restored.DeletionTimestamp != nil {
		t.Fatalf("the restored volume must stay until the final backup completed: %v", err)
	}
	completeObjectStoreBackup(t, finalKey, []byte("restored world"))
	if b := optest.GetBackupFrom(t, k8s, finalKey); b.Status.CapturedBy != v1alpha1.BackupCapturedByOperator {
		t.Fatalf("final backup captured by %q, want operator", b.Status.CapturedBy)
	}
	eventually(t, "the server is released after its final backup", func() error {
		if err := k8s.Get(ctx, optest.Key(name), &v1alpha1.MinecraftServer{}); !apierrors.IsNotFound(err) {
			return fmt.Errorf("server still exists: %v", err)
		}
		return nil
	})
}
