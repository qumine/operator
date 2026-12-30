package backup

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	agentv1 "github.com/qumine/operator/api/agent/v1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/kube"
	"github.com/qumine/operator/objectstore"
	"github.com/qumine/operator/optest"
	"github.com/qumine/operator/queue"
	"github.com/qumine/operator/server"
	"github.com/qumine/operator/workload"
)

// A start whose status write failed keeps the upload it started.
func TestBackupStartKeepsItsUpload(t *testing.T) {
	b, objs := backupObjects()
	c := fakeClientWith(optest.FailingStatusWrite(), append(objs, b)...)
	mem := optest.NewMemoryStore()
	r := backupReconciler(c, mem, optest.NewAgents(mem))
	req := reconcile.Request{NamespacedName: optest.Key(b.Name)}
	if _, err := r.reconcile(t.Context(), req); !apierrors.IsConflict(err) {
		t.Fatalf("first pass = %v, want the injected conflict", err)
	}
	id := optest.GetBackupFrom(t, c, req.NamespacedName).Annotations[AnnotationUploadID]
	if id == "" {
		t.Fatal("first pass did not record an upload ID")
	}
	if _, err := r.reconcile(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	b = optest.GetBackupFrom(t, c, req.NamespacedName)
	if b.Status.Phase != v1alpha1.OperationRunning || b.Annotations[AnnotationUploadID] != id {
		t.Fatalf("phase %s with upload %q, want Running with %q", b.Status.Phase, b.Annotations[AnnotationUploadID], id)
	}
	if ids, err := mem.Uploads(t.Context(), ".staging/"+string(b.UID)+"/archive"); err != nil || !slices.Equal(ids, []string{id}) {
		t.Errorf("open uploads = %v, %v, want only %q", ids, err, id)
	}
}

// A backup whose archive was copied to its final key completes, even when
// recording that failed once and the server stopped, or was deleted
// without a final backup, before the retry.
func TestBackupPublicationSurvivesAFailedStatusWrite(t *testing.T) {
	b, objs := backupObjects()
	mem := optest.NewMemoryStore()
	staging := ".staging/" + string(b.UID) + "/archive"
	uploadID, _ := mem.StartUpload(t.Context(), staging)
	data := []byte("world-data!")
	if err := mem.PutPart(uploadID, 1, data); err != nil {
		t.Fatal(err)
	}
	b.Annotations = map[string]string{annClass: "publishing", annAgentStarted: "2026-12-05T10:00:00Z", AnnotationUploadID: uploadID}
	b.Status = v1alpha1.MinecraftBackupStatus{Phase: v1alpha1.OperationRunning, LocationName: "publishing", Method: v1alpha1.BackupObjectStore,
		CapturedBy: v1alpha1.BackupCapturedByAgent, ObjectStore: &v1alpha1.BackupObjectStatus{Key: "games/" + string(b.Spec.ServerUID) + "/" + string(b.UID)}}
	b.Status.ObjectStore.Captured = capturedBy(optest.Captured("", data)) // so that the first status write is the last
	sum, tag := sha256.Sum256(data), md5.Sum(data)
	verify, verifyPod := optest.FinishedJob(optest.OperatorNamespace, "qumine-verify-"+string(b.UID)[:13], string(b.UID),
		VerifyResult{SizeBytes: int64(len(data)), SHA256: hex.EncodeToString(sum[:]), ETag: hex.EncodeToString(tag[:])})
	verify.Spec.Template.Spec.Containers[0].Name, verifyPod.Status.ContainerStatuses[0].Name = "verify", "verify"
	objs = append(objs, b, verify, verifyPod)
	c := fakeClientWith(optest.FailingStatusWrite(), objs...)
	fa := optest.NewAgents(mem)
	fa.Backups[string(b.UID)] = optest.Captured(string(b.UID), optest.AgentArchive)
	r := backupReconciler(c, mem, fa)
	if _, err := r.reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key(b.Name)}); !apierrors.IsConflict(err) {
		t.Fatalf("first pass = %v, want the injected conflict", err)
	}
	for _, obj := range []client.Object{&corev1.Pod{Namespace: "games", Name: "publishing-0"},
		&v1alpha1.MinecraftServer{Namespace: "games", Name: "publishing"}} {
		if err := c.Delete(t.Context(), obj); err != nil {
			t.Fatal(err)
		}
	}
	runPass(t, r, b)
	b = optest.GetBackupFrom(t, c, optest.Key(b.Name))
	if b.Status.Phase != v1alpha1.OperationCompleted {
		t.Errorf("phase %s: %+v", b.Status.Phase, b.Status.Conditions)
	}
	if _, err := mem.Stat(t.Context(), staging); !errors.Is(err, objectstore.ErrNotFound) {
		t.Errorf("the staged archive must be deleted once the backup completed: %v", err)
	}
}

// lostCompletion completes uploads, then answers as a connection dropped
// before the response does.
type lostCompletion struct{ *optest.MemoryStore }

func (s lostCompletion) CompleteUpload(ctx context.Context, key, uploadID string, maxBytes int64, want objectstore.Uploaded) (int64, error) {
	if _, err := s.MemoryStore.CompleteUpload(ctx, key, uploadID, maxBytes, want); err != nil {
		return 0, err
	}
	return 0, fmt.Errorf("completing %s: %w", key, io.ErrUnexpectedEOF)
}

