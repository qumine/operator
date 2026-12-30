package backup

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/agent"
	"github.com/qumine/operator/kube"
	"github.com/qumine/operator/objectstore"
	"github.com/qumine/operator/optest"
	"github.com/qumine/operator/queue"
)

// A backup expires at the earliest of spec.retainUntil and its class's
// retention for its trigger; deleting it earlier loses data.
func TestExpiration(t *testing.T) {
	class := &v1alpha1.MinecraftServerClass{Name: "retaining",
		Spec: v1alpha1.MinecraftServerClassSpec{Backups: &v1alpha1.ClassBackups{LocationName: "default",
			AutomaticBackupRetention: &metav1.Duration{Duration: 48 * time.Hour}, FinalBackupRetention: &metav1.Duration{Duration: 240 * time.Hour}}}}
	tests := []struct {
		name        string
		trigger     v1alpha1.BackupTrigger
		failed      bool
		retainUntil time.Duration // after completion
		orphaned    time.Duration // after completion
		want        time.Duration // after completion; 0 never expires
	}{
		{name: "a manual backup is kept", trigger: v1alpha1.BackupManual},
		{name: "retainUntil", trigger: v1alpha1.BackupManual, retainUntil: 2 * time.Hour, want: 2 * time.Hour},
		{name: "the earlier of retainUntil and the retention", trigger: v1alpha1.BackupBeforeUpdate, retainUntil: 72 * time.Hour, want: 48 * time.Hour},
		{name: "the class's final retention", trigger: v1alpha1.BackupFinal, want: 240 * time.Hour},
		{name: "a failed backup is kept a week", trigger: v1alpha1.BackupManual, failed: true, want: 7 * 24 * time.Hour},
		{name: "an orphaned backup is kept for the final retention", trigger: v1alpha1.BackupManual, orphaned: time.Hour, want: 241 * time.Hour},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			completed := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
			r := &Reconciler{Client: fakeClient(class)}
			b := &v1alpha1.MinecraftBackup{Annotations: map[string]string{annClass: class.Name},
				Spec:   v1alpha1.MinecraftBackupSpec{Trigger: tt.trigger},
				Status: v1alpha1.MinecraftBackupStatus{Phase: v1alpha1.OperationCompleted, CompletionTime: &metav1.Time{Time: completed}}}
			if tt.failed {
				b.Status.Phase = v1alpha1.OperationFailed
			}
			if tt.retainUntil > 0 {
				b.Spec.RetainUntil = &metav1.Time{Time: completed.Add(tt.retainUntil)}
			}
			if tt.orphaned > 0 {
				b.Annotations[AnnotationOrphanedAt] = completed.Add(tt.orphaned).Format(time.RFC3339)
			}
			got, err := r.expiration(t.Context(), b)
			if err != nil {
				t.Fatal(err)
			}
			var want *metav1.Time
			if tt.want > 0 {
				want = &metav1.Time{Time: completed.Add(tt.want)}
			}
			if !got.Equal(want) {
				t.Errorf("expiration = %v, want %v", got, want)
			}
		})
	}
}

