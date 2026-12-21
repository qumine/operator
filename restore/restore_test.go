package restore

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	agentv1 "github.com/qumine/operator/api/agent/v1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
	runtimev1 "github.com/qumine/operator/api/runtime/v1"

	"github.com/qumine/operator/backup"
	"github.com/qumine/operator/job"
	"github.com/qumine/operator/kube"
	"github.com/qumine/operator/optest"
	"github.com/qumine/operator/queue"
	"github.com/qumine/operator/resolve"
	"github.com/qumine/operator/sandbox"
	"github.com/qumine/operator/server"
	"github.com/qumine/operator/workload"
)

// filledClaimUID is the UID of the volume restoreObjects' Job filled.
const filledClaimUID = "99999999-aaaa-4bbb-8ccc-dddddddddddd"

func reconcileRestore(t *testing.T, c client.Client, rs *v1alpha1.MinecraftRestore) {
	t.Helper()
	r := &Reconciler{Client: c, APIReader: c}
	if _, err := r.reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key(rs.Name)}); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(t.Context(), optest.Key(rs.Name), rs); err != nil {
		t.Fatal(err)
	}
}

// restoreObjects are a server and its running restore into a new volume
// whose Job succeeded: the state just before the commit.
func restoreObjects(t *testing.T) (*v1alpha1.MinecraftServer, *v1alpha1.MinecraftRestore, []client.Object) {
	t.Helper()
	srv := optest.NewServer("committing", "committing")
	srv.UID = "8f2b9a1e-4c3d-4e5f-9a6b-7c8d9e0f1a2b"
	srv.Status.Runtime = &v1alpha1.RuntimeStatus{Type: v1alpha1.SoftwarePaper, Version: "1.21.4", Image: optest.PaperImage, DataVersion: 4189}
	rs := &v1alpha1.MinecraftRestore{
		Name: "rollback", Namespace: "games", UID: "11111111-2222-4333-8444-555555555555",
		Finalizers: []string{restoreFinalizer},
		Spec: v1alpha1.MinecraftRestoreSpec{ServerName: "committing", ServerUID: v1alpha1.UID(srv.UID), SafetyBackup: new(false),
			Source: v1alpha1.DataSource{Archive: &v1alpha1.ArchiveSource{URL: "https://example.com/world.tar.zst",
				Checksum: v1alpha1.Checksum("sha256:" + strings.Repeat("b", 64))}}},
		Status: v1alpha1.MinecraftRestoreStatus{Phase: v1alpha1.OperationRunning},
	}
	volume := func(name string) *corev1.PersistentVolumeClaim {
		pvc := workload.PersistentVolumeClaim(srv, resource.MustParse("10Gi"), nil)
		pvc.Name = name
		pvc.Annotations = map[string]string{workload.AnnotationDataInitializedTime: "2026-12-01T10:00:00Z"}
		return pvc
	}
	restoreJob, jobPod := optest.FinishedJob("games", JobName(rs), string(rs.UID), agentv1.JobResult{Phase: agentv1.PhaseSucceeded,
		Restore: &agentv1.RestoreResult{World: agentv1.WorldInfo{SoftwareType: "Paper", DataVersion: 4189}}})
	class := &v1alpha1.MinecraftServerClass{Name: "committing", Spec: v1alpha1.MinecraftServerClassSpec{CatalogName: "committing"}}
	catalog := &v1alpha1.MinecraftRuntimeCatalog{Name: "committing",
		Spec: v1alpha1.MinecraftRuntimeCatalogSpec{Images: []v1alpha1.RuntimeImage{{Type: v1alpha1.SoftwarePaper, Version: "1.21.4", Image: optest.PaperImage, DataVersion: 4189}}}}
	restored := volume("committing-data-11111111")
	restored.UID = filledClaimUID
	restored.Labels[kube.LabelOperation] = string(rs.UID)
	restoreJob.Spec.Template.Annotations = map[string]string{job.AnnotationClaimUID: filledClaimUID}
	return srv, rs, []client.Object{srv, rs, class, catalog, volume("committing-data"), restored, restoreJob, jobPod, restoreHold(srv, rs.UID)}
}

// restoreHold simulates the server controller acknowledging this restore's
// exclusive access to the volume.
func restoreHold(srv *v1alpha1.MinecraftServer, uid types.UID) *networkingv1.NetworkPolicy {
	np := server.JobNetworkPolicy(srv, sandbox.NetworkOptions{})
	np.Annotations = map[string]string{queue.AnnotationRestoreHold: string(uid)}
	return np
}

// A restore deleted after it switched the StatefulSet but before it
// recorded the commit must keep the volume the server now runs on, even
// when the cache still shows the StatefulSet before the switch.
func TestRestoreRollbackReadsTheCommitPoint(t *testing.T) {
	srv, rs, objs := restoreObjects(t)
	sts := func(volume string) *appsv1.StatefulSet {
		return optest.ServerStatefulSet(srv, volume)
	}
	cached := fakeClient(append(objs, sts(""))...)
	fresh := fakeClient(append(objs, sts("committing-data-11111111"))...)
	if err := cached.Delete(t.Context(), rs); err != nil {
		t.Fatal(err)
	}
	r := &Reconciler{Client: cached, APIReader: fresh}
	if _, err := r.reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key(rs.Name)}); err != nil {
		t.Fatal(err)
	}
	if !optest.VolumeExists(t, cached, "committing-data-11111111") {
		t.Error("the rollback deleted the volume the server was switched to")
	}
}

// A restore copied from a completed one (kubectl get -o yaml, renamed)
// keeps its metadata, not its status: it restores, and never completes on
// what the original's metadata says.
func TestCopiedRestoreRestores(t *testing.T) {
	srv, rs, objs := restoreObjects(t)
	rs.Annotations = map[string]string{"qumine.io/restore-committed": "2026-12-05T10:00:00Z"}
	rs.Status = v1alpha1.MinecraftRestoreStatus{}
	objs = slices.DeleteFunc(optest.WithoutJob(objs), func(o client.Object) bool { return o.GetName() == "committing-data-11111111" })
	c := fakeClient(append(objs, optest.ServerStatefulSet(srv, "committing-data"))...)
	reconcileRestore(t, c, rs)
	if rs.Status.Phase != v1alpha1.OperationRunning {
		t.Errorf("phase %s %+v, want Running", rs.Status.Phase, rs.Status.Conditions)
	}
}