// A completion whose answer was lost may have committed the upload, which
// then is gone: the staged archive it left is verified and published.
func TestLostUploadCompletionPublishes(t *testing.T) {
	b, objs := backupObjects()
	mem := optest.NewMemoryStore()
	staging := ".staging/" + string(b.UID) + "/archive"
	uploadID, _ := mem.StartUpload(t.Context(), staging)
	if err := mem.PutPart(uploadID, 1, optest.AgentArchive); err != nil {
		t.Fatal(err)
	}
	b.Annotations = map[string]string{annClass: "publishing", annAgentStarted: "2026-12-05T10:00:00Z", AnnotationUploadID: uploadID}
	b.Status = v1alpha1.MinecraftBackupStatus{Phase: v1alpha1.OperationRunning, LocationName: "publishing", Method: v1alpha1.BackupObjectStore,
		CapturedBy: v1alpha1.BackupCapturedByAgent, ObjectStore: &v1alpha1.BackupObjectStatus{Key: "games/" + string(b.Spec.ServerUID) + "/" + string(b.UID)}}
	sum, tag := sha256.Sum256(optest.AgentArchive), md5.Sum(optest.AgentArchive)
	verify, verifyPod := optest.FinishedJob(optest.OperatorNamespace, "qumine-verify-"+string(b.UID)[:13], string(b.UID),
		VerifyResult{SizeBytes: int64(len(optest.AgentArchive)), SHA256: hex.EncodeToString(sum[:]), ETag: hex.EncodeToString(tag[:])})
	verify.Spec.Template.Spec.Containers[0].Name, verifyPod.Status.ContainerStatuses[0].Name = "verify", "verify"
	c := fakeClient(append(objs, b, verify, verifyPod)...)
	fa := optest.NewAgents(mem)
	fa.Backups[string(b.UID)] = optest.Captured(string(b.UID), optest.AgentArchive)
	r := backupReconciler(c, mem, fa)
	r.Stores = func(context.Context, *v1alpha1.MinecraftBackupLocation) (Bucket, error) {
		return lostCompletion{mem}, nil
	}
	runPass(t, r, b)
	if b := optest.GetBackupFrom(t, c, optest.Key(b.Name)); b.Status.Phase != v1alpha1.OperationCompleted {
		t.Errorf("phase %s %+v, want Completed", b.Status.Phase, b.Status.Conditions)
	}
}

// A large world takes a while: the status says how much the agent has uploaded,
// until the backup ends either way.
func TestRunningCaptureShowsItsUpload(t *testing.T) {
	for _, end := range []struct {
		name  string
		op    agentv1.BackupOperation
		phase v1alpha1.OperationPhase
	}{
		{"completed", agentv1.BackupOperation{Phase: agentv1.PhaseSucceeded}, v1alpha1.OperationCompleted},
		{"failed", agentv1.BackupOperation{Phase: agentv1.PhaseFailed, SizeBytes: 128 << 20}, v1alpha1.OperationFailed},
	} {
		t.Run(end.name, func(t *testing.T) {
			b, objs := backupObjects()
			mem := optest.NewMemoryStore()
			uploadID, _ := mem.StartUpload(t.Context(), ".staging/"+string(b.UID)+"/archive")
			if err := mem.PutPart(uploadID, 1, optest.AgentArchive); err != nil {
				t.Fatal(err)
			}
			b.Annotations = map[string]string{annClass: "publishing", annAgentStarted: "2026-12-05T10:00:00Z", AnnotationUploadID: uploadID}
			b.Status = v1alpha1.MinecraftBackupStatus{Phase: v1alpha1.OperationRunning, LocationName: "publishing", Method: v1alpha1.BackupObjectStore,
				CapturedBy: v1alpha1.BackupCapturedByAgent, ObjectStore: &v1alpha1.BackupObjectStatus{Key: "games/" + string(b.Spec.ServerUID) + "/" + string(b.UID)}}
			sum, tag := sha256.Sum256(optest.AgentArchive), md5.Sum(optest.AgentArchive)
			verify, verifyPod := optest.FinishedJob(optest.OperatorNamespace, "qumine-verify-"+string(b.UID)[:13], string(b.UID),
				VerifyResult{SizeBytes: int64(len(optest.AgentArchive)), SHA256: hex.EncodeToString(sum[:]), ETag: hex.EncodeToString(tag[:])})
			verify.Spec.Template.Spec.Containers[0].Name, verifyPod.Status.ContainerStatuses[0].Name = "verify", "verify"
			c := fakeClient(append(objs, b, verify, verifyPod)...)
			fa := optest.NewAgents(mem)
			r := backupReconciler(c, mem, fa)
			for _, uploaded := range []int64{0, 64 << 20, 128 << 20} {
				fa.Backups[string(b.UID)] = agentv1.BackupOperation{Phase: agentv1.PhaseRunning, SizeBytes: uploaded}
				runPass(t, r, b)
				if got := optest.GetBackupFrom(t, c, optest.Key(b.Name)).Status; got.Phase != v1alpha1.OperationRunning || got.UploadedBytes != uploaded {
					t.Fatalf("%s with %d bytes uploaded, want Running with %d", got.Phase, got.UploadedBytes, uploaded)
				}
			}
			if end.phase == v1alpha1.OperationCompleted {
				end.op = optest.Captured(string(b.UID), optest.AgentArchive)
			}
			fa.Backups[string(b.UID)] = end.op
			runPass(t, r, b)
			if got := optest.GetBackupFrom(t, c, optest.Key(b.Name)).Status; got.Phase != end.phase || got.UploadedBytes != 0 {
				t.Errorf("ended %s with %d bytes uploaded, want %s with none", got.Phase, got.UploadedBytes, end.phase)
			}
		})
	}
}

// A backup deleted while it runs ends as Failed before its storage is cleaned
// up, which is retried alone. Its upload is over by then.
func TestCancelledCaptureShowsNoUpload(t *testing.T) {
	b, objs := backupObjects()
	b.Finalizers = []string{Finalizer}
	b.Status = v1alpha1.MinecraftBackupStatus{Phase: v1alpha1.OperationRunning, LocationName: "publishing", Method: v1alpha1.BackupObjectStore,
		CapturedBy: v1alpha1.BackupCapturedByAgent, UploadedBytes: 64 << 20, ObjectStore: &v1alpha1.BackupObjectStatus{Key: objectstore.OwnKey(b)}}
	c := fakeClient(append(objs, b)...)
	r := backupReconciler(c, optest.NewMemoryStore(), newFakeAgents())
	r.Stores = func(context.Context, *v1alpha1.MinecraftBackupLocation) (Bucket, error) {
		return nil, errors.New("the store is away")
	}
	if err := c.Delete(t.Context(), b); err != nil {
		t.Fatal(err)
	}
	if _, err := r.reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key(b.Name)}); err == nil {
		t.Fatal("the cleanup went through without its store")
	}
	if got := optest.GetBackupFrom(t, c, optest.Key(b.Name)).Status; got.Phase != v1alpha1.OperationFailed || got.UploadedBytes != 0 {
		t.Errorf("ended %s with %d bytes uploaded, want Failed with none", got.Phase, got.UploadedBytes)
	}
}

