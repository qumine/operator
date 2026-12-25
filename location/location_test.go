package location

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/kube"
	"github.com/qumine/operator/objectstore"
	"github.com/qumine/operator/optest"
	"github.com/qumine/operator/serverclass"
)

// vanishingStore loses every object right after its expiry was read, as a
// deletion racing the sweep does.
type vanishingStore struct{ *optest.MemoryStore }

func (s vanishingStore) Expiry(ctx context.Context, key string) (time.Time, error) {
	expiry, err := s.MemoryStore.Expiry(ctx, key)
	_ = s.Delete(ctx, key)
	return expiry, err
}

// An orphaned archive deleted while the sweep records its expiry is not a failed
// sweep.
func TestSweepSkipsArchivesDeletedMeanwhile(t *testing.T) {
	mem := optest.NewMemoryStore()
	orphan := "sweep/gone-ns/11111111-1111-4111-8111-111111111111/33333333-3333-4333-8333-333333333333"
	mem.Put(orphan, []byte("y"), "sha256:y")
	mem.SetModified(orphan, time.Now().Add(-48*time.Hour))
	loc := &v1alpha1.MinecraftBackupLocation{Spec: v1alpha1.MinecraftBackupLocationSpec{Method: v1alpha1.BackupObjectStore,
		ObjectStore: &v1alpha1.ObjectStoreLocation{Prefix: "sweep"}}}
	r := &Reconciler{Client: fakeClient()}
	if kept, err := r.sweep(t.Context(), loc, vanishingStore{mem}); err != nil || kept != 0 {
		t.Errorf("sweep = %d, %v; want nothing kept and no error", kept, err)
	}
}

// Changing a location's prefix leaves the archives under the earlier one.
// When their namespace terminates, the backups record their expiry
// and leave them to the sweep, which must still find them.
func TestSweepCoversEarlierPrefixes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		mem := optest.NewMemoryStore()
		loc := &v1alpha1.MinecraftBackupLocation{Name: "moved",
			Spec: v1alpha1.MinecraftBackupLocationSpec{Method: v1alpha1.BackupObjectStore,
				ObjectStore: &v1alpha1.ObjectStoreLocation{Bucket: "b", Prefix: "new"}}}
		b, _ := optest.BackupObjects()
		b.Finalizers = nil
		b.Status = v1alpha1.MinecraftBackupStatus{Phase: v1alpha1.OperationCompleted, LocationName: "moved", Method: v1alpha1.BackupObjectStore,
			ObjectStore: &v1alpha1.BackupObjectStatus{Key: "old/" + objectstore.OwnKey(b)}}
		mem.Put(b.Status.ObjectStore.Key, []byte("old world"), "sha256:x")
		mem.SetModified(b.Status.ObjectStore.Key, now.Add(-48*time.Hour))
		c := fakeClient(loc, b)
		r := &Reconciler{Client: c,
			Stores: func(context.Context, *v1alpha1.MinecraftBackupLocation) (Bucket, error) { return mem, nil }}
		sweep := func() {
			t.Helper()
			if _, err := r.Reconcile(t.Context(), reconcile.Request{Name: loc.Name}); err != nil {
				t.Fatal(err)
			}
		}
		sweep()
		// The namespace terminated: the backup recorded its archive's expiry and is gone.
		if err := c.Delete(t.Context(), b); err != nil {
			t.Fatal(err)
		}
		if err := mem.SetExpiry(t.Context(), b.Status.ObjectStore.Key, now.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(sweepInterval + time.Hour)
		sweep()
		if _, err := mem.Stat(t.Context(), b.Status.ObjectStore.Key); !errors.Is(err, objectstore.ErrNotFound) {
			t.Errorf("the expired archive under the earlier prefix was kept: %v", err)
		}
	})
}