// A restore writes only into a volume the operator created for it: a claim
// its metadata names, or a new one standing in for the filled volume, is
// never filled, recorded or switched in, which would overwrite the server's
// data or replace it by an empty volume. Nor is one its Job failed to fill.
func TestRestoreWritesOnlyIntoItsOwnVolume(t *testing.T) {
	objects := func(t *testing.T, withJob bool, mutate func(rs *v1alpha1.MinecraftRestore, restored *corev1.PersistentVolumeClaim) []client.Object) (*v1alpha1.MinecraftRestore, client.Client) {
		srv, rs, objs := restoreObjects(t)
		if !withJob {
			objs = optest.WithoutJob(objs)
		}
		var restored *corev1.PersistentVolumeClaim
		objs = slices.DeleteFunc(objs, func(o client.Object) bool {
			if pvc, ok := o.(*corev1.PersistentVolumeClaim); ok && pvc.Name == "committing-data-11111111" {
				restored = pvc
				return true
			}
			return false
		})
		objs = append(objs, optest.ServerStatefulSet(srv, "committing-data"))
		return rs, fakeClient(append(objs, mutate(rs, restored)...)...)
	}
	drive := func(t *testing.T, c client.Client, rs *v1alpha1.MinecraftRestore) {
		t.Helper()
		r := &Reconciler{Client: c, APIReader: c}
		for range 3 {
			if _, err := r.reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key(rs.Name)}); err != nil {
				t.Fatal(err)
			}
		}
		if err := c.Get(t.Context(), optest.Key(rs.Name), rs); err != nil {
			t.Fatal(err)
		}
	}
	// untouched checks that the server still runs on its volume and that no
	// Job of the restore mounts it.
	untouched := func(t *testing.T, c client.Client, rs *v1alpha1.MinecraftRestore) {
		t.Helper()
		var sts appsv1.StatefulSet
		if err := c.Get(t.Context(), optest.Key("committing"), &sts); err != nil {
			t.Fatal(err)
		}
		if v := sts.Annotations[workload.AnnotationVolume]; v != "committing-data" || !optest.VolumeExists(t, c, "committing-data") {
			t.Errorf("active volume %q, original kept %v", v, optest.VolumeExists(t, c, "committing-data"))
		}
		var restoreJob batchv1.Job
		if err := c.Get(t.Context(), optest.Key(JobName(rs)), &restoreJob); err == nil && restoreJob.Spec.Template.Spec.Volumes[0].PersistentVolumeClaim.ClaimName == "committing-data" {
			t.Error("the restore Job writes into the server's volume")
		}
	}

	t.Run("a forged claim annotation", func(t *testing.T) {
		rs, c := objects(t, false, func(rs *v1alpha1.MinecraftRestore, _ *corev1.PersistentVolumeClaim) []client.Object {
			rs.Annotations = map[string]string{"qumine.io/restore-claim": "committing-data"}
			return nil
		})
		drive(t, c, rs)
		untouched(t, c, rs)
		var restoreJob batchv1.Job
		if err := c.Get(t.Context(), optest.Key(JobName(rs)), &restoreJob); err != nil {
			t.Fatal(err)
		}
		if claim := restoreJob.Spec.Template.Spec.Volumes[0].PersistentVolumeClaim.ClaimName; claim != "committing-data-11111111" {
			t.Errorf("the restore Job mounts %s", claim)
		}
		srv, _, _ := restoreObjects(t)
		optest.PlacedLikeTheServer(t, srv, &restoreJob)
	})
	t.Run("a volume not created for the restore", func(t *testing.T) {
		rs, c := objects(t, false, func(_ *v1alpha1.MinecraftRestore, restored *corev1.PersistentVolumeClaim) []client.Object {
			delete(restored.Labels, kube.LabelOperation)
			return []client.Object{restored}
		})
		drive(t, c, rs)
		untouched(t, c, rs)
		if rs.Status.Phase != v1alpha1.OperationFailed || !optest.VolumeExists(t, c, "committing-data-11111111") {
			t.Errorf("phase %s, the other volume kept %v", rs.Status.Phase, optest.VolumeExists(t, c, "committing-data-11111111"))
		}
	})
	t.Run("a volume of the same name and labels standing in for the filled one", func(t *testing.T) {
		rs, c := objects(t, true, func(_ *v1alpha1.MinecraftRestore, restored *corev1.PersistentVolumeClaim) []client.Object {
			restored.UID = "eeeeeeee-ffff-4000-8111-222222222222"
			restored.Annotations = nil
			return []client.Object{restored}
		})
		drive(t, c, rs)
		untouched(t, c, rs)
		if rs.Status.Phase != v1alpha1.OperationFailed {
			t.Errorf("phase %s: %+v", rs.Status.Phase, rs.Status.Conditions)
		}
	})
	t.Run("a Job that completed with a failed result", func(t *testing.T) {
		rs, c := objects(t, false, func(rs *v1alpha1.MinecraftRestore, restored *corev1.PersistentVolumeClaim) []client.Object {
			restoreJob, pod := optest.FinishedJob("games", JobName(rs), string(rs.UID), agentv1.JobResult{Phase: agentv1.PhaseFailed, Message: "extracting: unexpected EOF",
				Restore: &agentv1.RestoreResult{World: agentv1.WorldInfo{SoftwareType: "Paper", DataVersion: 4189}}})
			restoreJob.Spec.Template.Annotations = map[string]string{job.AnnotationClaimUID: filledClaimUID}
			return []client.Object{restored, restoreJob, pod}
		})
		drive(t, c, rs)
		untouched(t, c, rs)
		if rs.Status.Phase != v1alpha1.OperationFailed {
			t.Errorf("phase %s: %+v", rs.Status.Phase, rs.Status.Conditions)
		}
	})
	t.Run("a volume deleted after its Job filled it", func(t *testing.T) {
		rs, c := objects(t, true, func(*v1alpha1.MinecraftRestore, *corev1.PersistentVolumeClaim) []client.Object { return nil })
		drive(t, c, rs)
		untouched(t, c, rs)
		if rs.Status.Phase != v1alpha1.OperationFailed {
			t.Errorf("phase %s: %+v", rs.Status.Phase, rs.Status.Conditions)
		}
	})
}

// The commit point decides how a restore whose backup is deleted ends:
// before it, the restore fails and leaves no volume, Job or Secret (which
// holds a download URL); after it, the server runs on the restored data,
// and a lost record of the commit must not turn that into a failure.
func TestRestoreSourceGone(t *testing.T) {
	objects := func(t *testing.T, switched bool) (*v1alpha1.MinecraftRestore, client.Client) {
		srv, rs, objs := restoreObjects(t)
		rs.Spec.Source = v1alpha1.DataSource{Backup: &v1alpha1.LocalBackupReference{Name: "expired", UID: "44444444-5555-4666-8777-888888888888"}}
		active := "committing-data"
		if switched {
			active = "committing-data-11111111"
		}
		secret := &corev1.Secret{Namespace: "games", Name: JobName(rs)}
		return rs, fakeClient(append(objs, optest.ServerStatefulSet(srv, active), secret)...)
	}
	exists := func(t *testing.T, c client.Client, obj client.Object) bool {
		t.Helper()
		err := c.Get(t.Context(), client.ObjectKeyFromObject(obj), obj)
		if err != nil && !apierrors.IsNotFound(err) {
			t.Fatal(err)
		}
		return err == nil
	}

	t.Run("before the commit", func(t *testing.T) {
		rs, c := objects(t, false)
		reconcileRestore(t, c, rs)
		if rs.Status.Phase != v1alpha1.OperationFailed || !optest.VolumeExists(t, c, "committing-data") {
			t.Fatalf("phase %s, original kept %v", rs.Status.Phase, optest.VolumeExists(t, c, "committing-data"))
		}
		restoreJob := &batchv1.Job{Namespace: "games", Name: JobName(rs)}
		secret := &corev1.Secret{Namespace: "games", Name: JobName(rs)}
		if optest.VolumeExists(t, c, "committing-data-11111111") || exists(t, c, restoreJob) || exists(t, c, secret) {
			t.Errorf("left behind: volume %v, Job %v, Secret %v", optest.VolumeExists(t, c, "committing-data-11111111"), exists(t, c, restoreJob), exists(t, c, secret))
		}
	})
	t.Run("after the commit", func(t *testing.T) {
		rs, c := objects(t, true)
		reconcileRestore(t, c, rs)
		if rs.Status.Phase != v1alpha1.OperationCompleted || !optest.VolumeExists(t, c, "committing-data-11111111") || optest.VolumeExists(t, c, "committing-data") {
			t.Errorf("phase %s %+v, restored kept %v, replaced kept %v", rs.Status.Phase, rs.Status.Conditions,
				optest.VolumeExists(t, c, "committing-data-11111111"), optest.VolumeExists(t, c, "committing-data"))
		}
	})
}

