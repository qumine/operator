package location

import (
	"context"
	"slices"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/backup"
	"github.com/qumine/operator/objectstore"
	"github.com/qumine/operator/optest"
	"github.com/qumine/operator/queue"
	"github.com/qumine/operator/server"
)

// scenario is a cluster with the location controller, whose locations
// all reach mem.
func scenario(t *testing.T, mem *optest.MemoryStore) *optest.Cluster {
	c := optest.NewCluster(t, slices.Concat(indexes, queue.Indexes, server.Indexes))
	c.Run(&v1alpha1.MinecraftBackupLocationList{}, &Reconciler{Client: c,
		Stores: func(context.Context, *v1alpha1.MinecraftBackupLocation) (Bucket, error) { return mem, nil }})
	return c
}

func TestLocationSweep(t *testing.T) {
	mem := optest.NewMemoryStore()
	c := scenario(t, mem)
	// The location "default" sweeps the bucket before the objects below
	// exist, as it does before any scenario under a manager.
	c.Settle()
	loc := &v1alpha1.MinecraftBackupLocation{
		Name: "sweep",
		Spec: v1alpha1.MinecraftBackupLocationSpec{Method: v1alpha1.BackupObjectStore, ObjectStore: &v1alpha1.ObjectStoreLocation{
			Bucket: "sweep-bucket", Prefix: "sweep", CredentialsSecretRef: v1alpha1.OperatorSecretReference{Name: "creds"}}},
	}
	expired := "sweep/gone-ns/" + "11111111-1111-4111-8111-111111111111/22222222-2222-4222-8222-222222222222"
	untagged := "sweep/gone-ns/" + "11111111-1111-4111-8111-111111111111/33333333-3333-4333-8333-333333333333"
	// Someone else's object of the same depth, with an expired tag.
	foreign := "sweep/exports/2026/world.zip"
	mem.Put(expired, []byte("x"), "sha256:x")
	mem.Put(untagged, []byte("y"), "sha256:y")
	mem.Put(foreign, []byte("z"), "")
	old := time.Now().Add(-48 * time.Hour)
	for _, k := range []string{expired, untagged, foreign} {
		mem.SetModified(k, old)
	}
	for _, k := range []string{expired, foreign} {
		if err := mem.SetTags(t.Context(), k, map[string]string{objectstore.ExpiresTag: time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)}); err != nil {
			t.Fatal(err)
		}
	}
	c.MustCreate(loc)
	c.Settle()
	if c.Read(loc); loc.Status.LastSweepTime == nil || !meta.IsStatusConditionTrue(loc.Status.Conditions, v1alpha1.BackupLocationConditionReady) {
		t.Fatalf("the location is not swept: status = %+v", loc.Status)
	}
	if _, err := mem.Stat(t.Context(), expired); err == nil {
		t.Error("an expired orphaned archive must be deleted")
	}
	if _, err := mem.Stat(t.Context(), foreign); err != nil {
		t.Errorf("an object the operator did not write must stay: %v", err)
	}
	tags, err := mem.Tags(t.Context(), untagged)
	if err != nil || tags[objectstore.ExpiresTag] == "" {
		t.Errorf("an untagged orphaned archive must be tagged with orphanRetention: %v %v", tags, err)
	}
	if loc.Status.OrphanedArchives != 1 {
		t.Errorf("orphanedArchives = %d, want 1", loc.Status.OrphanedArchives)
	}
}

// A location without the CSI snapshot API is not Ready, and a backup to it
// fails instead of retrying forever with the server's saves paused.
func TestVolumeSnapshotsWithoutTheAPI(t *testing.T) {
	mem := optest.NewMemoryStore()
	agents := optest.NewAgents(mem)
	c := scenario(t, mem)
	c.Run(&v1alpha1.MinecraftServerList{}, &server.Reconciler{Client: c, APIReader: c, OperatorNamespace: optest.OperatorNamespace,
		Agents: optest.Keyring, AgentClient: agents, Events: &events.FakeRecorder{}, Network: optest.Network})
	c.Run(&v1alpha1.MinecraftBackupList{}, &backup.Reconciler{Client: c, APIReader: c, Agents: optest.Keyring, AgentClient: agents,
		OperatorNamespace: optest.OperatorNamespace, OperatorImage: "qumine/operator:test",
		Stores: func(context.Context, *v1alpha1.MinecraftBackupLocation) (backup.Bucket, error) { return mem, nil }})
	c.Fixtures("snap-class", true)
	loc := &v1alpha1.MinecraftBackupLocation{Name: "snapshots",
		Spec: v1alpha1.MinecraftBackupLocationSpec{Method: v1alpha1.BackupVolumeSnapshot}}
	c.MustCreate(loc)
	optest.Edit(c, &v1alpha1.MinecraftServerClass{Name: "snap-class"}, func(cl *v1alpha1.MinecraftServerClass) {
		cl.Spec.Backups.LocationName = v1alpha1.ObjectName(loc.Name)
	})
	c.Settle()
	c.Read(loc)
	if cond := meta.FindStatusCondition(loc.Status.Conditions, v1alpha1.BackupLocationConditionReady); cond == nil || cond.Status != metav1.ConditionFalse {
		t.Fatalf("the location is ready: conditions = %+v", loc.Status.Conditions)
	}

	srv := c.RunningServer("snap", "snap-class", nil)
	b := &v1alpha1.MinecraftBackup{Name: "snap-snap", Namespace: "games",
		Spec: v1alpha1.MinecraftBackupSpec{ServerName: "snap", ServerUID: v1alpha1.UID(srv.UID)}}
	c.MustCreate(b)
	c.Settle()
	b = c.Backup(optest.Key(b.Name))
	if cond := meta.FindStatusCondition(b.Status.Conditions, v1alpha1.BackupConditionSucceeded); b.Status.Phase != v1alpha1.OperationFailed ||
		cond == nil || cond.Reason != v1alpha1.BackupReasonUploadFailed {
		t.Fatalf("the backup does not fail: status = %+v", b.Status)
	}
	if cmds := agents.Sent(optest.Keyring.Token(srv)); optest.SavesLeftOff(cmds) {
		t.Errorf("the server's saves were left paused: %v", cmds)
	}
}