// Users and GitOps tools can clear a running backup's annotations: the
// operator then records its run state in a new map, by a patch of the
// annotations alone, instead of failing every pass and holding the queue.
func TestClearedAnnotationsOnARunningBackup(t *testing.T) {
	b, objs := backupObjects()
	b.Status = v1alpha1.MinecraftBackupStatus{Phase: v1alpha1.OperationRunning, LocationName: "publishing", Method: v1alpha1.BackupObjectStore,
		CapturedBy: v1alpha1.BackupCapturedByAgent, ObjectStore: &v1alpha1.BackupObjectStatus{Key: objectstore.OwnKey(b)}}
	c := fakeClient(append(objs, b)...)
	mem := optest.NewMemoryStore()
	if _, err := mem.StartUpload(t.Context(), ".staging/"+string(b.UID)+"/archive"); err != nil {
		t.Fatal(err)
	}
	fa := optest.NewAgents(mem)
	fa.Backups[string(b.UID)] = agentv1.BackupOperation{ID: string(b.UID), Phase: agentv1.PhaseRunning}
	runPass(t, backupReconciler(c, mem, fa), b)
	b = optest.GetBackupFrom(t, c, optest.Key(b.Name))
	if b.Annotations[annAgentStarted] == "" {
		t.Errorf("annotations %v, want %s recorded", b.Annotations, annAgentStarted)
	}
}

// A stopped server that has no volume yet has nothing to back up. The backup
// must not keep its turn: the restore that makes the volume waits behind it.
func TestBackupWithoutAVolumeFails(t *testing.T) {
	b, objs := backupObjects()
	objs = slices.DeleteFunc(withoutPod(objs), func(o client.Object) bool {
		_, volume := o.(*corev1.PersistentVolumeClaim)
		_, policy := o.(*networkingv1.NetworkPolicy)
		return volume || policy
	})
	c := fakeClient(append(objs, b)...)
	mem := optest.NewMemoryStore()
	r := backupReconciler(c, mem, optest.NewAgents(mem))
	srv := objs[0].(*v1alpha1.MinecraftServer)
	passes := func() {
		t.Helper()
		for range 3 {
			runPass(t, r, b)
		}
		if err := c.Get(t.Context(), optest.Key(b.Name), b); err != nil {
			t.Fatal(err)
		}
	}
	created := func(at time.Time) {
		t.Helper()
		if err := c.Get(t.Context(), client.ObjectKeyFromObject(srv), srv); err != nil {
			t.Fatal(err)
		}
		srv.CreationTimestamp = metav1.NewTime(at)
		if err := c.Update(t.Context(), srv); err != nil {
			t.Fatal(err)
		}
	}
	// A new server's volume can still come.
	created(time.Now())
	passes()
	if b.Status.Phase != v1alpha1.OperationPending {
		t.Errorf("the backup of a new server is %s: %+v", b.Status.Phase, b.Status.Conditions)
	}
	created(time.Now().Add(-time.Hour))
	passes()
	if b.Status.Phase != v1alpha1.OperationFailed || !strings.Contains(b.Status.Conditions[0].Message, "does not exist") {
		t.Errorf("the backup is %s: %+v", b.Status.Phase, b.Status.Conditions)
	}
}

// noVolumes is a cache that doesn't show the server's volume yet, or still
// shows the one that a restore replaced.
type noVolumes struct {
	client.Client
	replaced []corev1.PersistentVolumeClaim
}

func (n noVolumes) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if l, ok := list.(*corev1.PersistentVolumeClaimList); ok {
		l.Items = n.replaced
		return nil
	}
	return n.Client.List(ctx, list, opts...)
}

// A volume that only the cache lacks is no reason to fail a backup.
func TestBackupFindsAVolumeTheCacheLacks(t *testing.T) {
	for _, replaced := range []bool{false, true} {
		b, objs := backupObjects()
		srv := objs[0].(*v1alpha1.MinecraftServer)
		srv.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Hour))
		volume := workload.PersistentVolumeClaim(srv, resource.MustParse("10Gi"), nil)
		c := fakeClient(append(withoutPod(objs), b, volume)...)
		mem := optest.NewMemoryStore()
		cache := noVolumes{Client: c}
		if replaced {
			old := volume.DeepCopy()
			old.DeletionTimestamp = new(metav1.Now())
			cache.replaced = []corev1.PersistentVolumeClaim{*old}
		}
		r := backupReconciler(cache, mem, optest.NewAgents(mem))
		r.APIReader = c
		runPass(t, r, b)
		if err := c.Get(t.Context(), optest.Key(b.Name), b); err != nil {
			t.Fatal(err)
		}
		if b.Status.Phase != v1alpha1.OperationRunning {
			t.Errorf("replaced %t: the backup is %s: %+v", replaced, b.Status.Phase, b.Status.Conditions)
		}
	}
}

// goneAfterRead deletes the Job of that name right after it was read.
type goneAfterRead struct {
	client.Client
	name string
}

func (g *goneAfterRead) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	err := g.Client.Get(ctx, key, obj, opts...)
	if j, ok := obj.(*batchv1.Job); ok && err == nil && key.Name == g.name {
		return g.Delete(ctx, j.DeepCopy())
	}
	return err
}