// Replacing a volume commits only by switching the StatefulSet; without
// one the restore fails and the server keeps its data.
func TestRestoreReplacementNeedsTheStatefulSet(t *testing.T) {
	_, rs, objs := restoreObjects(t)
	c := fakeClient(objs...)
	reconcileRestore(t, c, rs)
	if rs.Status.Phase != v1alpha1.OperationFailed || !optest.VolumeExists(t, c, "committing-data") {
		t.Errorf("phase %s, original volume kept %v", rs.Status.Phase, optest.VolumeExists(t, c, "committing-data"))
	}
}

// A failed restore ends with the reason it failed for, also when its
// Failed write conflicts: its rollback deleted its volume by then, which
// the next pass must not take for a volume deleted during the restore.
func TestFailedRestoreKeepsItsReason(t *testing.T) {
	srv, rs, objs := restoreObjects(t)
	restoreJob, pod := optest.FinishedJob("games", JobName(rs), string(rs.UID), agentv1.JobResult{Phase: agentv1.PhaseSucceeded,
		Restore: &agentv1.RestoreResult{World: agentv1.WorldInfo{SoftwareType: "Fabric", DataVersion: 4189}}})
	restoreJob.Spec.Template.Annotations = map[string]string{job.AnnotationClaimUID: filledClaimUID}
	objs = optest.WithoutJob(objs)
	for _, o := range objs {
		if o.GetName() == "committing-data-11111111" {
			// The Job's Pod still mounts it, so its deletion waits.
			o.SetFinalizers([]string{"kubernetes.io/pvc-protection"})
		}
	}
	var conflicted bool
	c := fakeClientWith(interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
		if rs, ok := obj.(*v1alpha1.MinecraftRestore); ok && rs.Status.Phase == v1alpha1.OperationFailed && !conflicted {
			conflicted = true
			return apierrors.NewConflict(schema.GroupResource{Group: v1alpha1.GroupName, Resource: "minecraftrestores"}, rs.Name, errors.New("modified"))
		}
		return c.SubResource(sub).Update(ctx, obj, opts...)
	}}, append(objs, restoreJob, pod, optest.ServerStatefulSet(srv, "committing-data"))...)
	r := &Reconciler{Client: c, APIReader: c}
	for range 2 {
		if _, err := r.Reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key(rs.Name)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Get(t.Context(), optest.Key(rs.Name), rs); err != nil {
		t.Fatal(err)
	}
	if cond := meta.FindStatusCondition(rs.Status.Conditions, v1alpha1.RestoreConditionSucceeded); !conflicted ||
		rs.Status.Phase != v1alpha1.OperationFailed || cond == nil || cond.Reason != v1alpha1.RestoreReasonIncompatibleSoftware {
		t.Errorf("phase %s %+v, want Failed with IncompatibleSoftware", rs.Status.Phase, rs.Status.Conditions)
	}
}

// The newest world format known decides what may open a world: a capture
// of a stopped volume records the volume's world, not a runtime applied
// while it stayed stopped, and a restore checks the world found in the
// archive even when the backup recorded an older one.
func TestNewestWorldFormatDecides(t *testing.T) {
	t.Run("a restore from a backup that recorded an older world", func(t *testing.T) {
		srv, rs, objs := restoreObjects(t)
		b := &v1alpha1.MinecraftBackup{Name: "committing-held", Namespace: "games", UID: "44444444-5555-4666-8777-888888888888",
			Spec:   v1alpha1.MinecraftBackupSpec{ServerName: "committing", ServerUID: v1alpha1.UID(srv.UID)},
			Status: v1alpha1.MinecraftBackupStatus{Phase: v1alpha1.OperationCompleted, Method: v1alpha1.BackupObjectStore, Runtime: srv.Status.Runtime}}
		rs.Spec.Source = v1alpha1.DataSource{Backup: &v1alpha1.LocalBackupReference{Name: v1alpha1.ObjectName(b.Name), UID: v1alpha1.UID(b.UID)}}
		restoreJob, pod := optest.FinishedJob("games", JobName(rs), string(rs.UID), agentv1.JobResult{Phase: agentv1.PhaseSucceeded,
			Restore: &agentv1.RestoreResult{World: agentv1.WorldInfo{SoftwareType: "Paper", DataVersion: 4200}}})
		restoreJob.Spec.Template.Annotations = map[string]string{job.AnnotationClaimUID: filledClaimUID}
		sts := optest.ServerStatefulSet(srv, "committing-data")
		c := fakeClient(append(optest.WithoutJob(objs), b, restoreJob, pod, sts)...)
		reconcileRestore(t, c, rs)
		if c := meta.FindStatusCondition(rs.Status.Conditions, v1alpha1.RestoreConditionSucceeded); c == nil || c.Reason != v1alpha1.RestoreReasonDowngradeRejected {
			t.Errorf("restore phase %s %+v, want DowngradeRejected", rs.Status.Phase, rs.Status.Conditions)
		}
		if err := c.Get(t.Context(), optest.Key("committing"), sts); err != nil {
			t.Fatal(err)
		}
		if v := sts.Annotations[workload.AnnotationVolume]; v != "committing-data" || !optest.VolumeExists(t, c, "committing-data") {
			t.Errorf("active volume %q, original kept %v", v, optest.VolumeExists(t, c, "committing-data"))
		}
	})
}