// A hold keeps a completed backup past its expiry, for a bounded time, once the
// status says so. The deletion of an expired one goes only for what was read: a
// hold that came after the cache's last look survives it.
func TestHeldBackup(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	at := func(d time.Duration) *metav1.Time { return &metav1.Time{Time: now.Add(d)} }
	const day = 24 * time.Hour
	for _, tt := range []struct {
		name          string
		expires, hold time.Duration
		held          *metav1.Time // nil: not held
		gone          bool
		late          bool // the hold isn't in the cache yet
		confirmed     time.Duration
	}{
		{name: "past its expiry", expires: -time.Hour, hold: day, held: at(day)},
		{name: "before its expiry", expires: day, hold: 2 * day, held: at(2 * day)},
		{name: "longer than a hold lasts", expires: -time.Hour, hold: 30 * day, held: at(7*day - time.Hour)},
		{name: "past what a hold can last", expires: -8 * day, hold: day, gone: true},
		{name: "over", expires: -time.Hour, hold: -time.Minute, gone: true},
		// The class's retention was shortened after the hold was confirmed.
		{name: "confirmed before the expiry moved", expires: -20 * day, hold: 5 * day, confirmed: 5 * day, held: at(5 * day)},
		{name: "confirmed, then asked for less", expires: -20 * day, hold: day, confirmed: 5 * day, held: at(day)},
		{name: "confirmed, then given up", expires: -20 * day, hold: -time.Minute, confirmed: 5 * day, gone: true},
		{name: "confirmed, then asked for more", expires: -time.Hour, hold: 30 * day, confirmed: day, held: at(7*day - time.Hour)},
		{name: "asked for as the backup expires", expires: -time.Hour, hold: day, late: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b, objs := backupObjects()
			b.Generation, b.Spec.RetainUntil, b.Spec.HoldUntil = 3, at(tt.expires), at(tt.hold)
			b.Status = v1alpha1.MinecraftBackupStatus{ObservedGeneration: 1, Phase: v1alpha1.OperationCompleted, LocationName: "publishing",
				Method: v1alpha1.BackupObjectStore, CapturedBy: v1alpha1.BackupCapturedByAgent, ExpirationTime: at(tt.expires),
				ObjectStore: &v1alpha1.BackupObjectStatus{Key: objectstore.OwnKey(b)}}
			if tt.confirmed > 0 {
				b.Status.HeldUntil = at(tt.confirmed)
			}
			if tt.late {
				b.Status.ObservedGeneration, b.Spec.HoldUntil = 3, nil
			}
			c := fakeClient(append(objs, b)...)
			stale := interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if cur := (&v1alpha1.MinecraftBackup{}); tt.late && c.Get(ctx, client.ObjectKeyFromObject(obj), cur) == nil {
					cur.Spec.HoldUntil = at(tt.hold)
					if err := c.Update(ctx, cur); err != nil {
						return err
					}
				}
				var o client.DeleteOptions
				o.ApplyOptions(opts)
				cur := &v1alpha1.MinecraftBackup{}
				if err := c.Get(ctx, client.ObjectKeyFromObject(obj), cur); err != nil {
					return err
				}
				if p := o.Preconditions; p != nil && p.ResourceVersion != nil && *p.ResourceVersion != cur.ResourceVersion {
					return apierrors.NewConflict(v1alpha1.SchemeGroupVersion.WithResource("minecraftbackups").GroupResource(), obj.GetName(), errors.New("changed"))
				}
				return c.Delete(ctx, obj)
			}})
			r := backupReconciler(stale, optest.NewMemoryStore(), newFakeAgents())
			if _, err := r.reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key(b.Name)}); err != nil && !apierrors.IsConflict(err) {
				t.Fatal(err)
			}
			got := &v1alpha1.MinecraftBackup{}
			err := c.Get(t.Context(), optest.Key(b.Name), got)
			if gone := apierrors.IsNotFound(err) || err == nil && !got.DeletionTimestamp.IsZero(); gone != tt.gone {
				t.Fatalf("deleted %v (%v), want %v", gone, err, tt.gone)
			}
			if !tt.gone && !tt.late && (!got.Status.HeldUntil.Equal(tt.held) || got.Status.ObservedGeneration != 3 || !got.Status.ExpirationTime.Equal(at(tt.expires))) {
				t.Errorf("held until %v at generation %d, expires %v; want %v at 3, %v", got.Status.HeldUntil, got.Status.ObservedGeneration, got.Status.ExpirationTime, tt.held, at(tt.expires))
			}
		})
	}
}