// The Job of an offline backup waits for the NetworkPolicy of the server's Jobs,
// also when that goes after the backup began, and the backup says so.
func TestOfflineCaptureWaitsForItsPolicy(t *testing.T) {
	b, objs := backupObjects()
	catalog := &v1alpha1.MinecraftRuntimeCatalog{Name: "publishing", Spec: v1alpha1.MinecraftRuntimeCatalogSpec{
		Images: []v1alpha1.RuntimeImage{{Type: v1alpha1.SoftwarePaper, Version: "1.21.4", Image: optest.PaperImage, DataVersion: 4189}}}}
	srv := objs[0].(*v1alpha1.MinecraftServer)
	c := fakeClient(append(withoutPod(objs), catalog, b, workload.PersistentVolumeClaim(srv, resource.MustParse("10Gi"), nil))...)
	mem := optest.NewMemoryStore()
	r := backupReconciler(c, mem, optest.NewAgents(mem))
	policy := func() *networkingv1.NetworkPolicy { return server.JobNetworkPolicy(srv, optest.Network) }
	waits := func(phase v1alpha1.OperationPhase) {
		t.Helper()
		for range 3 {
			runPass(t, r, b)
		}
		if err := c.Get(t.Context(), optest.Key(CaptureJobName(b)), &batchv1.Job{}); !apierrors.IsNotFound(err) {
			t.Fatalf("the Job started without a policy: %v", err)
		}
		if err := c.Get(t.Context(), optest.Key(b.Name), b); err != nil {
			t.Fatal(err)
		}
		if msg := b.Status.Conditions[0].Message; b.Status.Phase != phase || !strings.Contains(msg, "NetworkPolicy") {
			t.Errorf("the backup is %s: %s", b.Status.Phase, msg)
		}
	}
	if err := c.Delete(t.Context(), policy()); err != nil {
		t.Fatal(err)
	}
	waits(v1alpha1.OperationPending)
	if err := c.Create(t.Context(), policy()); err != nil {
		t.Fatal(err)
	}
	runPass(t, r, b)
	if err := c.Delete(t.Context(), policy()); err != nil {
		t.Fatal(err)
	}
	waits(v1alpha1.OperationRunning)
	if err := c.Create(t.Context(), policy()); err != nil {
		t.Fatal(err)
	}
	runPass(t, r, b)
	if err := c.Get(t.Context(), optest.Key(CaptureJobName(b)), &batchv1.Job{}); err != nil {
		t.Fatalf("no Job with a policy: %v", err)
	}
	// The Job goes right after a pass saw it, and the policy with it.
	r.Client = &goneAfterRead{Client: c, name: CaptureJobName(b)}
	if err := c.Delete(t.Context(), policy()); err != nil {
		t.Fatal(err)
	}
	runPass(t, r, b)
	r.Client = c
	waits(v1alpha1.OperationRunning)
	if err := c.Create(t.Context(), policy()); err != nil {
		t.Fatal(err)
	}
	runPass(t, r, b)
	if err := c.Get(t.Context(), optest.Key(b.Name), b); err != nil || strings.Contains(b.Status.Conditions[0].Message, "NetworkPolicy") {
		t.Errorf("the backup still says that it waits: %v %+v", err, b.Status.Conditions)
	}
}

// A server without status.runtime (bootstrapped and never started, or
// after a status loss) is backed up with its catalog image, so its final
// backup does not block its deletion.
func TestJobCaptureWithoutRuntimeStatus(t *testing.T) {
	b, objs := backupObjects()
	objs = withoutPod(objs)
	catalog := &v1alpha1.MinecraftRuntimeCatalog{Name: "publishing", Spec: v1alpha1.MinecraftRuntimeCatalogSpec{
		Images: []v1alpha1.RuntimeImage{{Type: v1alpha1.SoftwarePaper, Version: "1.21.4", Image: optest.PaperImage, DataVersion: 4189}}}}
	runObjectStore(b, v1alpha1.BackupCapturedByOperator)
	c := fakeClient(append(objs, catalog, b)...)
	mem := optest.NewMemoryStore()
	if _, err := mem.StartUpload(t.Context(), ".staging/"+string(b.UID)+"/archive"); err != nil {
		t.Fatal(err)
	}
	r := backupReconciler(c, mem, optest.NewAgents(mem))
	runPass(t, r, b)
	var job batchv1.Job
	if err := c.Get(t.Context(), optest.Key(CaptureJobName(b)), &job); err != nil || job.Spec.Template.Spec.Containers[0].Image != optest.PaperImage {
		_ = c.Get(t.Context(), optest.Key(b.Name), b)
		t.Fatalf("capture Job: %v %v (backup %s %+v)", err, job.Spec.Template.Spec.Containers, b.Status.Phase, b.Status.Conditions)
	}
	var secret corev1.Secret
	if err := c.Get(t.Context(), optest.Key(CaptureJobName(b)), &secret); err != nil || string(secret.Data[originKey]) != "https://store.example" {
		t.Fatalf("expected a separate upload origin in the capture Secret: %v", err)
	}
	if !slices.ContainsFunc(job.Spec.Template.Spec.Containers[0].Env, func(e corev1.EnvVar) bool {
		return e.Name == "QUMINE_BACKUP_ORIGIN" && e.ValueFrom != nil && e.ValueFrom.SecretKeyRef != nil && e.ValueFrom.SecretKeyRef.Name == secret.Name && e.ValueFrom.SecretKeyRef.Key == originKey
	}) {
		t.Error("backup Job did not receive the trusted origin")
	}
}