// A restore checks its world against the runtime the server starts on it,
// not only spec.software: while a deprecated version is held back, the
// runtime the server ran must open the restored world too, or the restore
// fails and the server keeps its volume. That configuration is read live,
// as the StatefulSet that names it is.
func TestRestoreChecksTheRuntimeTheServerStarts(t *testing.T) {
	srv, rs, objs := restoreObjects(t)
	srv.Spec.Software.Version = "1.21.5"
	for _, o := range objs {
		if catalog, ok := o.(*v1alpha1.MinecraftRuntimeCatalog); ok {
			catalog.Spec.Images = append(catalog.Spec.Images,
				v1alpha1.RuntimeImage{Type: v1alpha1.SoftwarePaper, Version: "1.21.5", Image: optest.OlderPaper, DataVersion: 4300, Deprecated: true})
		}
	}
	restoreJob, pod := optest.FinishedJob("games", JobName(rs), string(rs.UID), agentv1.JobResult{Phase: agentv1.PhaseSucceeded,
		Restore: &agentv1.RestoreResult{World: agentv1.WorldInfo{SoftwareType: "Paper", DataVersion: 4200}}})
	restoreJob.Spec.Template.Annotations = map[string]string{job.AnnotationClaimUID: filledClaimUID}
	applied := &resolve.Applied{
		Runtime: runtimev1.Runtime{Type: runtimev1.SoftwarePaper, Version: "1.21.4", Image: srv.Status.Runtime.Image, DataVersion: srv.Status.Runtime.DataVersion},
		Server:  runtimev1.ServerConfig{Software: runtimev1.Software{Type: runtimev1.SoftwarePaper, Version: "1.21.4"}}}
	cm, err := server.ConfigMap(srv, applied, applied.Hash())
	if err != nil {
		t.Fatal(err)
	}
	sts := optest.ServerStatefulSet(srv, "committing-data")
	sts.Spec.Template.Annotations = map[string]string{server.AnnotationConfigHash: applied.Hash()}
	objs = append(optest.WithoutJob(objs), restoreJob, pod, sts)
	c := fakeClient(objs...)
	r := &Reconciler{Client: c, APIReader: fakeClient(append(objs, cm)...)}
	if _, err := r.reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key(rs.Name)}); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(t.Context(), optest.Key(rs.Name), rs); err != nil {
		t.Fatal(err)
	}
	if c := meta.FindStatusCondition(rs.Status.Conditions, v1alpha1.RestoreConditionSucceeded); c == nil || c.Reason != v1alpha1.RestoreReasonDowngradeRejected {
		t.Errorf("restore phase %s %+v, want DowngradeRejected", rs.Status.Phase, rs.Status.Conditions)
	}
	if err := c.Get(t.Context(), optest.Key("committing"), sts); err != nil {
		t.Fatal(err)
	}
	if v := sts.Annotations[workload.AnnotationVolume]; v != "committing-data" || !optest.VolumeExists(t, c, "committing-data") {
		t.Errorf("active volume %q, original kept %v", v, optest.VolumeExists(t, c, "committing-data"))
	}
}

// A restore works only under the server controller's hold for it, or its
// Job could run without the Jobs' NetworkPolicy or beside a starting
// server, and commits only while uncached reads show nothing on the
// server's volumes: a Pod would keep using the one that is then deleted.
func TestRestoreWaitsForTheServersHold(t *testing.T) {
	drive := func(t *testing.T, cached, fresh client.Client, rs *v1alpha1.MinecraftRestore) {
		t.Helper()
		r := &Reconciler{Client: cached, APIReader: fresh}
		for range 3 {
			if _, err := r.reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key(rs.Name)}); err != nil {
				t.Fatal(err)
			}
		}
		if err := cached.Get(t.Context(), optest.Key(rs.Name), rs); err != nil {
			t.Fatal(err)
		}
	}
	for _, hold := range []types.UID{"", "99999999-2222-4333-8444-555555555555"} {
		t.Run(fmt.Sprintf("hold for %q", hold), func(t *testing.T) {
			srv, rs, objs := restoreObjects(t)
			objs = slices.DeleteFunc(optest.WithoutJob(objs), func(o client.Object) bool {
				_, np := o.(*networkingv1.NetworkPolicy)
				return np || o.GetName() == "committing-data-11111111"
			})
			objs = append(objs, optest.ServerStatefulSet(srv, "committing-data"))
			if hold != "" {
				objs = append(objs, restoreHold(srv, hold))
			}
			c := fakeClient(objs...)
			drive(t, c, c, rs)
			if err := c.Get(t.Context(), optest.Key(JobName(rs)), &batchv1.Job{}); !apierrors.IsNotFound(err) || optest.VolumeExists(t, c, "committing-data-11111111") {
				t.Errorf("the restore worked before its hold: Job %v, volume %v", err, optest.VolumeExists(t, c, "committing-data-11111111"))
			}
		})
	}

	srv, _, _ := restoreObjects(t)
	running := &corev1.Pod{Name: "committing-0", Namespace: "games",
		Labels: map[string]string{v1alpha1.LabelServerUID: string(srv.UID), kube.LabelComponent: "server"}}
	files := workload.FilesPod(srv, "committing-data", &corev1.PodSpec{})
	tests := []struct {
		name     string
		replicas int32
		cached   []client.Object
		fresh    []client.Object
	}{
		{name: "a StatefulSet that wants a replica", replicas: 1},
		{name: "a server Pod the cache does not show", fresh: []client.Object{running}},
		{name: "a files Pod", cached: []client.Object{files.DeepCopy()}, fresh: []client.Object{files.DeepCopy()}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, rs, objs := restoreObjects(t)
			sts := optest.ServerStatefulSet(srv, "committing-data")
			sts.Spec.Replicas = new(tt.replicas)
			objs = append(objs, sts)
			cached := fakeClient(append(slices.Clone(objs), tt.cached...)...)
			fresh := fakeClient(append(objs, tt.fresh...)...)
			drive(t, cached, fresh, rs)
			if err := cached.Get(t.Context(), optest.Key("committing"), sts); err != nil {
				t.Fatal(err)
			}
			if v := sts.Annotations[workload.AnnotationVolume]; v != "committing-data" || !optest.VolumeExists(t, cached, "committing-data") || rs.Status.Phase != v1alpha1.OperationRunning {
				t.Errorf("active volume %q, original kept %v, phase %s", v, optest.VolumeExists(t, cached, "committing-data"), rs.Status.Phase)
			}
		})
	}
	t.Run("a held server whose Pod the cache does not show", func(t *testing.T) {
		srv, rs, objs := restoreObjects(t)
		objs = append(optest.WithoutJob(objs), optest.ServerStatefulSet(srv, "committing-data"))
		cached := fakeClient(slices.Clone(objs)...)
		fresh := fakeClient(append(objs, running)...)
		drive(t, cached, fresh, rs)
		if err := cached.Get(t.Context(), optest.Key(JobName(rs)), &batchv1.Job{}); !apierrors.IsNotFound(err) {
			t.Errorf("the restore Job started next to the server's Pod: %v", err)
		}
	})
}

