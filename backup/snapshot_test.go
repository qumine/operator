package backup

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	agentv1 "github.com/qumine/operator/api/agent/v1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/agent"
	"github.com/qumine/operator/kube"
	"github.com/qumine/operator/optest"
	"github.com/qumine/operator/queue"
	"github.com/qumine/operator/workload"
)

func runningSnapshotObjects() (*v1alpha1.MinecraftBackup, []client.Object) {
	b, objs := backupObjects()
	for _, o := range objs {
		if loc, ok := o.(*v1alpha1.MinecraftBackupLocation); ok {
			loc.Spec = v1alpha1.MinecraftBackupLocationSpec{Method: v1alpha1.BackupVolumeSnapshot}
		}
	}
	b.Annotations = map[string]string{annClass: "publishing"}
	b.Status = v1alpha1.MinecraftBackupStatus{Phase: v1alpha1.OperationRunning, LocationName: "publishing",
		Method: v1alpha1.BackupVolumeSnapshot, CapturedBy: v1alpha1.BackupCapturedByAgent}
	return b, objs
}

// A snapshot backup only ever uses and deletes the VolumeSnapshot it
// created, deletes it whenever it ends without completing, and a server
// that stops after its resume was answered does not fail it.
func TestSnapshotBackups(t *testing.T) {
	objects := func(snap *unstructured.Unstructured, withPod bool) (*v1alpha1.MinecraftBackup, client.Client) {
		b, objs := runningSnapshotObjects()
		objs = slices.DeleteFunc(objs, func(o client.Object) bool {
			_, pod := o.(*corev1.Pod)
			return pod && !withPod
		})
		if withPod {
			lease := queue.Lease(objs[0].(*v1alpha1.MinecraftServer), string(b.UID))
			lease.Annotations = map[string]string{queue.AnnotationSavesPaused: "77777777-8888-4999-8aaa-bbbbbbbbbbbb/0"}
			objs = append(objs, lease)
		}
		objs = append(objs, b, &corev1.Namespace{Name: "games"})
		if snap != nil {
			objs = append(objs, snap)
		}
		return b, snapshotClient(objs...)
	}
	reconcileBackup := func(t *testing.T, c client.Client, b *v1alpha1.MinecraftBackup) {
		t.Helper()
		r := backupReconciler(c, optest.NewMemoryStore(), newFakeAgents())
		if _, err := r.reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key(b.Name)}); err != nil {
			t.Fatal(err)
		}
		_ = c.Get(t.Context(), optest.Key(b.Name), b)
	}
	snapshotExists := func(t *testing.T, c client.Client, name string) bool {
		t.Helper()
		snap := optest.VolumeSnapshot(name, "", "")
		err := c.Get(t.Context(), optest.Key(name), snap)
		if err != nil && !apierrors.IsNotFound(err) {
			t.Fatal(err)
		}
		return err == nil
	}
	const ours = "33333333-4444-4555-8666-777777777777" // backupObjects' backup UID
	cut := func(snap *unstructured.Unstructured, status map[string]any) *unstructured.Unstructured {
		snap.Object["status"] = status
		return snap
	}

	t.Run("a VolumeSnapshot it did not create is never adopted", func(t *testing.T) {
		snap := cut(optest.VolumeSnapshot("publishing-manual", "99999999-0000-4111-8222-333333333333", ""),
			map[string]any{"creationTime": "2026-12-01T10:00:00Z", "readyToUse": true})
		b, c := objects(snap, true)
		reconcileBackup(t, c, b)
		if b.Status.Phase != v1alpha1.OperationFailed || b.Status.VolumeSnapshot != nil || !snapshotExists(t, c, "publishing-manual") {
			t.Errorf("phase %s, snapshot %+v, kept %v", b.Status.Phase, b.Status.VolumeSnapshot, snapshotExists(t, c, "publishing-manual"))
		}
	})
	t.Run("a failed snapshot is deleted", func(t *testing.T) {
		snap := cut(optest.VolumeSnapshot("publishing-manual", "99999999-0000-4111-8222-333333333333", ours),
			map[string]any{"error": map[string]any{"message": "the CSI driver failed"}})
		b, c := objects(snap, true)
		reconcileBackup(t, c, b)
		if b.Status.Phase != v1alpha1.OperationFailed || snapshotExists(t, c, "publishing-manual") {
			t.Errorf("phase %s, snapshot kept %v", b.Status.Phase, snapshotExists(t, c, "publishing-manual"))
		}
	})
	t.Run("a cancelled backup deletes its snapshot", func(t *testing.T) {
		b, c := objects(optest.VolumeSnapshot("publishing-manual", "99999999-0000-4111-8222-333333333333", ours), true)
		if err := c.Delete(t.Context(), b); err != nil {
			t.Fatal(err)
		}
		reconcileBackup(t, c, b)
		if snapshotExists(t, c, "publishing-manual") {
			t.Error("the snapshot of a deleted backup was kept")
		}
	})
	t.Run("a deleted backup leaves a VolumeSnapshot that took its snapshot's name", func(t *testing.T) {
		b, c := objects(optest.VolumeSnapshot("publishing-manual", "99999999-0000-4111-8222-333333333333", ours), true)
		b.Status = v1alpha1.MinecraftBackupStatus{Phase: v1alpha1.OperationCompleted, LocationName: "publishing", Method: v1alpha1.BackupVolumeSnapshot,
			CapturedBy: v1alpha1.BackupCapturedByAgent, VolumeSnapshot: &v1alpha1.VolumeSnapshotReference{Name: "publishing-manual", UID: "88888888-0000-4111-8222-333333333333"}}
		if err := c.Status().Update(t.Context(), b); err != nil {
			t.Fatal(err)
		}
		if err := c.Delete(t.Context(), b); err != nil {
			t.Fatal(err)
		}
		reconcileBackup(t, c, b)
		if err := c.Get(t.Context(), optest.Key(b.Name), b); !apierrors.IsNotFound(err) || !snapshotExists(t, c, "publishing-manual") {
			t.Errorf("backup released: %v, snapshot kept %v", err, snapshotExists(t, c, "publishing-manual"))
		}
	})
	// Uploading a snapshot can take hours after the cut: meanwhile the
	// server may sleep, wake and start again.
	for _, by := range []v1alpha1.BackupCapturer{v1alpha1.BackupCapturedByAgent, v1alpha1.BackupCapturedByOperator} {
		t.Run("the cut releases a server captured by "+string(by), func(t *testing.T) {
			snap := cut(optest.VolumeSnapshot("publishing-manual", "99999999-0000-4111-8222-333333333333", ours),
				map[string]any{"creationTime": "2026-12-01T10:00:00Z", "readyToUse": false})
			b, c := objects(snap, by == v1alpha1.BackupCapturedByAgent)
			b.Status.CapturedBy = by
			if err := c.Status().Update(t.Context(), b); err != nil {
				t.Fatal(err)
			}
			reconcileBackup(t, c, b)
			srv := &v1alpha1.MinecraftServer{}
			if err := c.Get(t.Context(), optest.Key("publishing"), srv); err != nil {
				t.Fatal(err)
			}
			ops, err := queue.Pending(t.Context(), c, srv, []v1alpha1.MinecraftBackup{*b})
			if err != nil {
				t.Fatal(err)
			}
			if b.Status.Phase != v1alpha1.OperationRunning || queue.CaptureRunning(ops, by) {
				t.Errorf("phase %s, still a running capture after the cut (volumeSnapshot %+v)", b.Status.Phase, b.Status.VolumeSnapshot)
			}
		})
	}
	// The snapshot counts only once the paused process's agent answered
	// the resume.
	t.Run("a cut waits for the resume's answer", func(t *testing.T) {
		snap := cut(optest.VolumeSnapshot("publishing-manual", "99999999-0000-4111-8222-333333333333", ours),
			map[string]any{"creationTime": "2026-12-01T10:00:00Z", "readyToUse": true, "restoreSize": "1Gi"})
		b, c := objects(snap, true)
		pod := &corev1.Pod{}
		if err := c.Get(t.Context(), optest.Key("publishing-0"), pod); err != nil {
			t.Fatal(err)
		}
		pod.Status.Conditions[0].Status = corev1.ConditionFalse
		if err := c.Status().Update(t.Context(), pod); err != nil {
			t.Fatal(err)
		}
		reconcileBackup(t, c, b)
		if b.Status.Phase != v1alpha1.OperationRunning || b.Status.VolumeSnapshot == nil {
			t.Errorf("phase %s %+v, cut %+v; want Running with the cut recorded", b.Status.Phase, b.Status.Conditions, b.Status.VolumeSnapshot)
		}
	})
	t.Run("a snapshot deleted after the cut is not cut again", func(t *testing.T) {
		b, c := objects(nil, false)
		srv := &v1alpha1.MinecraftServer{}
		if err := c.Get(t.Context(), optest.Key("publishing"), srv); err != nil {
			t.Fatal(err)
		}
		if err := c.Create(t.Context(), workload.PersistentVolumeClaim(srv, resource.MustParse("10Gi"), nil)); err != nil {
			t.Fatal(err)
		}
		b.Status.CapturedBy = v1alpha1.BackupCapturedByOperator
		b.Status.VolumeSnapshot = &v1alpha1.VolumeSnapshotReference{Name: "publishing-manual", UID: "99999999-0000-4111-8222-333333333333"}
		if err := c.Status().Update(t.Context(), b); err != nil {
			t.Fatal(err)
		}
		reconcileBackup(t, c, b)
		if b.Status.Phase != v1alpha1.OperationFailed || snapshotExists(t, c, "publishing-manual") {
			t.Errorf("phase %s, a new snapshot %v", b.Status.Phase, snapshotExists(t, c, "publishing-manual"))
		}
	})
	t.Run("a server that stops after the cut", func(t *testing.T) {
		snap := cut(optest.VolumeSnapshot("publishing-manual", "99999999-0000-4111-8222-333333333333", ours),
			map[string]any{"creationTime": "2026-12-01T10:00:00Z", "readyToUse": true, "restoreSize": "1Gi"})
		b, c := objects(snap, false)
		reconcileBackup(t, c, b)
		if b.Status.Phase != v1alpha1.OperationCompleted || b.Status.VolumeSnapshot == nil {
			t.Errorf("phase %s %+v", b.Status.Phase, b.Status.Conditions)
		}
	})
	// A restore finds a snapshot backup's data by its recorded snapshot.
	t.Run("a ready snapshot without its cut time", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			snap := cut(optest.VolumeSnapshot("publishing-manual", "99999999-0000-4111-8222-333333333333", ours), map[string]any{"readyToUse": true})
			snap.SetCreationTimestamp(metav1.Now())
			b, c := objects(snap, false)
			r := backupReconciler(c, optest.NewMemoryStore(), newFakeAgents())
			for _, want := range []v1alpha1.OperationPhase{v1alpha1.OperationRunning, v1alpha1.OperationFailed} {
				if _, err := r.reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key(b.Name)}); err != nil {
					t.Fatal(err)
				}
				if err := c.Get(t.Context(), optest.Key(b.Name), b); err != nil {
					t.Fatal(err)
				}
				if b.Status.Phase != want {
					t.Fatalf("phase %s %+v, snapshot %+v; want %s", b.Status.Phase, b.Status.Conditions, b.Status.VolumeSnapshot, want)
				}
				time.Sleep(maxCutWait)
			}
		})
	})
	// The cut released the server, which may be deleted, or its class or
	// location removed, while the snapshot uploads.
	t.Run("a cut snapshot completes without its server, class and location", func(t *testing.T) {
		snap := cut(optest.VolumeSnapshot("publishing-manual", "99999999-0000-4111-8222-333333333333", ours),
			map[string]any{"creationTime": "2026-12-01T10:00:00Z", "readyToUse": true})
		b, c := objects(snap, false)
		b.Status.VolumeSnapshot = &v1alpha1.VolumeSnapshotReference{Name: "publishing-manual", UID: "99999999-0000-4111-8222-333333333333"}
		if err := c.Status().Update(t.Context(), b); err != nil {
			t.Fatal(err)
		}
		for _, o := range []client.Object{
			&v1alpha1.MinecraftServer{Name: "publishing", Namespace: "games"},
			&v1alpha1.MinecraftServerClass{Name: "publishing"},
			&v1alpha1.MinecraftBackupLocation{Name: "publishing"},
		} {
			if err := c.Delete(t.Context(), o); err != nil {
				t.Fatal(err)
			}
		}
		reconcileBackup(t, c, b)
		if b.Status.Phase != v1alpha1.OperationCompleted || !snapshotExists(t, c, "publishing-manual") {
			t.Errorf("phase %s %+v, snapshot kept %v", b.Status.Phase, b.Status.Conditions, snapshotExists(t, c, "publishing-manual"))
		}
	})
}