// A capture of a stopped volume starts only once uncached reads show that
// nothing uses it or is about to: no files Pod, no server Pod and no wake
// decided before the server controller saw the backup (CSI would cut the
// snapshot while the server writes, unpaused).
func TestCaptureWaitsForTheVolume(t *testing.T) {
	stopped := func(method v1alpha1.BackupMethod) (*v1alpha1.MinecraftBackup, *v1alpha1.MinecraftServer, []client.Object) {
		b, objs := backupObjects()
		objs = withoutPod(objs)
		srv := objs[0].(*v1alpha1.MinecraftServer)
		srv.Status.Runtime = &v1alpha1.RuntimeStatus{Image: optest.PaperImage}
		for _, o := range objs {
			if loc, ok := o.(*v1alpha1.MinecraftBackupLocation); ok && method == v1alpha1.BackupVolumeSnapshot {
				loc.Spec = v1alpha1.MinecraftBackupLocationSpec{Method: method}
			}
		}
		b.Annotations = map[string]string{annClass: "publishing"}
		b.Status = v1alpha1.MinecraftBackupStatus{Phase: v1alpha1.OperationRunning, LocationName: "publishing", Method: method,
			CapturedBy: v1alpha1.BackupCapturedByOperator}
		if method == v1alpha1.BackupObjectStore {
			b.Status.ObjectStore = &v1alpha1.BackupObjectStatus{Key: objectstore.OwnKey(b)}
		}
		objs = append(objs, b, workload.PersistentVolumeClaim(srv, resource.MustParse("10Gi"), nil),
			&corev1.Namespace{Name: "games"})
		return b, srv, objs
	}
	statefulSet := func(srv *v1alpha1.MinecraftServer, replicas int32) *appsv1.StatefulSet {
		sts := optest.ServerStatefulSet(srv, "publishing-data")
		sts.Spec.Replicas = new(replicas)
		return sts
	}
	_, srv, _ := stopped(v1alpha1.BackupObjectStore)
	serverPod := &corev1.Pod{Name: "publishing-0", Namespace: "games",
		Labels: map[string]string{v1alpha1.LabelServerUID: string(srv.UID), kube.LabelComponent: "server"}}
	deletePod := func(name string) func(*testing.T, ...client.Client) {
		return func(t *testing.T, cs ...client.Client) {
			for _, c := range cs {
				if err := c.Delete(t.Context(), &corev1.Pod{Namespace: "games", Name: name}); client.IgnoreNotFound(err) != nil {
					t.Fatal(err)
				}
			}
		}
	}
	tests := []struct {
		name string
		// cached and fresh are what the cache and the API show next to the
		// stopped volume.
		cached, fresh []client.Object
		clear         func(t *testing.T, cs ...client.Client)
	}{
		{name: "the files Pod", cached: []client.Object{workload.FilesPod(srv, "publishing-data", &corev1.PodSpec{})},
			fresh: []client.Object{workload.FilesPod(srv, "publishing-data", &corev1.PodSpec{})}, clear: deletePod("publishing-files")},
		{name: "a server Pod the cache does not show", fresh: []client.Object{serverPod}, clear: deletePod("publishing-0")},
		{name: "a wake the cache does not show", cached: []client.Object{statefulSet(srv, 0)}, fresh: []client.Object{statefulSet(srv, 1)},
			clear: func(t *testing.T, cs ...client.Client) {
				for _, c := range cs {
					sts := &appsv1.StatefulSet{}
					if err := c.Get(t.Context(), optest.Key("publishing"), sts); err != nil {
						t.Fatal(err)
					}
					sts.Spec.Replicas = new(int32)
					if err := c.Update(t.Context(), sts); err != nil {
						t.Fatal(err)
					}
				}
			}},
	}
	captures := map[v1alpha1.BackupMethod]client.Object{ // what the capture creates
		v1alpha1.BackupObjectStore:    &batchv1.Job{Name: "qumine-backup-33333333-4444"},
		v1alpha1.BackupVolumeSnapshot: optest.VolumeSnapshot("publishing-manual", "", ""),
	}
	for _, method := range []v1alpha1.BackupMethod{v1alpha1.BackupObjectStore, v1alpha1.BackupVolumeSnapshot} {
		for _, tt := range tests {
			t.Run(string(method)+"/"+tt.name, func(t *testing.T) {
				b, _, objs := stopped(method)
				cached := snapshotClient(append(slices.Clone(objs), tt.cached...)...)
				fresh := snapshotClient(append(objs, tt.fresh...)...)
				mem := optest.NewMemoryStore()
				if _, err := mem.StartUpload(t.Context(), ".staging/"+string(b.UID)+"/archive"); err != nil {
					t.Fatal(err)
				}
				r := backupReconciler(cached, mem, optest.NewAgents(mem))
				r.APIReader = fresh
				capture := captures[method]
				started := func() bool {
					t.Helper()
					runPass(t, r, b)
					err := cached.Get(t.Context(), optest.Key(capture.GetName()), capture)
					if err != nil && !apierrors.IsNotFound(err) {
						t.Fatal(err)
					}
					return err == nil
				}
				if started() {
					t.Fatalf("the capture started next to %s", tt.name)
				}
				tt.clear(t, cached, fresh)
				if !started() {
					t.Errorf("the capture did not start once %s was gone", tt.name)
				}
			})
		}
	}
}

// The capture method follows the server's Pod as the API shows it, not a
// cache behind a wake: a running server is captured through its agent,
// never stopped for a Job, and its agent capture starts.
func TestCaptureFollowsTheLiveServerPod(t *testing.T) {
	for name, running := range map[string]bool{"the method chosen": false, "the agent asked": true} {
		t.Run(name, func(t *testing.T) {
			b, objs := backupObjects()
			if running {
				runObjectStore(b, v1alpha1.BackupCapturedByAgent)
			}
			srv := objs[0].(*v1alpha1.MinecraftServer)
			objs = append(objs, b, workload.PersistentVolumeClaim(srv, resource.MustParse("10Gi"), nil), optest.ServerStatefulSet(srv, ""))
			live := fakeClient(objs...)
			cached := fakeClient(withoutPod(objs)...)
			mem := optest.NewMemoryStore()
			if _, err := mem.StartUpload(t.Context(), ".staging/"+string(b.UID)+"/archive"); err != nil {
				t.Fatal(err)
			}
			r := backupReconciler(cached, mem, optest.NewAgents(mem))
			// The operator's role allows no Secret reads in server namespaces.
			noSecrets := interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.Secret); ok && key.Namespace == srv.Namespace {
					return apierrors.NewForbidden(corev1.Resource("secrets"), key.Name, nil)
				}
				return c.Get(ctx, key, obj, opts...)
			}}
			r.Client, r.APIReader = interceptor.NewClient(cached.(client.WithWatch), noSecrets), interceptor.NewClient(live.(client.WithWatch), noSecrets)
			runPass(t, r, b)
			if running {
				var secret corev1.Secret
				if err := cached.Get(t.Context(), optest.Key(workload.AgentTokenName(srv)), &secret); err != nil {
					t.Fatal(err)
				}
				if string(secret.Data[originKey]) != string(b.UID)+"\nhttps://store.example" || string(secret.Data["token"]) != optest.Keyring.Token(srv) {
					t.Fatal("wrong backup pin or agent token changed")
				}
			}
			b = optest.GetBackupFrom(t, cached, optest.Key(b.Name))
			if b.Status.Phase != v1alpha1.OperationRunning || b.Status.CapturedBy != v1alpha1.BackupCapturedByAgent ||
				running && b.Annotations[annAgentStarted] == "" {
				t.Errorf("phase %s, captured by %q, agent started %q, %+v; want the agent's capture started",
					b.Status.Phase, b.Status.CapturedBy, b.Annotations[annAgentStarted], b.Status.Conditions)
			}
		})
	}
}