// A deleting server is never held for a restore, so a restore that has not
// committed fails and rolls back instead of waiting: the final backup waits
// behind it in the queue and the server's deletion behind the final backup.
// The final backup then captures the volume the server ran on.
func TestDeletingServerFailsItsRestore(t *testing.T) {
	srv, rs, objs := restoreObjects(t)
	srv.Finalizers, srv.DeletionTimestamp = []string{server.Finalizer}, new(metav1.Now())
	objs = slices.DeleteFunc(optest.WithoutJob(objs), func(o client.Object) bool {
		_, np := o.(*networkingv1.NetworkPolicy)
		return np || o.GetName() == "committing-data-11111111"
	})
	for _, o := range objs {
		if class, ok := o.(*v1alpha1.MinecraftServerClass); ok {
			class.Spec.Backups = &v1alpha1.ClassBackups{LocationName: "committing"}
		}
	}
	loc := &v1alpha1.MinecraftBackupLocation{Name: "committing",
		Spec: v1alpha1.MinecraftBackupLocationSpec{Method: v1alpha1.BackupObjectStore, ObjectStore: &v1alpha1.ObjectStoreLocation{Bucket: "b"}}}
	// The API server assigns UIDs, which the fake client does not.
	withUIDs := interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
		if obj.GetUID() == "" {
			obj.SetUID(uuid.NewUUID())
		}
		return c.Create(ctx, obj, opts...)
	}}
	c := fakeClientWith(withUIDs, append(objs, loc, optest.ServerStatefulSet(srv, "committing-data"))...)
	servers := &server.Reconciler{Client: c, APIReader: c, Events: events.NewFakeRecorder(10)}
	restores := &Reconciler{Client: c, APIReader: c}
	store := optest.NewMemoryStore()
	backups := backupReconciler(c, store, optest.NewAgents(store))
	final := optest.Key(server.FinalBackupName(srv))
	for range 5 {
		if _, err := servers.Reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key(srv.Name)}); err != nil {
			t.Fatal(err)
		}
		if _, err := restores.reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key(rs.Name)}); err != nil {
			t.Fatal(err)
		}
		if _, err := backups.Reconcile(t.Context(), reconcile.Request{NamespacedName: final}); client.IgnoreNotFound(err) != nil {
			t.Fatal(err)
		}
	}
	if err := c.Get(t.Context(), optest.Key(rs.Name), rs); err != nil {
		t.Fatal(err)
	}
	if c := meta.FindStatusCondition(rs.Status.Conditions, v1alpha1.RestoreConditionSucceeded); rs.Status.Phase != v1alpha1.OperationFailed ||
		c == nil || c.Reason != v1alpha1.RestoreReasonServerNotFound {
		t.Errorf("restore phase %s %+v, want Failed: ServerNotFound", rs.Status.Phase, rs.Status.Conditions)
	}
	b := optest.GetBackupFrom(t, c, final)
	if b.Status.Phase != v1alpha1.OperationRunning || !optest.VolumeExists(t, c, "committing-data") {
		t.Errorf("final backup phase %s %+v, volume kept %v; want it to capture the server's volume", b.Status.Phase, b.Status.Conditions,
			optest.VolumeExists(t, c, "committing-data"))
	}
}

// A restore whose backup lost its location fails without leaving its new
// volume behind.
func TestRestoreWithoutTheBackupsLocationDiscardsItsVolume(t *testing.T) {
	srv, rs, objs := restoreObjects(t)
	b := &v1alpha1.MinecraftBackup{Name: "committing-old", Namespace: "games", UID: "44444444-5555-4666-8777-888888888888",
		Spec: v1alpha1.MinecraftBackupSpec{ServerName: "committing", ServerUID: v1alpha1.UID(srv.UID)},
		Status: v1alpha1.MinecraftBackupStatus{Phase: v1alpha1.OperationCompleted, LocationName: "gone", Method: v1alpha1.BackupObjectStore,
			ObjectStore: &v1alpha1.BackupObjectStatus{Key: "games/" + string(srv.UID) + "/44444444-5555-4666-8777-888888888888"}}}
	rs.Spec.Source = v1alpha1.DataSource{Backup: &v1alpha1.LocalBackupReference{Name: v1alpha1.ObjectName(b.Name), UID: v1alpha1.UID(b.UID)}}
	c := fakeClient(append(optest.WithoutJob(objs), b, optest.ServerStatefulSet(srv, ""))...)
	reconcileRestore(t, c, rs)
	if c := meta.FindStatusCondition(rs.Status.Conditions, v1alpha1.RestoreConditionSucceeded); c == nil || c.Reason != v1alpha1.RestoreReasonNoBackupLocation {
		t.Fatalf("restore status = %+v", rs.Status)
	}
	if optest.VolumeExists(t, c, "committing-data-11111111") || !optest.VolumeExists(t, c, "committing-data") {
		t.Errorf("restore volume kept %v, original kept %v", optest.VolumeExists(t, c, "committing-data-11111111"), optest.VolumeExists(t, c, "committing-data"))
	}
}

// A server's first volume is committed by recording its world on it, not
// by its name. Until then a failed or cancelled restore (a bootstrap, say)
// deletes it, so neither a retry nor a normal start inherits partial data,
// and a retry that had to pick another name still commits.
func TestFirstVolumeRestores(t *testing.T) {
	// objects are a server that never ran and its restore into claim,
	// whose Job finished.
	objects := func(t *testing.T, claim string, succeeded bool) (*v1alpha1.MinecraftRestore, client.Client) {
		srv, rs, objs := restoreObjects(t)
		pvc := workload.PersistentVolumeClaim(srv, resource.MustParse("10Gi"), nil)
		pvc.Name, pvc.UID = claim, filledClaimUID
		pvc.Labels[kube.LabelOperation] = string(rs.UID)
		restoreJob, pod := optest.FinishedJob("games", JobName(rs), string(rs.UID), agentv1.JobResult{Phase: agentv1.PhaseSucceeded,
			Restore: &agentv1.RestoreResult{World: agentv1.WorldInfo{SoftwareType: "Paper", DataVersion: 4189}}})
		restoreJob.Spec.Template.Annotations = map[string]string{job.AnnotationClaimUID: filledClaimUID}
		if !succeeded {
			restoreJob.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
		}
		objs = slices.DeleteFunc(optest.WithoutJob(objs), func(o client.Object) bool { _, ok := o.(*corev1.PersistentVolumeClaim); return ok })
		c := fakeClient(append(objs, pvc, restoreJob, pod)...)
		return rs, c
	}

	t.Run("a failed restore deletes the volume", func(t *testing.T) {
		rs, c := objects(t, "committing-data", false)
		reconcileRestore(t, c, rs)
		if rs.Status.Phase != v1alpha1.OperationFailed || optest.VolumeExists(t, c, "committing-data") {
			t.Errorf("phase %s, volume kept %v", rs.Status.Phase, optest.VolumeExists(t, c, "committing-data"))
		}
	})
	t.Run("a cancelled restore deletes the volume", func(t *testing.T) {
		rs, c := objects(t, "committing-data", true)
		if err := c.Delete(t.Context(), rs); err != nil {
			t.Fatal(err)
		}
		r := &Reconciler{Client: c, APIReader: c}
		if _, err := r.reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key(rs.Name)}); err != nil {
			t.Fatal(err)
		}
		if optest.VolumeExists(t, c, "committing-data") {
			t.Error("the uncommitted volume was kept")
		}
	})
	t.Run("a retry under another name commits", func(t *testing.T) {
		rs, c := objects(t, "committing-data-11111111", true)
		reconcileRestore(t, c, rs)
		if rs.Status.Phase != v1alpha1.OperationCompleted || !optest.VolumeExists(t, c, "committing-data-11111111") {
			t.Errorf("phase %s %+v, volume kept %v", rs.Status.Phase, rs.Status.Conditions, optest.VolumeExists(t, c, "committing-data-11111111"))
		}
	})
	// An earlier attempt to provision the server left its default volume,
	// which the server selects over a restored one beside it: the restore
	// fails before its commit and keeps that volume.
	t.Run("a volume the server would select instead", func(t *testing.T) {
		rs, c := objects(t, "committing-data-11111111", true)
		srv := &v1alpha1.MinecraftServer{}
		if err := c.Get(t.Context(), optest.Key("committing"), srv); err != nil {
			t.Fatal(err)
		}
		if err := c.Create(t.Context(), workload.PersistentVolumeClaim(srv, resource.MustParse("10Gi"), nil)); err != nil {
			t.Fatal(err)
		}
		reconcileRestore(t, c, rs)
		cond := meta.FindStatusCondition(rs.Status.Conditions, v1alpha1.RestoreConditionSucceeded)
		if rs.Status.Phase != v1alpha1.OperationFailed || cond == nil || cond.Reason != v1alpha1.RestoreReasonServerNotFound ||
			!optest.VolumeExists(t, c, "committing-data") {
			t.Errorf("phase %s %+v, its default volume kept %v; want ServerNotFound", rs.Status.Phase, rs.Status.Conditions, optest.VolumeExists(t, c, "committing-data"))
		}
	})
}

