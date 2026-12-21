package backup

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/optest"
	"github.com/qumine/operator/queue"
	"github.com/qumine/operator/restore"
	"github.com/qumine/operator/server"
	"github.com/qumine/operator/workload"
)

// A backup that lands in a drain waits for the server to sleep: an agent
// capture would hold it up while the gateway turns players away as if it
// slept, and their wake requests would start it again right after.
func TestBackupWaitsForADrain(t *testing.T) {
	b, objs := backupObjects()
	sts := &appsv1.StatefulSet{Name: "publishing", Namespace: "games",
		Annotations: map[string]string{server.AnnotationDrainStarted: "2026-12-05T12:00:00Z"}}
	c := fakeClient(append(objs, sts, b)...)
	r := backupReconciler(c, optest.NewMemoryStore(), newFakeAgents())
	if _, err := r.reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key(b.Name)}); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(t.Context(), optest.Key(b.Name), b); err != nil {
		t.Fatal(err)
	}
	if c := meta.FindStatusCondition(b.Status.Conditions, v1alpha1.BackupConditionSucceeded); b.Status.Phase != v1alpha1.OperationPending ||
		c == nil || c.Message != "waiting for the server to start or stop" {
		t.Errorf("phase %s, conditions %+v; want Pending until the drain ends", b.Status.Phase, b.Status.Conditions)
	}
}

// The newest world format known decides what may open a world: a capture
// of a stopped volume records the volume's world, not a runtime applied
// while it stayed stopped, and a restore checks the world found in the
// archive even when the backup recorded an older one.
func TestNewestWorldFormatDecides(t *testing.T) {
	captures := []struct {
		name    string
		runtime *v1alpha1.RuntimeStatus // the server's
		world   string                  // the data version recorded on the volume, "" for no world
		want    int32                   // the recorded data version, 0 for no runtime
	}{
		{name: "a stopped volume with a newer world", world: "4200", want: 4200,
			runtime: &v1alpha1.RuntimeStatus{Type: v1alpha1.SoftwarePaper, Version: "1.21.4", Image: optest.PaperImage, DataVersion: 4189}},
		{name: "a runtime applied while the server stayed stopped", world: "4189", want: 4189,
			runtime: &v1alpha1.RuntimeStatus{Type: v1alpha1.SoftwarePaper, Version: "1.21.5", Image: "ghcr.io/qumine/runtime:paper-1.21.5", DataVersion: 4200}},
		// A restore of the backup records no world either, instead of one
		// no runtime saved.
		{name: "a stopped volume that records no world",
			runtime: &v1alpha1.RuntimeStatus{Type: v1alpha1.SoftwarePaper, Version: "1.21.4", Image: optest.PaperImage, DataVersion: 4189}},
	}
	for _, tt := range captures {
		t.Run(tt.name, func(t *testing.T) {
			b, objs := backupObjects()
			objs = slices.DeleteFunc(objs, func(o client.Object) bool { _, pod := o.(*corev1.Pod); return pod })
			srv := objs[0].(*v1alpha1.MinecraftServer)
			srv.Status.Runtime = tt.runtime
			for _, o := range objs {
				if loc, ok := o.(*v1alpha1.MinecraftBackupLocation); ok {
					loc.Spec = v1alpha1.MinecraftBackupLocationSpec{Method: v1alpha1.BackupVolumeSnapshot}
				}
			}
			pvc := workload.PersistentVolumeClaim(srv, resource.MustParse("10Gi"), nil)
			pvc.Annotations = map[string]string{workload.AnnotationDataInitializedTime: "2026-12-01T10:00:00Z"}
			if tt.world != "" {
				pvc.Annotations[workload.AnnotationWorldSoftwareType] = "Paper"
				pvc.Annotations[workload.AnnotationWorldDataVersion] = tt.world
			}
			c := fakeClient(append(objs, b, pvc)...)
			if _, err := backupReconciler(c, optest.NewMemoryStore(), newFakeAgents()).reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key(b.Name)}); err != nil {
				t.Fatal(err)
			}
			if err := c.Get(t.Context(), optest.Key(b.Name), b); err != nil {
				t.Fatal(err)
			}
			var want *v1alpha1.RuntimeStatus
			if tt.want != 0 {
				want = &v1alpha1.RuntimeStatus{Type: v1alpha1.SoftwarePaper, DataVersion: tt.want}
			}
			if rt := b.Status.Runtime; b.Status.Phase != v1alpha1.OperationRunning || !equality.Semantic.DeepEqual(rt, want) {
				t.Errorf("phase %s, recorded runtime %+v; want the volume's world, %+v", b.Status.Phase, rt, want)
			}
		})
	}
}