// A capture that fails ends like a deleted one: it deletes its Job and
// keeps its place at the head of the queue, and its server stopped, until
// no Pod of that Job runs, and it never captures again meanwhile, even
// once what failed it is back. A failing agent capture aborts its upload.
func TestFailingACapture(t *testing.T) {
	t.Run("a capture Pod that still runs", func(t *testing.T) {
		b, objs := backupObjects()
		srv := objs[0].(*v1alpha1.MinecraftServer)
		objs = withoutPod(objs)
		var loc *v1alpha1.MinecraftBackupLocation
		for _, o := range objs {
			if l, ok := o.(*v1alpha1.MinecraftBackupLocation); ok {
				loc = l
			}
		}
		runObjectStore(b, v1alpha1.BackupCapturedByOperator)
		next := &v1alpha1.MinecraftBackup{Name: "publishing-next", Namespace: "games", UID: "44444444-5555-4666-8777-888888888888",
			Spec: v1alpha1.MinecraftBackupSpec{ServerName: "publishing", ServerUID: v1alpha1.UID(srv.UID)}}
		job := &batchv1.Job{Name: CaptureJobName(b), Namespace: "games", Labels: map[string]string{kube.LabelOperation: string(b.UID)}}
		capturePod := &corev1.Pod{Name: CaptureJobName(b) + "-x7k2p", Namespace: "games",
			Labels: map[string]string{kube.LabelOperation: string(b.UID), batchv1.JobNameLabel: CaptureJobName(b)},
			Status: corev1.PodStatus{Phase: corev1.PodRunning}}
		c := fakeClient(append(slices.DeleteFunc(objs, func(o client.Object) bool { return o == loc }), b, next, job, capturePod,
			workload.PersistentVolumeClaim(srv, resource.MustParse("10Gi"), nil), &corev1.Namespace{Name: "games"})...)
		mem := optest.NewMemoryStore()
		r := backupReconciler(c, mem, optest.NewAgents(mem))
		pass := func() {
			t.Helper()
			runPass(t, r, b)
			b = optest.GetBackupFrom(t, c, optest.Key(b.Name))
		}
		turn := func() bool {
			t.Helper()
			turn, _, err := queue.Admit(t.Context(), c, c, srv, next)
			if err != nil {
				t.Fatal(err)
			}
			return turn
		}

		pass() // the location is gone
		if err := c.Get(t.Context(), optest.Key(job.Name), &batchv1.Job{}); !apierrors.IsNotFound(err) {
			t.Errorf("the capture Job was kept: %v", err)
		}
		if b.Status.Phase != v1alpha1.OperationRunning || turn() {
			t.Errorf("phase %s, next turn %v while the capture Pod runs", b.Status.Phase, turn())
		}
		back := loc.DeepCopy()
		back.ResourceVersion = ""
		if err := c.Create(t.Context(), back); err != nil {
			t.Fatal(err)
		}
		pass()
		if err := c.Get(t.Context(), optest.Key(job.Name), &batchv1.Job{}); !apierrors.IsNotFound(err) {
			t.Errorf("the failing backup captured again: %v", err)
		}
		if b.Status.Phase != v1alpha1.OperationRunning || turn() {
			t.Errorf("phase %s, next turn %v while the capture Pod runs", b.Status.Phase, turn())
		}
		if err := c.Delete(t.Context(), capturePod); err != nil {
			t.Fatal(err)
		}
		pass()
		if c := meta.FindStatusCondition(b.Status.Conditions, v1alpha1.BackupConditionSucceeded); b.Status.Phase != v1alpha1.OperationFailed ||
			c == nil || c.Reason != v1alpha1.BackupReasonNoBackupLocation || !turn() {
			t.Errorf("phase %s %+v, next turn %v once the capture Pod is gone", b.Status.Phase, b.Status.Conditions, turn())
		}
	})
	t.Run("an agent that stops", func(t *testing.T) {
		b, objs := backupObjects()
		objs[1].(*corev1.Pod).Status.Conditions[0].Status = corev1.ConditionFalse
		runObjectStore(b, v1alpha1.BackupCapturedByAgent)
		c := fakeClient(append(objs, b, workload.PersistentVolumeClaim(objs[0].(*v1alpha1.MinecraftServer), resource.MustParse("10Gi"), nil))...)
		mem := optest.NewMemoryStore()
		if _, err := mem.StartUpload(t.Context(), ".staging/"+string(b.UID)+"/archive"); err != nil {
			t.Fatal(err)
		}
		runPass(t, backupReconciler(c, mem, optest.NewAgents(mem)), b)
		b = optest.GetBackupFrom(t, c, optest.Key(b.Name))
		if b.Status.Phase != v1alpha1.OperationFailed || mem.OpenUploads() != 0 {
			t.Errorf("phase %s, %d uploads left open", b.Status.Phase, mem.OpenUploads())
		}
	})
	// The parts it uploaded would complete into an archive nobody vouches
	// for.
	t.Run("a Job that wrote no result", func(t *testing.T) {
		b, objs := backupObjects()
		objs = withoutPod(objs)
		objs[0].(*v1alpha1.MinecraftServer).Status.Runtime = &v1alpha1.RuntimeStatus{Image: optest.PaperImage}
		runObjectStore(b, v1alpha1.BackupCapturedByOperator)
		job, jobPod := optest.FinishedJob("games", CaptureJobName(b), string(b.UID), nil)
		jobPod.Status.ContainerStatuses[0].State.Terminated.Message = ""
		c := fakeClient(append(objs, b, job, jobPod)...)
		mem := optest.NewMemoryStore()
		id, err := mem.StartUpload(t.Context(), ".staging/"+string(b.UID)+"/archive")
		if err != nil {
			t.Fatal(err)
		}
		if err := mem.PutPart(id, 1, []byte("half a world")); err != nil {
			t.Fatal(err)
		}
		runPass(t, backupReconciler(c, mem, optest.NewAgents(mem)), b)
		b = optest.GetBackupFrom(t, c, optest.Key(b.Name))
		if _, err := mem.Stat(t.Context(), ".staging/"+string(b.UID)+"/archive"); b.Status.Phase != v1alpha1.OperationFailed ||
			mem.OpenUploads() != 0 || !errors.Is(err, objectstore.ErrNotFound) {
			t.Errorf("phase %s, %d uploads left open, staged archive %v", b.Status.Phase, mem.OpenUploads(), err)
		}
	})
}