// A restore from a VolumeSnapshot commits only once the restored volume is
// bound: storage that binds on first use provisions it only for a Pod, and
// a snapshot that is gone or replaced must never leave the server on a
// volume that cannot be provisioned.
func TestSnapshotRestoreWaitsForTheVolume(t *testing.T) {
	const snapUID = "55555555-6666-4777-8888-999999999999"
	srv, _, _ := restoreObjects(t)
	objects := func(t *testing.T, snap *unstructured.Unstructured, mutate func(*corev1.PersistentVolumeClaim)) (*v1alpha1.MinecraftRestore, client.Client) {
		srv, rs, objs := restoreObjects(t)
		b := &v1alpha1.MinecraftBackup{Name: "committing-snap", Namespace: "games", UID: "44444444-5555-4666-8777-888888888888",
			Spec: v1alpha1.MinecraftBackupSpec{ServerName: "committing", ServerUID: v1alpha1.UID(srv.UID)},
			Status: v1alpha1.MinecraftBackupStatus{Phase: v1alpha1.OperationCompleted, Method: v1alpha1.BackupVolumeSnapshot,
				VolumeSnapshot: &v1alpha1.VolumeSnapshotReference{Name: "committing-snap", UID: snapUID}, Runtime: srv.Status.Runtime}}
		rs.Spec.Source = v1alpha1.DataSource{Backup: &v1alpha1.LocalBackupReference{Name: v1alpha1.ObjectName(b.Name), UID: v1alpha1.UID(b.UID)}}
		sts := optest.ServerStatefulSet(srv, "committing-data")
		objs = slices.DeleteFunc(optest.WithoutJob(objs), func(o client.Object) bool { return o.GetName() == "committing-data-11111111" })
		pvc := workload.PersistentVolumeClaim(srv, resource.MustParse("10Gi"), nil)
		pvc.Name = "committing-data-11111111"
		pvc.Labels[kube.LabelOperation] = string(rs.UID)
		pvc.Spec.DataSource = &corev1.TypedLocalObjectReference{APIGroup: new(kube.VolumeSnapshotGVK.Group), Kind: kube.VolumeSnapshotGVK.Kind, Name: "committing-snap"}
		if mutate != nil {
			mutate(pvc)
		}
		return rs, snapshotClient(append(objs, b, sts, pvc, snap)...)
	}
	activeVolume := func(t *testing.T, c client.Client) string {
		var sts appsv1.StatefulSet
		if err := c.Get(t.Context(), optest.Key("committing"), &sts); err != nil {
			t.Fatal(err)
		}
		return sts.Annotations[workload.AnnotationVolume]
	}

	t.Run("bound", func(t *testing.T) {
		rs, c := objects(t, optest.VolumeSnapshot("committing-snap", snapUID, ""), nil)
		reconcileRestore(t, c, rs)
		if rs.Status.Phase != v1alpha1.OperationRunning || activeVolume(t, c) != "committing-data" || !optest.VolumeExists(t, c, "committing-data") {
			t.Fatalf("committed before the volume was bound: phase %s, active %s", rs.Status.Phase, activeVolume(t, c))
		}
		var restoreJob batchv1.Job
		if err := c.Get(t.Context(), optest.Key(JobName(rs)), &restoreJob); err != nil {
			t.Fatalf("no Pod consumes the volume: %v", err)
		}
		if v := restoreJob.Spec.Template.Spec.Volumes[0]; v.PersistentVolumeClaim == nil || v.PersistentVolumeClaim.ClaimName != "committing-data-11111111" {
			t.Errorf("the consumer mounts %+v", v)
		}
		optest.PlacedLikeTheServer(t, srv, &restoreJob)

		var pvc corev1.PersistentVolumeClaim
		if err := c.Get(t.Context(), optest.Key("committing-data-11111111"), &pvc); err != nil {
			t.Fatal(err)
		}
		pvc.Status.Phase = corev1.ClaimBound
		if err := c.Status().Update(t.Context(), &pvc); err != nil {
			t.Fatal(err)
		}
		reconcileRestore(t, c, rs)
		if rs.Status.Phase != v1alpha1.OperationCompleted || activeVolume(t, c) != "committing-data-11111111" || optest.VolumeExists(t, c, "committing-data") {
			t.Errorf("phase %s %+v, active %s", rs.Status.Phase, rs.Status.Conditions, activeVolume(t, c))
		}
	})
	t.Run("replaced", func(t *testing.T) {
		rs, c := objects(t, optest.VolumeSnapshot("committing-snap", "66666666-7777-4888-8999-000000000000", ""), nil)
		reconcileRestore(t, c, rs)
		if c := meta.FindStatusCondition(rs.Status.Conditions, v1alpha1.RestoreConditionSucceeded); c == nil || c.Reason != v1alpha1.RestoreReasonBackupUIDMismatch {
			t.Errorf("restore status = %+v", rs.Status)
		}
		if activeVolume(t, c) != "committing-data" || !optest.VolumeExists(t, c, "committing-data") || optest.VolumeExists(t, c, "committing-data-11111111") {
			t.Errorf("active %s, original kept %v, restore volume kept %v", activeVolume(t, c),
				optest.VolumeExists(t, c, "committing-data"), optest.VolumeExists(t, c, "committing-data-11111111"))
		}
	})
	// CSI provisions the volume from the snapshot's name, at any time until
	// the claim shows Bound: a snapshot replaced under that name before
	// then fills it, and the cache can still show the original.
	t.Run("replaced before the first bound pass", func(t *testing.T) {
		rs, base := objects(t, optest.VolumeSnapshot("committing-snap", snapUID, ""), nil)
		reconcileRestore(t, base, rs)
		if err := base.Delete(t.Context(), optest.VolumeSnapshot("committing-snap", "", "")); err != nil {
			t.Fatal(err)
		}
		if err := base.Create(t.Context(), optest.VolumeSnapshot("committing-snap", "66666666-7777-4888-8999-000000000000", "")); err != nil {
			t.Fatal(err)
		}
		var pvc corev1.PersistentVolumeClaim
		if err := base.Get(t.Context(), optest.Key("committing-data-11111111"), &pvc); err != nil {
			t.Fatal(err)
		}
		pvc.Status.Phase = corev1.ClaimBound
		if err := base.Status().Update(t.Context(), &pvc); err != nil {
			t.Fatal(err)
		}
		cached := interceptor.NewClient(base.(client.WithWatch), interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if err := c.Get(ctx, k, obj, opts...); err != nil {
					return err
				}
				if u, ok := obj.(*unstructured.Unstructured); ok && u.GroupVersionKind() == kube.VolumeSnapshotGVK {
					u.SetUID(snapUID)
				}
				return nil
			}})
		r := &Reconciler{Client: cached, APIReader: base}
		if _, err := r.reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key(rs.Name)}); err != nil {
			t.Fatal(err)
		}
		if err := base.Get(t.Context(), optest.Key(rs.Name), rs); err != nil {
			t.Fatal(err)
		}
		if c := meta.FindStatusCondition(rs.Status.Conditions, v1alpha1.RestoreConditionSucceeded); c == nil || c.Reason != v1alpha1.RestoreReasonBackupUIDMismatch {
			t.Errorf("restore status = %+v", rs.Status)
		}
		if activeVolume(t, base) != "committing-data" || !optest.VolumeExists(t, base, "committing-data") {
			t.Errorf("active %s, original kept %v", activeVolume(t, base), optest.VolumeExists(t, base, "committing-data"))
		}
	})
	t.Run("a bound volume standing in for the restore's", func(t *testing.T) {
		rs, c := objects(t, optest.VolumeSnapshot("committing-snap", snapUID, ""), func(pvc *corev1.PersistentVolumeClaim) {
			pvc.Spec.DataSource = nil
			pvc.Status.Phase = corev1.ClaimBound
		})
		reconcileRestore(t, c, rs)
		if rs.Status.Phase != v1alpha1.OperationFailed || activeVolume(t, c) != "committing-data" || !optest.VolumeExists(t, c, "committing-data") {
			t.Errorf("phase %s %+v, active %s, original kept %v", rs.Status.Phase, rs.Status.Conditions, activeVolume(t, c), optest.VolumeExists(t, c, "committing-data"))
		}
	})
}