// One operation of a server runs at a time, also when two admissions read
// the queue before either started (a backup beside a restore would capture
// either volume of the switch). An admitted operation whose start failed
// keeps its turn when another sorts first, or each would wait for the other.
func TestOneOperationRunsAtATime(t *testing.T) {
	for _, failedStart := range []bool{false, true} {
		t.Run(fmt.Sprintf("failed start %v", failedStart), func(t *testing.T) {
			b, objs := backupObjects()
			srv := objs[0].(*v1alpha1.MinecraftServer)
			created := metav1.NewTime(time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC))
			b.CreationTimestamp = created
			rs := &v1alpha1.MinecraftRestore{
				Name: "publishing-restore", Namespace: "games", UID: "11111111-2222-4333-8444-555555555555",
				CreationTimestamp: created,
				Spec: v1alpha1.MinecraftRestoreSpec{ServerName: "publishing", ServerUID: v1alpha1.UID(srv.UID), SafetyBackup: new(false),
					Source: v1alpha1.DataSource{Archive: &v1alpha1.ArchiveSource{URL: "https://example.com/world.tar.zst",
						Checksum: v1alpha1.Checksum("sha256:" + strings.Repeat("b", 64))}}},
			}
			funcs := interceptor.Funcs{}
			if failedStart {
				funcs = optest.FailingStatusWrite()
			}
			c := fakeClientWith(funcs, append(objs, b)...)
			restores := &restore.Reconciler{Client: c, APIReader: c}
			reconcileRestore := func() {
				t.Helper()
				if _, err := restores.Reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key(rs.Name)}); err != nil {
					t.Fatal(err)
				}
			}
			mem := optest.NewMemoryStore()
			r := backupReconciler(c, mem, optest.NewAgents(mem))
			r.Stores = func(ctx context.Context, _ *v1alpha1.MinecraftBackupLocation) (Bucket, error) {
				if err := c.Create(ctx, rs.DeepCopy()); err == nil {
					reconcileRestore()
				}
				return mem, nil
			}
			for range 2 {
				if _, err := r.Reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key(b.Name)}); err != nil {
					t.Fatal(err)
				}
				reconcileRestore()
			}
			if err := c.Get(t.Context(), optest.Key(b.Name), b); err != nil {
				t.Fatal(err)
			}
			if err := c.Get(t.Context(), optest.Key(rs.Name), rs); err != nil {
				t.Fatal(err)
			}
			if b.Status.Phase != v1alpha1.OperationRunning || rs.Status.Phase == v1alpha1.OperationRunning {
				t.Errorf("backup %s, restore %s; want only the backup running", b.Status.Phase, rs.Status.Phase)
			}
		})
	}
}

func TestPodWatchOmitsHistoryButDeletionIncludesIt(t *testing.T) {
	b, _ := optest.BackupObjects()
	b.Status.Phase = v1alpha1.OperationRunning
	c := fakeClient(b)
	mapped := func(index string) int {
		return len(backupsOfServer(t.Context(), c, b.Namespace, string(b.Spec.ServerUID), index))
	}
	if mapped(unfinishedServerIndex) != 1 {
		t.Fatal("Pod changes must wake an active backup")
	}
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(b), b); err != nil {
		t.Fatal(err)
	}
	b.Status.Phase = v1alpha1.OperationCompleted
	if err := c.Status().Update(t.Context(), b); err != nil {
		t.Fatal(err)
	}
	if mapped(unfinishedServerIndex) != 0 || mapped(queue.ServerUIDIndex) != 1 {
		t.Fatal("only server deletion should requeue a completed backup")
	}
}