// An object-store backup holds maxParts parts of at most MaxPartSize, 500Gi.
// A larger volume fails its backup before any parts are requested, and the
// agent is never asked for parts it refuses. A capture that has its parts
// goes on when its volume grows past the limit.
func TestBackupOfAVolumeOverTheUploadLimit(t *testing.T) {
	tests := []struct {
		name     string
		size     string
		grown    string // the volume's size once the Job started
		agent    bool   // the server's agent captures, not a Job
		partSize int64  // 0 when the backup fails
	}{
		{"500Gi", "500Gi", "", false, agentv1.MaxPartSize},
		{"501Gi", "501Gi", "", false, 0},
		{"501Gi captured by the agent", "501Gi", "", true, 0},
		{"a volume that grows past 500Gi during the capture", "500Gi", "600Gi", false, agentv1.MaxPartSize},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b, objs := backupObjects()
			srv := objs[0].(*v1alpha1.MinecraftServer)
			srv.Spec.Storage = &v1alpha1.Storage{Size: new(resource.MustParse(tt.size))}
			capturedBy := v1alpha1.BackupCapturedByAgent
			if !tt.agent {
				objs = withoutPod(objs)
				srv.Status.Runtime = &v1alpha1.RuntimeStatus{Image: optest.PaperImage}
				capturedBy = v1alpha1.BackupCapturedByOperator
			}
			runObjectStore(b, capturedBy)
			c := fakeClient(append(objs, b)...)
			mem := optest.NewMemoryStore()
			if _, err := mem.StartUpload(t.Context(), ".staging/"+string(b.UID)+"/archive"); err != nil {
				t.Fatal(err)
			}
			r := backupReconciler(c, mem, optest.NewAgents(mem))
			runPass(t, r, b)
			if tt.grown != "" {
				srv.Spec.Storage.Size = new(resource.MustParse(tt.grown))
				if err := c.Update(t.Context(), srv); err != nil {
					t.Fatal(err)
				}
				runPass(t, r, b)
			}
			b = optest.GetBackupFrom(t, c, optest.Key(b.Name))
			// The request Secret is what the backup Job's agent reads.
			secret := &corev1.Secret{}
			secretErr := c.Get(t.Context(), optest.Key(CaptureJobName(b)), secret)
			if tt.partSize == 0 {
				if c := meta.FindStatusCondition(b.Status.Conditions, v1alpha1.BackupConditionSucceeded); b.Status.Phase != v1alpha1.OperationFailed ||
					c == nil || !strings.Contains(c.Message, "500Gi") || mem.OpenUploads() != 0 || !apierrors.IsNotFound(secretErr) {
					t.Errorf("phase %s %+v, %d uploads left open, request Secret %v; want a failure naming 500Gi and no request",
						b.Status.Phase, b.Status.Conditions, mem.OpenUploads(), secretErr)
				}
				return
			}
			var req agentv1.JobRequest
			if secretErr == nil {
				secretErr = json.Unmarshal(secret.Data[agentv1.JobRequestFile], &req)
			}
			if b.Status.Phase != v1alpha1.OperationRunning || secretErr != nil || req.Backup == nil || req.Backup.Upload.PartSize != tt.partSize {
				t.Errorf("phase %s, request %+v, %v; want parts of %d bytes", b.Status.Phase, req.Backup, secretErr, tt.partSize)
			}
		})
	}
}

func TestUploadOrigin(t *testing.T) {
	parts := []string{"https://bucket.example:9443/part?partNumber=1&sig=one", "https://bucket.example:9443/part?partNumber=2&sig=two"}
	if origin, err := uploadOrigin(parts); err != nil || origin != "https://bucket.example:9443" {
		t.Fatalf("uploadOrigin(%q) = %q, %v; want only the authority", parts, origin, err)
	}
	for _, invalid := range [][]string{
		{parts[0], "https://other.example/part"},
		{"http://bucket.example:9443/part"},
		{"https://user@bucket.example:9443/part"},
	} {
		if origin, err := uploadOrigin(invalid); err == nil {
			t.Errorf("uploadOrigin(%q) = %q, want an error", invalid, origin)
		}
	}
}