// status.observedGeneration of a finished backup follows spec.retainUntil,
// also when the expiry stays the same.
func TestFinishedBackupObservesItsGeneration(t *testing.T) {
	retainUntil := metav1.NewTime(time.Now().Add(time.Hour).UTC().Truncate(time.Second))
	for name, expiration := range map[string]*metav1.Time{"a changed expiry": nil, "an expiry already recorded": &retainUntil} {
		t.Run(name, func(t *testing.T) {
			b, objs := backupObjects()
			b.Generation, b.Spec.RetainUntil = 3, &retainUntil
			b.Status = v1alpha1.MinecraftBackupStatus{ObservedGeneration: 1, Phase: v1alpha1.OperationCompleted, LocationName: "publishing",
				Method: v1alpha1.BackupObjectStore, CapturedBy: v1alpha1.BackupCapturedByAgent, ExpirationTime: expiration,
				ObjectStore: &v1alpha1.BackupObjectStatus{Key: objectstore.OwnKey(b)}}
			c := fakeClient(append(objs, b)...)
			r := backupReconciler(c, optest.NewMemoryStore(), newFakeAgents())
			if _, err := r.reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key(b.Name)}); err != nil {
				t.Fatal(err)
			}
			if err := c.Get(t.Context(), optest.Key(b.Name), b); err != nil {
				t.Fatal(err)
			}
			if b.Status.ObservedGeneration != 3 || !b.Status.ExpirationTime.Equal(&retainUntil) {
				t.Errorf("observedGeneration %d, expirationTime %v; want 3, %v", b.Status.ObservedGeneration, b.Status.ExpirationTime, retainUntil)
			}
		})
	}
}

// Deleting a backup that paused a running server's saves owes that server
// a resume: the finalizer stays until the Pod that was paused received it
// or is gone (read uncached), unless the namespace terminates.
func TestDeletingABackupResumesSaves(t *testing.T) {
	const paused = "77777777-8888-4999-8aaa-bbbbbbbbbbbb"
	tests := []struct {
		name        string
		podUID      string
		ready       bool
		uncached    bool // the cache does not show the Pod yet
		resumeErr   error
		terminating bool
		released    bool
		resumed     bool
		polled      bool // asked again in backupPollInterval, not after the controller's backoff
	}{
		{name: "the resume reaches the Pod", podUID: paused, ready: true, released: true, resumed: true},
		{name: "a Pod the cache does not show yet", podUID: paused, ready: true, uncached: true, released: true, resumed: true},
		{name: "a failed resume is retried", podUID: paused, ready: true, resumeErr: errors.New("connection refused")},
		{name: "a resume the client stopped waiting for is asked again", podUID: paused, ready: true, resumeErr: headerTimeout, polled: true},
		{name: "an agent without the resume API was never paused", podUID: paused, ready: true, resumeErr: agent.ErrNotFound, released: true},
		{name: "an unready Pod is waited for", podUID: paused},
		{name: "a replaced Pod saves by itself", podUID: "cccccccc-dddd-4eee-8fff-000000000000", released: true},
		{name: "a terminating namespace is not waited for", podUID: paused, ready: true, resumeErr: errors.New("connection refused"),
			terminating: true, released: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := optest.NewServer("pausing", "pausing")
			srv.UID = "8f2b9a1e-4c3d-4e5f-9a6b-7c8d9e0f1a2b"
			ready := corev1.ConditionFalse
			if tt.ready {
				ready = corev1.ConditionTrue
			}
			pod := &corev1.Pod{Name: "pausing-0", Namespace: "games", UID: types.UID(tt.podUID),
				Labels: map[string]string{v1alpha1.LabelServerUID: string(srv.UID)},
				Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.0.0.11",
					Conditions:        []corev1.PodCondition{{Type: corev1.PodReady, Status: ready}},
					ContainerStatuses: []corev1.ContainerStatus{{Name: "server", Ready: tt.ready}}}}
			b := &v1alpha1.MinecraftBackup{
				Name: "pausing-snap", Namespace: "games", UID: "22222222-3333-4444-8555-666666666666", Finalizers: []string{Finalizer},
				Spec: v1alpha1.MinecraftBackupSpec{ServerName: "pausing", ServerUID: v1alpha1.UID(srv.UID)},
				Status: v1alpha1.MinecraftBackupStatus{Phase: v1alpha1.OperationRunning, Method: v1alpha1.BackupVolumeSnapshot,
					CapturedBy: v1alpha1.BackupCapturedByAgent},
			}
			ns := &corev1.Namespace{Name: "games"}
			if tt.terminating {
				ns.DeletionTimestamp, ns.Finalizers = new(metav1.Now()), []string{"test/hold"}
			}
			lease := queue.Lease(srv, string(b.UID))
			lease.Annotations = map[string]string{queue.AnnotationSavesPaused: paused + "/0"}
			c := fakeClient(srv, pod, b, ns, lease)
			if err := c.Delete(t.Context(), b); err != nil {
				t.Fatal(err)
			}
			fa := newFakeAgents()
			fa.ResumeErr = tt.resumeErr
			cache := c
			if tt.uncached {
				cache = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if _, ok := obj.(*corev1.Pod); ok {
							return apierrors.NewNotFound(corev1.Resource("pods"), k.Name)
						}
						return c.Get(ctx, k, obj, opts...)
					}})
			}
			r := &Reconciler{Client: cache, APIReader: c, Agents: optest.Keyring, AgentClient: fa, OperatorNamespace: optest.OperatorNamespace}
			res, err := r.reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key(b.Name)})
			if tt.polled && (err != nil || res.RequeueAfter != backupPollInterval) {
				t.Errorf("reconcile = %+v, %v; want it asked again in %s", res, err, backupPollInterval)
			}
			err = c.Get(t.Context(), optest.Key(b.Name), b)
			if released := apierrors.IsNotFound(err); released != tt.released {
				t.Errorf("released = %v, want %v (%v)", released, tt.released, err)
			}
			if resumed := slices.Contains(fa.Sent(optest.Keyring.Token(srv)), "resume"); resumed != tt.resumed {
				t.Errorf("resumed = %v, want %v", resumed, tt.resumed)
			}
		})
	}
}