// A snapshot backup pauses a running server's saves for a bounded time: a
// snapshot that is rejected, cannot be created or is never cut fails the
// backup and saving resumes. Without its volume it never pauses them, and a
// stopped volume's uncut snapshot fails instead of holding the server.
func TestSnapshotBackupsBoundTheSavePause(t *testing.T) {
	quota := apierrors.NewForbidden(schema.GroupResource{Group: kube.VolumeSnapshotGVK.Group, Resource: "volumesnapshots"}, "publishing-manual",
		errors.New("exceeded quota"))
	tests := []struct {
		name      string
		createErr error
		noVolume  bool
		stopped   bool
		// wait is how long the snapshot takes after the flush.
		wait time.Duration
	}{
		{name: "a rejected snapshot", createErr: quota},
		{name: "a snapshot that cannot be created", createErr: apierrors.NewServiceUnavailable("overloaded"), wait: maxSavePause},
		{name: "a snapshot that is never cut", wait: maxSavePause},
		{name: "a missing volume", noVolume: true},
		{name: "a stopped volume's snapshot that is never cut", stopped: true, wait: maxCutWait},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b, objs := runningSnapshotObjects()
				srv := objs[0].(*v1alpha1.MinecraftServer)
				if tt.stopped {
					objs = slices.DeleteFunc(objs, func(o client.Object) bool { _, pod := o.(*corev1.Pod); return pod })
					b.Status.CapturedBy = v1alpha1.BackupCapturedByOperator
				}
				objs = append(objs, b, &corev1.Namespace{Name: "games"})
				if !tt.noVolume {
					objs = append(objs, workload.PersistentVolumeClaim(srv, resource.MustParse("10Gi"), nil))
				}
				c := fakeBuilder(objs...).WithRESTMapper(optest.SnapshotMapper()).WithInterceptorFuncs(interceptor.Funcs{
					Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
						if u, ok := obj.(*unstructured.Unstructured); ok && u.GroupVersionKind() == kube.VolumeSnapshotGVK {
							if tt.createErr != nil {
								return tt.createErr
							}
							u.SetCreationTimestamp(metav1.Now()) // as the API server does
						}
						return c.Create(ctx, obj, opts...)
					}}).Build()
				fa := newFakeAgents()
				r := backupReconciler(c, optest.NewMemoryStore(), fa)
				for _, wait := range []time.Duration{0, tt.wait} {
					time.Sleep(wait)
					_, _ = r.reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key(b.Name)})
				}
				if err := c.Get(t.Context(), optest.Key(b.Name), b); err != nil {
					t.Fatal(err)
				}
				cmds := fa.Sent(optest.Keyring.Token(srv))
				if b.Status.Phase != v1alpha1.OperationFailed || optest.SavesLeftOff(cmds) || tt.noVolume && len(cmds) > 0 {
					t.Errorf("phase %s %+v, calls %v", b.Status.Phase, b.Status.Conditions, cmds)
				}
			})
		})
	}
}