// What a capture says it uploaded must be what the store has: a backup that
// completes can push out an older one.
func TestOnlyTheCapturedArchiveCompletes(t *testing.T) {
	data := optest.AgentArchive
	sum, tag := sha256.Sum256(data), md5.Sum(data)
	for _, tt := range []struct {
		name    string
		change  func(*agentv1.BackupOperation)
		message string // of the failure
	}{
		{"the same", func(*agentv1.BackupOperation) {}, ""},
		{"the last part got lost", func(op *agentv1.BackupOperation) { op.Parts, op.SizeBytes = 2, op.SizeBytes+5 }, "the store has 1 parts"},
		{"another archive", func(op *agentv1.BackupOperation) { op.SHA256 = strings.Repeat("0", 64) }, "not the one that was uploaded"},
		{"no checksum", func(op *agentv1.BackupOperation) { op.SHA256 = "" }, "no valid checksum"},
		{"a checksum that the API refuses", func(op *agentv1.BackupOperation) { op.SHA256 = strings.ToUpper(op.SHA256) }, "no valid checksum"},
		{"no parts", func(op *agentv1.BackupOperation) { op.Parts = 0 }, "no valid checksum"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b, objs := backupObjects()
			mem := optest.NewMemoryStore()
			staging := ".staging/" + string(b.UID) + "/archive"
			uploadID, _ := mem.StartUpload(t.Context(), staging)
			if err := mem.PutPart(uploadID, 1, data); err != nil {
				t.Fatal(err)
			}
			runObjectStore(b, v1alpha1.BackupCapturedByAgent)
			b.Annotations[annAgentStarted], b.Annotations[AnnotationUploadID] = "2026-12-05T10:00:00Z", uploadID
			verify, verifyPod := optest.FinishedJob(optest.OperatorNamespace, verifyJobName(b), string(b.UID),
				VerifyResult{SizeBytes: int64(len(data)), SHA256: hex.EncodeToString(sum[:]), ETag: hex.EncodeToString(tag[:])})
			verify.Spec.Template.Spec.Containers[0].Name, verifyPod.Status.ContainerStatuses[0].Name = "verify", "verify"
			c := fakeClient(append(objs, b, verify, verifyPod)...)
			fa := optest.NewAgents(mem)
			op := optest.Captured(string(b.UID), data)
			tt.change(&op)
			fa.Backups[string(b.UID)] = op
			runPass(t, backupReconciler(c, mem, fa), b)
			b = optest.GetBackupFrom(t, c, optest.Key(b.Name))
			want := v1alpha1.OperationCompleted
			if tt.message != "" {
				want = v1alpha1.OperationFailed
			}
			cond := meta.FindStatusCondition(b.Status.Conditions, v1alpha1.BackupConditionSucceeded)
			if b.Status.Phase != want || cond == nil || !strings.Contains(cond.Message, tt.message) {
				t.Errorf("phase %s: %+v", b.Status.Phase, b.Status.Conditions)
			}
			if _, err := mem.Stat(t.Context(), b.Status.ObjectStore.Key); (err == nil) != (tt.message == "") {
				t.Errorf("the final archive: %v", err)
			}
		})
	}
}

// The evidence of what was uploaded is in the status, so a user or a GitOps
// tool that clears the annotations doesn't turn the comparison off. Without
// evidence nothing completes.
func TestAStagedArchiveNeedsEvidence(t *testing.T) {
	data := optest.AgentArchive
	sum, tag := sha256.Sum256(data), md5.Sum(data)
	good := capturedBy(optest.Captured("", data))
	other := *good
	other.SHA256 = strings.Repeat("0", 64)
	for _, tt := range []struct {
		name     string
		captured *v1alpha1.CapturedArchive
		phase    v1alpha1.OperationPhase
		message  string
	}{
		{"the same", good, v1alpha1.OperationCompleted, ""},
		{"another", &other, v1alpha1.OperationFailed, "not the one that was uploaded"},
		{"none, from an older operator", nil, v1alpha1.OperationFailed, "an older operator completed the upload"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b, objs := backupObjects()
			mem := optest.NewMemoryStore()
			staging := ".staging/" + string(b.UID) + "/archive"
			uploadID, _ := mem.StartUpload(t.Context(), staging)
			if err := mem.PutPart(uploadID, 1, data); err != nil {
				t.Fatal(err)
			}
			if _, err := mem.CompleteUpload(t.Context(), staging, uploadID, 1<<20, objectstore.Uploaded{Parts: 1, SizeBytes: int64(len(data))}); err != nil {
				t.Fatal(err)
			}
			runObjectStore(b, v1alpha1.BackupCapturedByAgent)
			b.Annotations = nil
			b.Status.ObjectStore.Captured = tt.captured
			verify, verifyPod := optest.FinishedJob(optest.OperatorNamespace, verifyJobName(b), string(b.UID),
				VerifyResult{SizeBytes: int64(len(data)), SHA256: hex.EncodeToString(sum[:]), ETag: hex.EncodeToString(tag[:])})
			verify.Spec.Template.Spec.Containers[0].Name, verifyPod.Status.ContainerStatuses[0].Name = "verify", "verify"
			c := fakeClient(append(objs, b, verify, verifyPod)...)
			runPass(t, backupReconciler(c, mem, optest.NewAgents(mem)), b)
			b = optest.GetBackupFrom(t, c, optest.Key(b.Name))
			cond := meta.FindStatusCondition(b.Status.Conditions, v1alpha1.BackupConditionSucceeded)
			if b.Status.Phase != tt.phase || cond == nil || !strings.Contains(cond.Message, tt.message) {
				t.Errorf("phase %s: %+v", b.Status.Phase, b.Status.Conditions)
			}
		})
	}
}

// With an older CRD the API server drops the evidence. The upload then waits
// for the new CRD instead of completing without it.
func TestAnOlderCRDHoldsTheUpload(t *testing.T) {
	b, objs := backupObjects()
	mem := optest.NewMemoryStore()
	staging := ".staging/" + string(b.UID) + "/archive"
	uploadID, _ := mem.StartUpload(t.Context(), staging)
	if err := mem.PutPart(uploadID, 1, optest.AgentArchive); err != nil {
		t.Fatal(err)
	}
	runObjectStore(b, v1alpha1.BackupCapturedByAgent)
	b.Annotations[annAgentStarted], b.Annotations[AnnotationUploadID] = "2026-12-05T10:00:00Z", uploadID
	fa := optest.NewAgents(mem)
	fa.Backups[string(b.UID)] = optest.Captured(string(b.UID), optest.AgentArchive)
	c := fakeClientWith(interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
		if b, ok := obj.(*v1alpha1.MinecraftBackup); ok && b.Status.ObjectStore != nil {
			b.Status.ObjectStore.Captured = nil
		}
		return c.SubResource(sub).Update(ctx, obj, opts...)
	}}, append(objs, b)...)
	_, err := backupReconciler(c, mem, fa).reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key(b.Name)})
	if err == nil || !strings.Contains(err.Error(), "update the CRDs") {
		t.Errorf("err = %v", err)
	}
	if ids, err := mem.Uploads(t.Context(), staging); err != nil || len(ids) != 1 {
		t.Errorf("uploads = %v, %v, want the one that waits", ids, err)
	}
	if b := optest.GetBackupFrom(t, c, optest.Key(b.Name)); b.Status.Phase != v1alpha1.OperationRunning {
		t.Errorf("phase %s", b.Status.Phase)
	}
}