// A completed backup must retry failed cleanup even after publication.
func TestJobCleanupFailuresAreRetried(t *testing.T) {
	b, objs := backupObjects()
	b.Status = v1alpha1.MinecraftBackupStatus{Phase: v1alpha1.OperationCompleted, LocationName: "publishing", Method: v1alpha1.BackupObjectStore,
		CapturedBy: v1alpha1.BackupCapturedByOperator, ObjectStore: &v1alpha1.BackupObjectStatus{Key: objectstore.OwnKey(b)}}
	secret := &corev1.Secret{Namespace: "games", Name: CaptureJobName(b)}
	verify := &batchv1.Job{Namespace: optest.OperatorNamespace, Name: verifyJobName(b)}
	refuse := true
	c := fakeClientWith(interceptor.Funcs{Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
		if _, ok := obj.(*corev1.Secret); ok && refuse {
			return apierrors.NewForbidden(corev1.Resource("secrets"), obj.GetName(), errors.New("no RBAC"))
		}
		return c.Delete(ctx, obj, opts...)
	}}, append(objs, b, secret, verify)...)
	r := backupReconciler(c, optest.NewMemoryStore(), newFakeAgents())
	req := reconcile.Request{NamespacedName: optest.Key(b.Name)}
	if _, err := r.reconcile(t.Context(), req); !apierrors.IsForbidden(err) {
		t.Fatalf("reconcile = %v, want the failed deletion", err)
	}
	refuse = false
	if _, err := r.reconcile(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	for _, obj := range []client.Object{secret, verify} {
		if err := c.Get(t.Context(), client.ObjectKeyFromObject(obj), obj); !apierrors.IsNotFound(err) {
			t.Errorf("cleanup left %T %q: %v", obj, obj.GetName(), err)
		}
	}
}