// headerTimeout is how the agent client fails a request whose answer
// takes longer than its transport's ResponseHeaderTimeout.
var headerTimeout = &url.Error{Op: "Post", URL: "http://10.0.0.12:8080", Err: timeoutError{}}

type timeoutError struct{}

func (timeoutError) Error() string   { return "net/http: timeout awaiting response headers" }
func (timeoutError) Timeout() bool   { return true }
func (timeoutError) Temporary() bool { return true }

// A live snapshot is requested only once the server's agent answered the
// pause, its world flushed. A pause never answered fails the backup at the
// pause's deadline, asked again every 5 seconds meanwhile; one the agent
// refused, also when it answers a repeat with the failed flush, or an agent
// without the pause API, at once; and saving resumes.
func TestSnapshotWaitsForAConfirmedFlush(t *testing.T) {
	refused := &agent.StatusError{Method: http.MethodPost, Path: agentv1.PathPause, Code: http.StatusInternalServerError,
		Message: "save-all flush: Unable to save the game"}
	reset := errors.New("connection reset by peer")
	tests := []struct {
		name      string
		pauseErrs []error // of each pass
		passes    []time.Duration
		message   string
	}{
		{name: "never answered", pauseErrs: []error{reset, reset, reset}, passes: []time.Duration{0, 10 * time.Second, maxSavePause}},
		{name: "refused", pauseErrs: []error{refused}, passes: []time.Duration{0}, message: "Unable to save the game"},
		{name: "refused once the client stopped waiting", pauseErrs: []error{headerTimeout, refused}, passes: []time.Duration{0, backupPollInterval},
			message: "Unable to save the game"},
		{name: "an agent without the pause API", pauseErrs: []error{agent.ErrNotFound}, passes: []time.Duration{0}, message: "predates the save pause API"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b, objs := runningSnapshotObjects()
				srv := objs[0].(*v1alpha1.MinecraftServer)
				c := snapshotClient(append(objs, b, workload.PersistentVolumeClaim(srv, resource.MustParse("10Gi"), nil),
					&corev1.Namespace{Name: "games"})...)
				fa := newFakeAgents()
				r := backupReconciler(c, optest.NewMemoryStore(), fa)
				for i, wait := range tt.passes {
					time.Sleep(wait)
					fa.PauseErr = tt.pauseErrs[i]
					res, err := r.reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key(b.Name)})
					if err := c.Get(t.Context(), optest.Key(b.Name), optest.VolumeSnapshot(b.Name, "", "")); !apierrors.IsNotFound(err) {
						t.Fatalf("snapshot requested without a confirmed flush (%v)", err)
					}
					if i < len(tt.passes)-1 && (err != nil || res.RequeueAfter != backupPollInterval) {
						t.Errorf("pass %d returned %+v, %v; want it asked again in %s", i, res, err, backupPollInterval)
					}
				}
				b = optest.GetBackupFrom(t, c, optest.Key(b.Name))
				if cond := meta.FindStatusCondition(b.Status.Conditions, v1alpha1.BackupConditionSucceeded); b.Status.Phase != v1alpha1.OperationFailed ||
					cond == nil || !strings.Contains(cond.Message, tt.message) {
					t.Errorf("phase %s %+v, want Failed (%q)", b.Status.Phase, b.Status.Conditions, tt.message)
				}
				if cmds := fa.Sent(optest.Keyring.Token(srv)); optest.SavesLeftOff(cmds) {
					t.Errorf("calls %v, want saves resumed", cmds)
				}
			})
		})
	}
}