// A restore that cannot fit fails before the server is held: a snapshot
// larger than the server's volume (CSI binds no smaller claim, and an
// unbound volume holds the server for hours), or an archive that cannot fit
// twice. One that runs requests at least the snapshot's restore size.
func TestRestoreVolumeSize(t *testing.T) {
	objects := func(t *testing.T, running bool, method v1alpha1.BackupMethod) (*v1alpha1.MinecraftRestore, client.Client) {
		srv, rs, objs := restoreObjects(t)
		b := &v1alpha1.MinecraftBackup{Name: "committing-snap", Namespace: "games", UID: "44444444-5555-4666-8777-888888888888",
			Spec: v1alpha1.MinecraftBackupSpec{ServerName: "committing", ServerUID: v1alpha1.UID(srv.UID)},
			Status: v1alpha1.MinecraftBackupStatus{Phase: v1alpha1.OperationCompleted, Method: v1alpha1.BackupVolumeSnapshot, SizeBytes: 100 << 30,
				VolumeSnapshot: &v1alpha1.VolumeSnapshotReference{Name: "committing-snap", UID: "55555555-6666-4777-8888-999999999999"}, Runtime: srv.Status.Runtime}}
		if method == v1alpha1.BackupObjectStore {
			b.Status = v1alpha1.MinecraftBackupStatus{Phase: v1alpha1.OperationCompleted, Method: v1alpha1.BackupObjectStore, SizeBytes: 6 << 30,
				ObjectStore: &v1alpha1.BackupObjectStatus{Key: "games/" + string(srv.UID) + "/" + string(b.UID)}, Runtime: srv.Status.Runtime}
		}
		rs.Spec.Source = v1alpha1.DataSource{Backup: &v1alpha1.LocalBackupReference{Name: v1alpha1.ObjectName(b.Name), UID: v1alpha1.UID(b.UID)}}
		if !running {
			rs.Status = v1alpha1.MinecraftRestoreStatus{}
		}
		objs = slices.DeleteFunc(optest.WithoutJob(objs), func(o client.Object) bool { return o.GetName() == "committing-data-11111111" })
		return rs, snapshotClient(append(objs, b, optest.ServerStatefulSet(srv, "committing-data"),
			optest.VolumeSnapshot("committing-snap", "55555555-6666-4777-8888-999999999999", ""))...)
	}

	t.Run("larger than the server's volume", func(t *testing.T) {
		rs, c := objects(t, false, v1alpha1.BackupVolumeSnapshot)
		reconcileRestore(t, c, rs)
		if c := meta.FindStatusCondition(rs.Status.Conditions, v1alpha1.RestoreConditionSucceeded); rs.Status.Phase != v1alpha1.OperationFailed ||
			c == nil || !strings.Contains(c.Message, "100Gi") {
			t.Errorf("phase %s %+v; want Failed, saying the snapshot needs 100Gi", rs.Status.Phase, rs.Status.Conditions)
		}
	})
	t.Run("an archive", func(t *testing.T) {
		rs, c := objects(t, false, v1alpha1.BackupObjectStore)
		reconcileRestore(t, c, rs)
		if c := meta.FindStatusCondition(rs.Status.Conditions, v1alpha1.RestoreConditionSucceeded); rs.Status.Phase != v1alpha1.OperationFailed ||
			c == nil || !strings.Contains(c.Message, "12Gi") {
			t.Errorf("phase %s %+v; want Failed, saying the 6Gi archive needs 12Gi", rs.Status.Phase, rs.Status.Conditions)
		}
	})
	t.Run("a running restore", func(t *testing.T) {
		rs, c := objects(t, true, v1alpha1.BackupVolumeSnapshot)
		reconcileRestore(t, c, rs)
		var pvc corev1.PersistentVolumeClaim
		if err := c.Get(t.Context(), optest.Key("committing-data-11111111"), &pvc); err != nil {
			t.Fatalf("phase %s %+v: %v", rs.Status.Phase, rs.Status.Conditions, err)
		}
		if got := pvc.Spec.Resources.Requests[corev1.ResourceStorage]; got.Cmp(resource.MustParse("100Gi")) < 0 {
			t.Errorf("the restore volume requests %s, less than the snapshot's 100Gi", got.String())
		}
	})
}