// A backup deleted while it captures keeps its place at the head of the
// queue until no Pod of its capture Job runs, so neither the next operation
// nor a start runs next to a capture that still reads the volume. Cleaning
// up its storage does not hold the queue.
func TestDeletingARunningCapture(t *testing.T) {
	b, objs := backupObjects()
	srv := objs[0].(*v1alpha1.MinecraftServer)
	objs = withoutPod(objs)
	runObjectStore(b, v1alpha1.BackupCapturedByOperator)
	next := &v1alpha1.MinecraftBackup{Name: "publishing-next", Namespace: "games", UID: "44444444-5555-4666-8777-888888888888",
		Spec: v1alpha1.MinecraftBackupSpec{ServerName: "publishing", ServerUID: v1alpha1.UID(srv.UID)}}
	job := &batchv1.Job{Name: CaptureJobName(b), Namespace: "games", Labels: map[string]string{kube.LabelOperation: string(b.UID)}}
	secret := &corev1.Secret{Name: CaptureJobName(b), Namespace: "games"}
	capturePod := &corev1.Pod{Name: CaptureJobName(b) + "-x7k2p", Namespace: "games",
		Labels: map[string]string{kube.LabelOperation: string(b.UID), batchv1.JobNameLabel: CaptureJobName(b)},
		Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	turn := func(t *testing.T, c client.Client) bool {
		t.Helper()
		turn, _, err := queue.Admit(t.Context(), c, c, srv, next)
		if err != nil {
			t.Fatal(err)
		}
		return turn
	}

	t.Run("a capture Pod that still runs", func(t *testing.T) {
		c := fakeClient(append(objs, b.DeepCopy(), next.DeepCopy(), job.DeepCopy(), secret.DeepCopy(), capturePod.DeepCopy(),
			&corev1.Namespace{Name: "games"})...)
		if err := c.Delete(t.Context(), b.DeepCopy()); err != nil {
			t.Fatal(err)
		}
		if turn(t, c) {
			t.Error("the next backup got its turn before the capture was cleaned up")
		}
		r := backupReconciler(c, optest.NewMemoryStore(), newFakeAgents())
		runPass(t, r, b)
		for _, obj := range []client.Object{job.DeepCopy(), secret.DeepCopy()} {
			if err := c.Get(t.Context(), client.ObjectKeyFromObject(obj), obj); !apierrors.IsNotFound(err) {
				t.Errorf("%T %s was kept: %v", obj, obj.GetName(), err)
			}
		}
		if turn(t, c) {
			t.Error("the next backup got its turn while the capture Pod runs")
		}
		if err := c.Delete(t.Context(), capturePod.DeepCopy()); err != nil {
			t.Fatal(err)
		}
		runPass(t, r, b)
		if !turn(t, c) {
			t.Error("the next backup waits although the capture is gone")
		}
	})
	t.Run("failing store credentials", func(t *testing.T) {
		c := fakeClient(append(objs, b.DeepCopy(), next.DeepCopy(), &corev1.Namespace{Name: "games"})...)
		if err := c.Delete(t.Context(), b.DeepCopy()); err != nil {
			t.Fatal(err)
		}
		r := backupReconciler(c, optest.NewMemoryStore(), newFakeAgents())
		r.Stores = func(context.Context, *v1alpha1.MinecraftBackupLocation) (Bucket, error) {
			return nil, errors.New("reading the credentials: secret not found")
		}
		if _, err := r.reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key(b.Name)}); err == nil {
			t.Error("the storage cleanup reported no error")
		}
		if err := c.Get(t.Context(), optest.Key(b.Name), &v1alpha1.MinecraftBackup{}); err != nil {
			t.Errorf("the backup was released before its storage was cleaned up: %v", err)
		}
		if !turn(t, c) {
			t.Error("the next backup waits for the storage cleanup")
		}
	})
}