// A server whose agent does not answer the pause holds a backup worker
// only briefly in each pass, not until the pause's deadline (other
// servers' backups wait for a worker): later passes ask again, and the
// backup fails at the deadline with saving resumed.
func TestUnansweredSavesHoldNoWorker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, objs := runningSnapshotObjects()
		srv := objs[0].(*v1alpha1.MinecraftServer)
		c := snapshotClient(append(objs, b, workload.PersistentVolumeClaim(srv, resource.MustParse("10Gi"), nil),
			&corev1.Namespace{Name: "games"})...)
		fa := newFakeAgents()
		fa.Stall = true
		r := backupReconciler(c, optest.NewMemoryStore(), fa)
		began := time.Now()
		res, err := r.reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key(b.Name)})
		if held := time.Since(began); held > time.Minute || err != nil || res.RequeueAfter == 0 {
			t.Errorf("the pass held its worker for %s and returned %+v, %v; want a requeue within a minute", held, res, err)
		}
		if b := optest.GetBackupFrom(t, c, optest.Key(b.Name)); b.Status.Phase != v1alpha1.OperationRunning {
			t.Errorf("phase %s %+v, want Running until the pause's deadline", b.Status.Phase, b.Status.Conditions)
		}
		time.Sleep(maxSavePause)
		_, _ = r.reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key(b.Name)})
		if b := optest.GetBackupFrom(t, c, optest.Key(b.Name)); b.Status.Phase != v1alpha1.OperationFailed {
			t.Errorf("phase %s %+v, want Failed at the pause's deadline", b.Status.Phase, b.Status.Conditions)
		}
		if cmds := fa.Sent(optest.Keyring.Token(srv)); optest.SavesLeftOff(cmds) {
			t.Errorf("calls %v, want saves resumed", cmds)
		}
	})
}