// A restore that ends without its safety backup cancels it if it has not
// started, or it would wait at the head of the queue for a stop that no
// longer comes; one that runs finishes, and a completed one is kept.
func TestAbortedRestoreCancelsItsSafetyBackup(t *testing.T) {
	tests := []struct {
		name      string
		phase     v1alpha1.OperationPhase
		deleted   bool // the restore is deleted rather than failing
		cancelled bool
	}{
		{name: "a failed restore", phase: v1alpha1.OperationPending, cancelled: true},
		{name: "a deleted restore", phase: v1alpha1.OperationPending, deleted: true, cancelled: true},
		{name: "a running safety backup", phase: v1alpha1.OperationRunning},
		{name: "a completed safety backup", phase: v1alpha1.OperationCompleted},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, rs, objs := restoreObjects(t)
			rs.Spec.SafetyBackup = new(true)
			// Its backup is gone, so the restore fails.
			rs.Spec.Source = v1alpha1.DataSource{Backup: &v1alpha1.LocalBackupReference{Name: "gone", UID: "44444444-5555-4666-8777-888888888888"}}
			sb := &v1alpha1.MinecraftBackup{
				Name: rs.Name + "-safety", Namespace: "games", Finalizers: []string{backup.Finalizer},
				Annotations: map[string]string{queue.AnnotationSafetyBackupOf: string(rs.UID)},
				Spec:        v1alpha1.MinecraftBackupSpec{ServerName: "committing", ServerUID: v1alpha1.UID(srv.UID), Trigger: v1alpha1.BackupBeforeRestore},
				Status:      v1alpha1.MinecraftBackupStatus{Phase: tt.phase},
			}
			c := fakeClient(append(optest.WithoutJob(objs), sb)...)
			if tt.deleted {
				if err := c.Delete(t.Context(), rs); err != nil {
					t.Fatal(err)
				}
			}
			r := &Reconciler{Client: c, APIReader: c}
			if _, err := r.reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key(rs.Name)}); err != nil {
				t.Fatal(err)
			}
			if err := c.Get(t.Context(), optest.Key(sb.Name), sb); err != nil {
				t.Fatal(err)
			}
			if cancelled := !sb.DeletionTimestamp.IsZero(); cancelled != tt.cancelled {
				t.Errorf("safety backup cancelled = %v, want %v", cancelled, tt.cancelled)
			}
		})
	}
}

// A safety backup the admission policy refuses fails the restore with
// that reason instead of retrying unseen.
func TestRefusedSafetyBackupFailsTheRestore(t *testing.T) {
	srv, rs, objs := restoreObjects(t)
	rs.Spec.SafetyBackup = new(true)
	c := fakeClientWith(optest.RefusedBackups(), append(optest.WithoutJob(objs), optest.ServerStatefulSet(srv, "committing-data"))...)
	reconcileRestore(t, c, rs)
	cond := meta.FindStatusCondition(rs.Status.Conditions, v1alpha1.RestoreConditionSucceeded)
	if rs.Status.Phase != v1alpha1.OperationFailed || cond == nil || cond.Reason != v1alpha1.RestoreReasonSafetyBackupFailed ||
		!strings.Contains(cond.Message, "only the QuMine operator") {
		t.Errorf("phase %s, condition %+v", rs.Status.Phase, cond)
	}
}

// Only the operator creates BeforeRestore backups (the api's admission
// policy). A Manual backup a user gives a restore's safety backup name and
// annotation neither runs under the restore's reservation, nor stands in
// for its safety backup, nor is deleted when the restore fails.
func TestSafetyBackupsAreTheOperators(t *testing.T) {
	_, objs := optest.BackupObjects()
	srv := objs[0].(*v1alpha1.MinecraftServer)
	rs := &v1alpha1.MinecraftRestore{
		Name: "publishing-restore", Namespace: "games", UID: "11111111-2222-4333-8444-555555555555",
		Spec: v1alpha1.MinecraftRestoreSpec{ServerName: "publishing", ServerUID: v1alpha1.UID(srv.UID), SafetyBackup: new(true),
			Source: v1alpha1.DataSource{Archive: &v1alpha1.ArchiveSource{URL: "https://example.com/world.tar.zst",
				Checksum: v1alpha1.Checksum("sha256:" + strings.Repeat("b", 64))}}},
		Status: v1alpha1.MinecraftRestoreStatus{Phase: v1alpha1.OperationRunning},
	}
	impostor := &v1alpha1.MinecraftBackup{
		Name: queue.SafetyBackupName(rs), Namespace: "games", UID: "44444444-5555-4666-8777-888888888888",
		Annotations: map[string]string{queue.AnnotationSafetyBackupOf: string(rs.UID)},
		Spec:        v1alpha1.MinecraftBackupSpec{ServerName: "publishing", ServerUID: v1alpha1.UID(srv.UID), Trigger: v1alpha1.BackupManual},
	}
	t.Run("admission under the restore's reservation", func(t *testing.T) {
		rs := rs.DeepCopy()
		rs.Spec.SafetyBackup = new(false)
		c := fakeClient(append(objs, rs, impostor.DeepCopy(), queue.Lease(srv, string(rs.UID)))...)
		if turn, _, err := queue.Admit(t.Context(), c, c, srv, impostor); err != nil || turn {
			t.Errorf("turn = %v, %v; want to wait for the restore", turn, err)
		}
	})
	// Before its restore runs, the restore has not stopped the server
	// for it, nor holds the server's reservation.
	t.Run("admission before the restore runs", func(t *testing.T) {
		pending := rs.DeepCopy()
		pending.Status.Phase = v1alpha1.OperationPending
		safety := impostor.DeepCopy()
		safety.Spec.Trigger = v1alpha1.BackupBeforeRestore
		c := fakeClient(append(objs, pending, safety)...)
		if turn, _, err := queue.Admit(t.Context(), c, c, srv, safety); err != nil || turn {
			t.Errorf("turn = %v, %v; want to wait for the restore", turn, err)
		}
	})
	t.Run("acceptance as the safety backup", func(t *testing.T) {
		c := fakeClient(append(objs, rs.DeepCopy(), impostor.DeepCopy())...)
		r := &Reconciler{Client: c, APIReader: c}
		if _, err := r.safetyBackup(t.Context(), rs, srv); !errors.Is(err, errNotSafetyBackup) {
			t.Errorf("err = %v, want %v", err, errNotSafetyBackup)
		}
	})
	t.Run("cancellation with the restore", func(t *testing.T) {
		failed := rs.DeepCopy()
		failed.Status.Phase = v1alpha1.OperationFailed
		c := fakeClient(append(objs, failed, impostor.DeepCopy())...)
		r := &Reconciler{Client: c, APIReader: c}
		if err := r.cancelSafetyBackup(t.Context(), failed); err != nil {
			t.Fatal(err)
		}
		if err := c.Get(t.Context(), optest.Key(impostor.Name), &v1alpha1.MinecraftBackup{}); err != nil {
			t.Errorf("the user's backup was deleted: %v", err)
		}
	})
}

// A request Secret holds pre-signed URLs: a failed deletion of it is an
// error that is retried, not a Secret left behind.
func TestJobCleanupFailuresAreRetried(t *testing.T) {
	forbidden := interceptor.Funcs{Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
		if _, ok := obj.(*corev1.Secret); ok {
			return apierrors.NewForbidden(corev1.Resource("secrets"), obj.GetName(), errors.New("no RBAC"))
		}
		return c.Delete(ctx, obj, opts...)
	}}
	t.Run("restore", func(t *testing.T) {
		srv, rs, objs := restoreObjects(t)
		secret := &corev1.Secret{Namespace: "games", Name: JobName(rs)}
		c := fakeClientWith(forbidden, append(objs, optest.ServerStatefulSet(srv, "committing-data-11111111"), secret)...)
		r := &Reconciler{Client: c, APIReader: c}
		if _, err := r.reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key(rs.Name)}); !apierrors.IsForbidden(err) {
			t.Errorf("reconcile = %v, want the failed deletion", err)
		}
		if err := c.Get(t.Context(), optest.Key(rs.Name), rs); err != nil || rs.Status.Phase == v1alpha1.OperationCompleted {
			t.Errorf("the restore completed with its request Secret left: %v", err)
		}
	})
}