// A class or location whose dependency cannot be read keeps its Ready
// condition and retries, instead of reporting the dependency missing
// until another event.
func TestReadinessFailsOnReadErrors(t *testing.T) {
	class := &v1alpha1.MinecraftServerClass{Name: "checked",
		Spec: v1alpha1.MinecraftServerClassSpec{CatalogName: "checked", Backups: &v1alpha1.ClassBackups{LocationName: "checked"}}}
	catalog := &v1alpha1.MinecraftRuntimeCatalog{Name: "checked"}
	loc := &v1alpha1.MinecraftBackupLocation{Name: "checked",
		Spec: v1alpha1.MinecraftBackupLocationSpec{Method: v1alpha1.BackupVolumeSnapshot, VolumeSnapshotClassName: new(v1alpha1.ObjectName("csi"))}}
	snapshotClass := &unstructured.Unstructured{}
	snapshotClass.SetGroupVersionKind(kube.VolumeSnapshotClassGVK)
	tests := []struct {
		name string
		r    reconcile.Reconciler
		obj  string
	}{
		{"class without its catalog", &serverclass.Reconciler{Client: failingReads(t, &v1alpha1.MinecraftRuntimeCatalog{}, class)}, class.Name},
		{"class without its location", &serverclass.Reconciler{Client: failingReads(t, &v1alpha1.MinecraftBackupLocation{}, class, catalog)}, class.Name},
		{"location without its snapshot class", &Reconciler{Client: failingReads(t, snapshotClass, loc)}, loc.Name},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := tt.r.Reconcile(t.Context(), reconcile.Request{Name: tt.obj}); !apierrors.IsServiceUnavailable(err) {
				t.Errorf("Reconcile = %v, want the read error", err)
			}
		})
	}
}

func TestBackupWatchKeepsArchivePrefixChanges(t *testing.T) {
	old, _ := optest.BackupObjects()
	old.ResourceVersion = "1"
	old.Status.LocationName = "store"
	old.Status.Phase = v1alpha1.OperationRunning
	old.Status.ObjectStore = &v1alpha1.BackupObjectStatus{Key: objectstore.OwnKey(old)}
	next := old.DeepCopy()
	next.ResourceVersion = "2"
	next.Status.Phase = v1alpha1.OperationCompleted
	next.Status.ObjectStore.Checksum = "sha256:example"
	update := event.UpdateEvent{ObjectOld: old, ObjectNew: next}
	if backupChanged(update) {
		t.Fatal("a checksum change alone should not recheck the bucket")
	}
	next.Status.ObjectStore.Key = "new/" + old.Status.ObjectStore.Key
	if !backupChanged(update) {
		t.Fatal("the location would miss a new prefix")
	}
	next.Status.ObjectStore.Key = old.Status.ObjectStore.Key
	next.Status.LocationName = "other"
	if !backupChanged(update) {
		t.Fatal("both locations need the membership change")
	}
}

// The location's own status writes bring no pass. Everything a pass acts on
// still does: the spec, the deletion, the finalizer that keeps a location in
// use, and the prefixes the sweep needs.
func TestLocationWatchOmitsStatusWrites(t *testing.T) {
	tests := []struct {
		name   string
		change func(*v1alpha1.MinecraftBackupLocation)
		want   bool
	}{
		{"status", func(l *v1alpha1.MinecraftBackupLocation) {
			setReady(l, metav1.ConditionFalse, v1alpha1.BackupLocationReasonBucketUnreachable, "read tcp 10.0.0.7:40001: connection reset by peer")
		}, false},
		{"spec", func(l *v1alpha1.MinecraftBackupLocation) { l.Generation++ }, true},
		{"deletion", func(l *v1alpha1.MinecraftBackupLocation) { l.DeletionTimestamp = new(metav1.Now()) }, true},
		{"finalizer removed", func(l *v1alpha1.MinecraftBackupLocation) { l.Finalizers = nil }, true},
		{"prefixes removed", func(l *v1alpha1.MinecraftBackupLocation) { delete(l.Annotations, annPrefixes) }, true},
		{"replaced", func(l *v1alpha1.MinecraftBackupLocation) { l.UID = "other" }, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			old := &v1alpha1.MinecraftBackupLocation{Name: "store", UID: "one", ResourceVersion: "1", Generation: 1,
				Finalizers: []string{locationFinalizer}, Annotations: map[string]string{annPrefixes: `["old"]`}}
			next := old.DeepCopy()
			next.ResourceVersion = "2"
			tt.change(next)
			if got := locationChanged(event.UpdateEvent{ObjectOld: old, ObjectNew: next}); got != tt.want {
				t.Errorf("locationChanged = %v, want %v", got, tt.want)
			}
		})
	}
}