// A snapshot backup pauses the process it cuts: a replacement Pod or a
// container restarted in place saves until it is paused itself before the
// snapshot is requested, and one that appears after the request fails the
// backup, which deletes that snapshot.
func TestSnapshotPausesEveryProcess(t *testing.T) {
	const ours = "33333333-4444-4555-8666-777777777777"   // backupObjects' backup UID
	const podUID = "77777777-8888-4999-8aaa-bbbbbbbbbbbb" // backupObjects' server Pod, restarted once below
	paused := map[string]string{                          // the record of the paused process, by what runs now
		"a replaced Pod":        "cccccccc-dddd-4eee-8fff-000000000000/0",
		"a restarted container": podUID + "/0",
	}
	snaps := []struct {
		name   string
		status map[string]any // the requested snapshot's status, nil for none
	}{
		{name: "before the snapshot is requested"},
		{name: "a snapshot requested before", status: map[string]any{"readyToUse": false}},
		{name: "a cut not recorded yet", status: map[string]any{"creationTime": "now", "readyToUse": false}},
	}
	for what, record := range paused {
		for _, snap := range snaps {
			t.Run(what+"/"+snap.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					b, objs := runningSnapshotObjects()
					srv := objs[0].(*v1alpha1.MinecraftServer)
					objs[1].(*corev1.Pod).Status.ContainerStatuses[0].RestartCount = 1
					now := time.Now()
					lease := queue.Lease(srv, string(b.UID))
					lease.Annotations = map[string]string{queue.AnnotationSavesPaused: record, queue.AnnotationSavesPauseDeadline: now.Add(4 * time.Minute).Format(time.RFC3339),
						queue.AnnotationSavesFlushConfirmed: now.Add(-time.Minute).Format(time.RFC3339)}
					objs = append(objs, b, lease, workload.PersistentVolumeClaim(srv, resource.MustParse("10Gi"), nil))
					if snap.status != nil {
						vs := optest.VolumeSnapshot(b.Name, "99999999-0000-4111-8222-333333333333", ours)
						vs.SetCreationTimestamp(metav1.NewTime(now.Add(-time.Second)))
						status := maps.Clone(snap.status)
						if _, cut := status["creationTime"]; cut {
							status["creationTime"] = now.Format(time.RFC3339)
						}
						vs.Object["status"] = status
						objs = append(objs, vs)
					}
					c := snapshotClient(objs...)
					fa := newFakeAgents()
					r := backupReconciler(c, optest.NewMemoryStore(), fa)
					if _, err := r.reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key(b.Name)}); err != nil {
						t.Fatal(err)
					}
					snapErr := c.Get(t.Context(), optest.Key(b.Name), optest.VolumeSnapshot(b.Name, "", ""))
					if err := c.Get(t.Context(), optest.Key(b.Name), b); err != nil {
						t.Fatal(err)
					}
					cmds := fa.Sent(optest.Keyring.Token(srv))
					if snap.status == nil {
						// The fake agent answers the pause, so the snapshot follows it.
						if snapErr != nil || !slices.Equal(cmds, []string{"pause"}) {
							t.Errorf("snapshot %v; the running process's agent got %v", snapErr, cmds)
						}
						return
					}
					if b.Status.Phase != v1alpha1.OperationFailed || b.Status.VolumeSnapshot != nil || !apierrors.IsNotFound(snapErr) {
						t.Errorf("phase %s %+v, cut %+v, snapshot %v; want Failed without its snapshot", b.Status.Phase, b.Status.Conditions,
							b.Status.VolumeSnapshot, snapErr)
					}
				})
			})
		}
	}
}

// A snapshot is the backup only if it was cut while the server's saves
// were paused. A backup decided to fail stays failing when deleting its
// snapshot fails and the snapshot reports a cut afterwards, and a cut after
// the pause's deadline fails the backup, also when it is seen only later.
// A cut in time fails it too when the agent's own deadline resumed saves
// before the operator did (the operator was gone), or when the paused Pod is
// gone before its agent answered the resume.
func TestFailedSnapshotNeverCompletes(t *testing.T) {
	const ours = "33333333-4444-4555-8666-777777777777" // backupObjects' backup UID
	tests := []struct {
		name       string
		cut, now   time.Duration // after the pause's deadline
		deleteFail bool
		expired    bool // the agent answers the resume so
		gone       bool // the paused Pod is deleted before the resume
		notFound   bool // the agent answers the resume 404
	}{
		{name: "a failure whose snapshot is deleted on a retry", cut: -time.Minute, deleteFail: true},
		{name: "a cut after the pause's deadline", cut: time.Second, now: time.Hour},
		{name: "a pause the agent's deadline ended", cut: -4 * time.Minute, now: 10 * time.Minute, expired: true},
		{name: "a paused Pod gone before the resume", cut: -4 * time.Minute, now: 10 * time.Minute, gone: true},
		{name: "a resume answered 404", cut: -4 * time.Minute, now: -3 * time.Minute, notFound: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				deadline := time.Now().Add(5 * time.Minute)
				b, objs := runningSnapshotObjects()
				srv, pod := objs[0].(*v1alpha1.MinecraftServer), objs[1].(*corev1.Pod)
				if tt.gone {
					objs = slices.Delete(objs, 1, 2)
				}
				lease := queue.Lease(srv, string(b.UID))
				lease.Annotations = map[string]string{queue.AnnotationSavesPaused: workload.Session(pod), queue.AnnotationSavesPauseDeadline: deadline.Format(time.RFC3339),
					queue.AnnotationSavesFlushConfirmed: deadline.Add(-maxSavePause).Format(time.RFC3339)}
				snap := optest.VolumeSnapshot(b.Name, "99999999-0000-4111-8222-333333333333", ours)
				snap.SetCreationTimestamp(metav1.NewTime(deadline.Add(-4 * time.Minute)))
				snap.Object["status"] = map[string]any{"readyToUse": false}
				cut := func(after time.Duration) {
					t.Helper()
					snap.Object["status"] = map[string]any{"creationTime": deadline.Add(after).Format(time.RFC3339), "readyToUse": true, "restoreSize": "1Gi"}
				}
				if !tt.deleteFail {
					cut(tt.cut)
				}
				deletes := 0
				c := fakeBuilder(append(objs, b, lease, snap, workload.PersistentVolumeClaim(srv, resource.MustParse("10Gi"), nil),
					&corev1.Namespace{Name: "games"})...).WithRESTMapper(optest.SnapshotMapper()).WithInterceptorFuncs(interceptor.Funcs{
					Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
						if u, ok := obj.(*unstructured.Unstructured); ok && u.GroupVersionKind() == kube.VolumeSnapshotGVK && tt.deleteFail {
							if deletes++; deletes == 1 {
								return apierrors.NewServiceUnavailable("overloaded")
							}
						}
						return c.Delete(ctx, obj, opts...)
					}}).Build()
				fa := newFakeAgents()
				fa.Expired = tt.expired
				if tt.notFound {
					fa.ResumeErr = agent.ErrNotFound
				}
				r := backupReconciler(c, optest.NewMemoryStore(), fa)
				time.Sleep(time.Until(deadline.Add(tt.now)))
				_, _ = r.reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key(b.Name)})
				if tt.deleteFail {
					if err := c.Get(t.Context(), optest.Key(snap.GetName()), snap); err != nil {
						t.Fatal(err)
					}
					cut(tt.cut)
					if err := c.Update(t.Context(), snap); err != nil {
						t.Fatal(err)
					}
					_, _ = r.reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key(b.Name)})
				}
				b = optest.GetBackupFrom(t, c, optest.Key(b.Name))
				// The cut is recorded before the resume answers.
				if b.Status.Phase != v1alpha1.OperationFailed || (b.Status.VolumeSnapshot != nil) != (tt.expired || tt.gone || tt.notFound) {
					t.Errorf("phase %s %+v, cut %+v; want Failed", b.Status.Phase, b.Status.Conditions, b.Status.VolumeSnapshot)
				}
				if cond := meta.FindStatusCondition(b.Status.Conditions, v1alpha1.BackupConditionSucceeded); tt.expired &&
					(cond == nil || !strings.Contains(cond.Message, "own deadline")) {
					t.Errorf("conditions %+v, want the agent's deadline named", b.Status.Conditions)
				}
				if cond := meta.FindStatusCondition(b.Status.Conditions, v1alpha1.BackupConditionSucceeded); tt.gone &&
					(cond == nil || !strings.Contains(cond.Message, "was gone")) {
					t.Errorf("conditions %+v, want the paused process named gone", b.Status.Conditions)
				}
				if cmds, want := fa.Sent(optest.Keyring.Token(srv)), []string{"resume"}; !tt.gone && !tt.notFound && !slices.Equal(cmds, want) ||
					tt.gone && len(cmds) != 0 {
					t.Errorf("calls %v, want a resume unless the Pod is gone", cmds)
				}
				// Cleanup and the queue are released.
				if err := c.Get(t.Context(), optest.Key(snap.GetName()), snap); !apierrors.IsNotFound(err) {
					t.Errorf("the failed backup's snapshot: %v", err)
				}
				if err := c.Get(t.Context(), optest.Key(lease.Name), lease); err != nil || queue.PauseOf(lease, b).Owed() {
					t.Errorf("the Lease still owes a resume: %v %v", lease.Annotations, err)
				}
			})
		})
	}
}

// The cut is recorded before saves resume. A pass whose record failed
// retries without a resume time to compare the storage's cut time with:
// one a fraction of a second after it, in another clock, is a good cut.
func TestSnapshotCutIsRecordedBeforeSavesResume(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const ours = "33333333-4444-4555-8666-777777777777" // backupObjects' backup UID
		time.Sleep(10600 * time.Millisecond)
		now := time.Now()
		b, objs := runningSnapshotObjects()
		srv, pod := objs[0].(*v1alpha1.MinecraftServer), objs[1].(*corev1.Pod)
		lease := queue.Lease(srv, string(b.UID))
		lease.Annotations = map[string]string{queue.AnnotationSavesPaused: workload.Session(pod), queue.AnnotationSavesPauseDeadline: now.Add(4 * time.Minute).Format(time.RFC3339),
			queue.AnnotationSavesFlushConfirmed: now.Add(-10 * time.Second).Format(time.RFC3339)}
		snap := optest.VolumeSnapshot(b.Name, "99999999-0000-4111-8222-333333333333", ours)
		snap.SetCreationTimestamp(metav1.NewTime(now.Add(-5 * time.Second)))
		snap.Object["status"] = map[string]any{"creationTime": now.Add(-100 * time.Millisecond).Format(time.RFC3339Nano), "readyToUse": false}
		c := fakeBuilder(append(objs, b, lease, snap, workload.PersistentVolumeClaim(srv, resource.MustParse("10Gi"), nil),
			&corev1.Namespace{Name: "games"})...).
			WithRESTMapper(optest.SnapshotMapper()).WithInterceptorFuncs(optest.FailingStatusWrite()).Build()
		fa := newFakeAgents()
		r := backupReconciler(c, optest.NewMemoryStore(), fa)
		req := reconcile.Request{NamespacedName: optest.Key(b.Name)}
		if _, err := r.reconcile(t.Context(), req); !apierrors.IsConflict(err) {
			t.Fatalf("first pass = %v, want the injected conflict", err)
		}
		if cmds := fa.Sent(optest.Keyring.Token(srv)); len(cmds) != 0 {
			t.Fatalf("agent calls before the cut was recorded: %v", cmds)
		}
		if _, err := r.reconcile(t.Context(), req); err != nil {
			t.Fatal(err)
		}
		if b := optest.GetBackupFrom(t, c, optest.Key(b.Name)); b.Status.Phase != v1alpha1.OperationRunning || b.Status.VolumeSnapshot == nil {
			t.Errorf("phase %s %+v, cut %+v; want Running with the cut recorded", b.Status.Phase, b.Status.Conditions, b.Status.VolumeSnapshot)
		}
		if cmds := fa.Sent(optest.Keyring.Token(srv)); !slices.Equal(cmds, []string{"resume"}) {
			t.Errorf("calls %v, want a resume", cmds)
		}
	})
}

// A pause lives in the server's process: a container restarted in place
// saves again by itself, and is not owed a resume, which would hold the
// backup (and its server's queue) until a crash-looping container comes
// back.
func TestRestartedContainerIsNotOwedSaveOn(t *testing.T) {
	b, objs := runningSnapshotObjects()
	srv, pod := objs[0].(*v1alpha1.MinecraftServer), objs[1].(*corev1.Pod)
	c := snapshotClient(append(objs, b, workload.PersistentVolumeClaim(srv, resource.MustParse("10Gi"), nil),
		&corev1.Namespace{Name: "games"})...)
	fa := newFakeAgents()
	r := backupReconciler(c, optest.NewMemoryStore(), fa)
	if _, err := r.reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key(b.Name)}); err != nil {
		t.Fatal(err)
	}
	if cmds := fa.Sent(optest.Keyring.Token(srv)); !optest.SavesLeftOff(cmds) {
		t.Fatalf("calls %v, want saves paused", cmds)
	}
	if err := c.Get(t.Context(), optest.Key(pod.Name), pod); err != nil {
		t.Fatal(err)
	}
	pod.Status.Conditions[0].Status = corev1.ConditionFalse
	pod.Status.ContainerStatuses[0] = corev1.ContainerStatus{Name: "server", RestartCount: 1,
		State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}}
	if err := c.Status().Update(t.Context(), pod); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(t.Context(), b); err != nil {
		t.Fatal(err)
	}
	if _, err := r.reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key(b.Name)}); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(t.Context(), optest.Key(b.Name), b); !apierrors.IsNotFound(err) {
		t.Errorf("the backup waits to resume a process that was never paused: %v", err)
	}
}

// The pause and the resume name the process from an uncached read of its
// Pod. A cache behind a restart would record the process before it, and
// the one that was paused would never be resumed.
func TestSavePauseNamesTheLiveProcess(t *testing.T) {
	b, objs := runningSnapshotObjects()
	srv := objs[0].(*v1alpha1.MinecraftServer)
	objs[1].(*corev1.Pod).Status.ContainerStatuses[0].RestartCount = 1
	c := snapshotClient(append(objs, b, workload.PersistentVolumeClaim(srv, resource.MustParse("10Gi"), nil),
		&corev1.Namespace{Name: "games"})...)
	behind := true
	cache := interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := c.Get(ctx, k, obj, opts...); err != nil {
				return err
			}
			if pod, ok := obj.(*corev1.Pod); ok && behind {
				pod.Status.ContainerStatuses[0].RestartCount = 0
			}
			return nil
		}})
	fa := newFakeAgents()
	r := backupReconciler(c, optest.NewMemoryStore(), fa)
	r.Client = cache
	if _, err := r.reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key(b.Name)}); err != nil {
		t.Fatal(err)
	}
	behind = false
	if err := c.Delete(t.Context(), b); err != nil {
		t.Fatal(err)
	}
	if _, err := r.reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key(b.Name)}); err != nil {
		t.Fatal(err)
	}
	if cmds := fa.Sent(optest.Keyring.Token(srv)); len(cmds) == 0 || optest.SavesLeftOff(cmds) {
		t.Errorf("calls %v, want saves paused and resumed", cmds)
	}
}

// The resume a snapshot owes is recorded on the server's operation Lease,
// which users do not edit: a backup whose annotations are cleared once its
// snapshot was requested still resumes the paused server's saves when it
// fails, and holds the server's queue until it did.
func TestSaveOnSurvivesClearedAnnotations(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, objs := runningSnapshotObjects()
		srv := objs[0].(*v1alpha1.MinecraftServer)
		next := &v1alpha1.MinecraftBackup{Name: "publishing-next", Namespace: "games", UID: "44444444-5555-4666-8777-888888888888",
			Spec: v1alpha1.MinecraftBackupSpec{ServerName: "publishing", ServerUID: v1alpha1.UID(srv.UID)}}
		c := snapshotClient(append(objs, b, next, workload.PersistentVolumeClaim(srv, resource.MustParse("10Gi"), nil),
			queue.Lease(srv, string(b.UID)), &corev1.Namespace{Name: "games"})...)
		fa := newFakeAgents()
		r := backupReconciler(c, optest.NewMemoryStore(), fa)
		reconcileBackup := func() {
			t.Helper()
			_, _ = r.reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key(b.Name)})
		}
		reconcileBackup()
		if err := c.Get(t.Context(), optest.Key(b.Name), optest.VolumeSnapshot(b.Name, "", "")); err != nil {
			t.Fatalf("no snapshot requested: %v", err)
		}
		if err := c.Get(t.Context(), optest.Key(b.Name), b); err != nil {
			t.Fatal(err)
		}
		b.Annotations = nil
		if err := c.Update(t.Context(), b); err != nil {
			t.Fatal(err)
		}
		fa.ResumeErr = errors.New("connection refused")
		time.Sleep(maxSavePause)
		reconcileBackup()
		if b := optest.GetBackupFrom(t, c, optest.Key(b.Name)); b.Status.Phase != v1alpha1.OperationFailed {
			t.Fatalf("phase %s %+v, want Failed once the snapshot was not cut", b.Status.Phase, b.Status.Conditions)
		}
		if turn, _, err := queue.Admit(t.Context(), c, c, srv, next); err != nil || turn {
			t.Errorf("turn of the next backup = %v, %v; want to wait for the resume", turn, err)
		}
		fa.ResumeErr = nil
		reconcileBackup()
		if cmds := fa.Sent(optest.Keyring.Token(srv)); optest.SavesLeftOff(cmds) {
			t.Errorf("calls %v, want saves resumed", cmds)
		}
		if turn, _, err := queue.Admit(t.Context(), c, c, srv, next); err != nil || !turn {
			t.Errorf("turn of the next backup = %v, %v; want its turn once saves resumed", turn, err)
		}
	})
}
