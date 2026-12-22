package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/robfig/cron/v3"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	gatewayv1alpha1 "github.com/qumine/operator/api/gateway/v1alpha1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
	runtimev1 "github.com/qumine/operator/api/runtime/v1"

	"github.com/qumine/operator/optest"
	"github.com/qumine/operator/resolve"
	"github.com/qumine/operator/workload"
)

// A server's deletion takes its volume only after its own final backup. A
// backup someone else created under that name (a manual backup of the
// same server, say) never stands in for it: the conflict is reported and
// the volume kept.
func TestFinalBackupIsTheServersOwn(t *testing.T) {
	srv := optest.NewServer("deleting", "deleting")
	srv.UID = "8f2b9a1e-4c3d-4e5f-9a6b-7c8d9e0f1a2b"
	srv.Finalizers, srv.DeletionTimestamp = []string{Finalizer}, new(metav1.Now())
	class := &v1alpha1.MinecraftServerClass{Name: "deleting",
		Spec: v1alpha1.MinecraftServerClassSpec{CatalogName: "deleting", Backups: &v1alpha1.ClassBackups{LocationName: "deleting"}}}
	pvc := workload.PersistentVolumeClaim(srv, resource.MustParse("10Gi"), nil)
	pvc.Annotations = map[string]string{workload.AnnotationDataInitializedTime: "2026-12-01T10:00:00Z"}
	manual := &v1alpha1.MinecraftBackup{Name: FinalBackupName(srv), Namespace: "games",
		Spec:   v1alpha1.MinecraftBackupSpec{ServerName: "deleting", ServerUID: v1alpha1.UID(srv.UID), Trigger: v1alpha1.BackupManual},
		Status: v1alpha1.MinecraftBackupStatus{Phase: v1alpha1.OperationCompleted}}
	c := fakeClient(srv, class, pvc, manual)
	recorder := events.NewFakeRecorder(1)
	r := &Reconciler{Client: c, APIReader: c, Events: recorder}
	if _, err := r.reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key(srv.Name)}); err != nil {
		t.Fatal(err)
	}
	if !optest.VolumeExists(t, c, pvc.Name) {
		t.Fatal("the volume was deleted without the server's final backup")
	}
	select {
	case e := <-recorder.Events:
		if !strings.Contains(e, "FinalBackupConflict") {
			t.Errorf("event %q", e)
		}
	default:
		t.Error("the conflict was not reported")
	}
}

// A backup the admission policy refuses to let the operator create shows up
// on the server, instead of a retry only the operator's log reports. The
// create is still retried, since fixing the policy brings no event.
func TestRefusedBackupsAreReported(t *testing.T) {
	srv := optest.NewServer("refused", "refused")
	srv.UID = "8f2b9a1e-4c3d-4e5f-9a6b-7c8d9e0f1a2b"
	class := &v1alpha1.MinecraftServerClass{Name: "refused",
		Spec: v1alpha1.MinecraftServerClassSpec{CatalogName: "refused", Backups: &v1alpha1.ClassBackups{LocationName: "refused"}}}
	t.Run("scheduled", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			now := time.Now()
			srv := srv.DeepCopy()
			srv.Spec.Backups = &v1alpha1.BackupPolicy{Schedule: "@hourly"}
			r := &Reconciler{Client: fakeClientWith(optest.RefusedBackups(), srv)}
			last := now.Add(-2 * time.Hour).Format(time.RFC3339)
			res, err := r.scheduleBackups(t.Context(), srv, class, nil, last, true)
			if err != nil {
				t.Fatal(err)
			}
			if res.lastScheduled != last {
				t.Errorf("the refused slot was consumed: last scheduled %s", res.lastScheduled)
			}
			if reason, msg := degradedReason(&observed{}, runDecision{}, res); reason != v1alpha1.ServerReasonScheduledBackupFailed ||
				!strings.Contains(msg, "only the QuMine operator") {
				t.Errorf("Degraded %s: %s", reason, msg)
			}
			// The slot is retried before the next one, also on a stopped server.
			if res.requeue <= 0 || res.requeue > 30*time.Second {
				t.Errorf("requeue after %s; want the refused slot retried", res.requeue)
			}
		})
	})
	// A terminating namespace refuses every create: an error, not a refused
	// backup to report.
	t.Run("scheduled in a terminating namespace", func(t *testing.T) {
		srv := srv.DeepCopy()
		srv.Spec.Backups = &v1alpha1.BackupPolicy{Schedule: "@hourly"}
		terminating := apierrors.NewForbidden(schema.GroupResource{Group: v1alpha1.GroupName, Resource: "minecraftbackups"}, "",
			errors.New("unable to create new content in namespace games because it is being terminated"))
		terminating.ErrStatus.Details.Causes = []metav1.StatusCause{{Type: corev1.NamespaceTerminatingCause,
			Message: "namespace games is being terminated", Field: "metadata.namespace"}}
		r := &Reconciler{Client: fakeClientWith(interceptor.Funcs{Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
			return terminating
		}}, srv)}
		res, err := r.scheduleBackups(t.Context(), srv, class, nil, time.Now().Add(-2*time.Hour).Format(time.RFC3339), true)
		if !apierrors.HasStatusCause(err, corev1.NamespaceTerminatingCause) || res.refused != "" {
			t.Errorf("refused %q, err %v; want the terminating namespace's error", res.refused, err)
		}
	})
	t.Run("before an update", func(t *testing.T) {
		r := &Reconciler{Client: fakeClientWith(optest.RefusedBackups(), srv)}
		phase, refused, err := r.beforeUpdatePhase(t.Context(), srv, beforeUpdateKey(srv, 3, "0123456789"))
		if err != nil || phase != v1alpha1.OperationFailed || !strings.Contains(refused, "only the QuMine operator") {
			t.Errorf("phase %q, refused %q, err %v; want a failed gate that says why", phase, refused, err)
		}
		// Without its configuration, the server stays stopped while the update
		// waits: no Pod or other event would bring a pass once the policy is fixed.
		catalog := &v1alpha1.MinecraftRuntimeCatalog{Name: "refused",
			Spec: v1alpha1.MinecraftRuntimeCatalogSpec{Images: []v1alpha1.RuntimeImage{
				{Type: v1alpha1.SoftwarePaper, Version: "1.21.4", Image: optest.PaperImage, DataVersion: 4189}}}}
		pvc := workload.PersistentVolumeClaim(srv, resource.MustParse("10Gi"), nil)
		pvc.Annotations = map[string]string{workload.AnnotationDataInitializedTime: "2026-12-01T10:00:00Z"}
		older := &resolve.Applied{}
		older.Runtime = runtimev1.Runtime{Type: runtimev1.SoftwarePaper, Version: "1.21.1", Image: optest.OlderPaper, DataVersion: 3955}
		older.Server.Software = runtimev1.Software{Type: runtimev1.SoftwarePaper, Version: "1.21.1"}
		sts := StatefulSet(srv, StatefulSetInput{Applied: older, Hash: older.Hash(), ClaimName: pvc.Name})
		funcs := optest.RefusedBackups()
		funcs.Apply = func(context.Context, client.WithWatch, runtime.ApplyConfiguration, ...client.ApplyOption) error {
			return nil // the fake cannot apply the NetworkPolicies
		}
		c := fakeClientWith(funcs, srv, class, catalog, pvc, sts)
		r = &Reconciler{Client: c, APIReader: c, Agents: optest.Keyring}
		res, err := r.reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key(srv.Name)})
		if err != nil {
			t.Fatal(err)
		}
		got := &v1alpha1.MinecraftServer{}
		if err := c.Get(t.Context(), optest.Key(srv.Name), got); err != nil {
			t.Fatal(err)
		}
		if c := optest.Condition(got, v1alpha1.ServerConditionUpdatePending); c.Reason != v1alpha1.ServerReasonBackupFailed ||
			!strings.Contains(c.Message, "only the QuMine operator") || !strings.Contains(c.Message, "stays stopped: "+configurationUnknown) {
			t.Errorf("UpdatePending = %s: %s", c.Reason, c.Message)
		}
		if res.RequeueAfter <= 0 || res.RequeueAfter > 30*time.Second {
			t.Errorf("requeue after %s; want the refused create retried", res.RequeueAfter)
		}
	})
	t.Run("final", func(t *testing.T) {
		srv := srv.DeepCopy()
		srv.Finalizers, srv.DeletionTimestamp = []string{Finalizer}, new(metav1.Now())
		pvc := workload.PersistentVolumeClaim(srv, resource.MustParse("10Gi"), nil)
		pvc.Annotations = map[string]string{workload.AnnotationDataInitializedTime: "2026-12-01T10:00:00Z"}
		c := fakeClientWith(optest.RefusedBackups(), srv, class, pvc)
		recorder := events.NewFakeRecorder(1)
		r := &Reconciler{Client: c, APIReader: c, Events: recorder}
		if _, err := r.reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key(srv.Name)}); err != nil {
			t.Fatal(err)
		}
		if !optest.VolumeExists(t, c, pvc.Name) {
			t.Fatal("the volume was deleted without a final backup")
		}
		select {
		case e := <-recorder.Events:
			if !strings.Contains(e, "FinalBackupBlocked") || !strings.Contains(e, "only the QuMine operator") {
				t.Errorf("event %q", e)
			}
		default:
			t.Error("the refused final backup was not reported")
		}
	})
}

// A server whose class cannot be resolved can neither take its final backup
// nor tell that none is owed: its world is kept and an event says how to
// unblock the deletion. A terminating namespace deletes the volume
// regardless and must not wait for the server.
func TestUnresolvedClassKeepsTheWorld(t *testing.T) {
	for _, terminating := range []bool{false, true} {
		t.Run(fmt.Sprintf("terminating namespace %v", terminating), func(t *testing.T) {
			srv := optest.NewServer("pruned", "pruned")
			srv.UID = "8f2b9a1e-4c3d-4e5f-9a6b-7c8d9e0f1a2b"
			srv.Finalizers, srv.DeletionTimestamp = []string{Finalizer}, new(metav1.Now())
			pvc := workload.PersistentVolumeClaim(srv, resource.MustParse("10Gi"), nil)
			pvc.Annotations = map[string]string{workload.AnnotationDataInitializedTime: "2026-12-01T10:00:00Z"}
			ns := &corev1.Namespace{Name: "games"}
			if terminating {
				ns.DeletionTimestamp, ns.Finalizers = new(metav1.Now()), []string{"test/hold"}
			}
			c := fakeClient(srv, pvc, ns)
			recorder := events.NewFakeRecorder(1)
			r := &Reconciler{Client: c, APIReader: c, Events: recorder}
			if _, err := r.reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key(srv.Name)}); err != nil {
				t.Fatal(err)
			}
			if kept := optest.VolumeExists(t, c, pvc.Name); kept == terminating {
				t.Fatalf("volume kept = %v", kept)
			}
			if terminating {
				return
			}
			select {
			case e := <-recorder.Events:
				if !strings.Contains(e, "finalBackup") {
					t.Errorf("event %q does not say how to unblock the deletion", e)
				}
			default:
				t.Error("the kept volume was not reported")
			}
		})
	}
}

// A reset to a new world leaves a volume without a world record; status
// must not keep showing the world it replaced.
func TestStatusWorldFollowsTheVolume(t *testing.T) {
	srv := optest.NewServer("reset", "reset")
	srv.Status.World = &v1alpha1.WorldStatus{SoftwareType: v1alpha1.SoftwarePaper, DataVersion: 4189}
	pvc := workload.PersistentVolumeClaim(srv, resource.MustParse("10Gi"), nil)
	if w := newStatusBuilder(srv, &observed{pvc: pvc}, time.Now()).build().World; w != nil {
		t.Errorf("status.world = %+v on a volume without a world", w)
	}
}

// Players are on a running server process only. A stopped, sleeping or
// crashed server must not keep its last count (kubectl shows it); a
// started Pod that is not ready keeps it, since it can still hold them.
func TestStatusPlayersFollowTheProcess(t *testing.T) {
	srv := optest.NewServer("left", "left")
	srv.Status.Players = &v1alpha1.PlayersStatus{Online: 3, Max: 20}
	pod := func(state corev1.ContainerState) *corev1.Pod {
		return &corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{{Name: "server", State: state}}}}
	}
	for _, tt := range []struct {
		name string
		pod  *corev1.Pod
		kept bool
	}{
		{"crashed", pod(corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}), false},
		{"started, not ready", pod(corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}), true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := newStatusBuilder(srv, &observed{pod: tt.pod}, time.Now()).build().Players; (got != nil) != tt.kept {
				t.Errorf("status.players = %+v, kept %v", got, tt.kept)
			}
		})
	}
}

// A blocked server leaves its StatefulSet as it is, unless the template's
// configuration is missing or was edited: the StatefulSet controller would
// start that template again, so it is stopped, its route answers joins as
// stopped, and it says why. A restore stops it whatever its configuration,
// and its route answers as stopped too.
// A class can drop its Bedrock listener after the server was published. A
// restore must still hold the server, and the route keeps its references.
func TestRestoreHoldsBedrockServerWithoutListener(t *testing.T) {
	srv := optest.NewServer("bedrock", "bedrock")
	srv.UID = "8f2b9a1e-4c3d-4e5f-9a6b-7c8d9e0f1a2b"
	srv.Spec.Software = v1alpha1.Software{Type: v1alpha1.SoftwareBedrock, Version: "1.26.30.5"}
	srv.Spec.Hostnames = []gwapiv1.PreciseHostname{"bedrock.play.example.com"}
	parent := gwapiv1.ParentReference{Name: "minecraft"}
	class := &v1alpha1.MinecraftServerClass{Name: "bedrock", Spec: v1alpha1.MinecraftServerClassSpec{CatalogName: "bedrock",
		Exposure: &v1alpha1.Exposure{Gateway: &v1alpha1.ExposureGateway{ParentRef: parent}}}}
	published := class.DeepCopy()
	published.Spec.Exposure.Gateway.BedrockSectionName = "bedrock"
	applied := &resolve.Applied{}
	applied.Runtime = runtimev1.Runtime{Type: runtimev1.SoftwareBedrock, Version: "1.26.30.5", Image: optest.PaperImage}
	applied.Server.Software, applied.Server.EULAAccepted = runtimev1.Software{Type: runtimev1.SoftwareBedrock, Version: "1.26.30.5"}, true
	written, err := ConfigMap(srv, applied, applied.Hash())
	if err != nil {
		t.Fatal(err)
	}
	restore := &v1alpha1.MinecraftRestore{Name: "rollback", Namespace: srv.Namespace,
		Spec:   v1alpha1.MinecraftRestoreSpec{ServerName: "bedrock", ServerUID: v1alpha1.UID(srv.UID)},
		Status: v1alpha1.MinecraftRestoreStatus{Phase: v1alpha1.OperationRunning}}
	sts := StatefulSet(srv, StatefulSetInput{Applied: applied, Hash: applied.Hash(), ClaimName: srv.Name + "-data", Replicas: 1})

	for _, withRoute := range []bool{true, false} {
		t.Run(fmt.Sprintf("route=%v", withRoute), func(t *testing.T) {
			held := false
			c := fakeClientWith(interceptor.Funcs{Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
				if u, ok := obj.(interface{ GetKind() string }); ok && u.GetKind() == "NetworkPolicy" {
					held = true
					return nil // the fake cannot apply the restore's hold
				}
				return c.Apply(ctx, obj, opts...)
			}}, srv.DeepCopy(), class, &v1alpha1.MinecraftRuntimeCatalog{Name: "bedrock"}, written, restore, sts.DeepCopy())
			r := &Reconciler{Client: c, APIReader: c}
			route := Route(srv, published, []string{"bedrock.play.example.com"}, gatewayv1alpha1.ProxyProtocolNone, RouteOptions{State: RouteStarting})
			if withRoute {
				if err := r.apply(t.Context(), route.DeepCopy()); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := r.reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key(srv.Name)}); err != nil {
				t.Fatal(err)
			}
			if !held {
				t.Error("the restore's hold was not recorded")
			}
			var s v1alpha1.MinecraftServer
			if err := c.Get(t.Context(), optest.Key(srv.Name), &s); err != nil {
				t.Fatal(err)
			}
			if accepted := optest.Condition(&s, v1alpha1.ServerConditionAccepted); accepted.Reason != v1alpha1.ServerReasonUnsupportedExposure {
				t.Errorf("Accepted = %s: %q", accepted.Reason, accepted.Message)
			}
			var got gatewayv1alpha1.MinecraftRoute
			err := c.Get(t.Context(), optest.Key(srv.Name), &got)
			if !withRoute {
				if !apierrors.IsNotFound(err) {
					t.Errorf("a route without a listener was created: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !got.Spec.Drain || got.Spec.Unavailable.MOTD != "Restoring the world" || !equality.Semantic.DeepEqual(got.Spec.ParentRefs, route.Spec.ParentRefs) {
				t.Errorf("route = %+v, want the restore response on its own listener", got.Spec)
			}
		})
	}
}

func TestBlockedServerNeverStartsAnUnknownConfiguration(t *testing.T) {
	srv := optest.NewServer("blocked", "blocked")
	srv.UID = "8f2b9a1e-4c3d-4e5f-9a6b-7c8d9e0f1a2b"
	class := &v1alpha1.MinecraftServerClass{Name: "blocked",
		Spec: v1alpha1.MinecraftServerClassSpec{CatalogName: "blocked"}}
	// The catalog no longer offers the server's software, which only a
	// verified configuration still runs.
	catalog := &v1alpha1.MinecraftRuntimeCatalog{Name: "blocked"}
	applied := &resolve.Applied{}
	applied.Runtime = runtimev1.Runtime{Type: runtimev1.SoftwarePaper, Version: "1.21.4", Image: optest.PaperImage, DataVersion: 4189}
	applied.Server.Software, applied.Server.EULAAccepted = runtimev1.Software{Type: runtimev1.SoftwarePaper, Version: "1.21.4"}, true
	written, err := ConfigMap(srv, applied, applied.Hash())
	if err != nil {
		t.Fatal(err)
	}
	edited := written.DeepCopy()
	edited.Data[ConfigFile] = strings.Replace(edited.Data[ConfigFile], optest.PaperImage, optest.FoliaImage, 1)
	// The route of a waking server, which the stop must not leave holding
	// joins for a start.
	exposed := class.DeepCopy()
	exposed.Spec.Exposure = &v1alpha1.Exposure{Gateway: &v1alpha1.ExposureGateway{ParentRef: gwapiv1.ParentReference{Name: "minecraft"}}}
	route := Route(srv, exposed, []string{"blocked.play.example.com"}, gatewayv1alpha1.ProxyProtocolV2,
		RouteOptions{State: RouteStarting, HoldTimeout: 5 * time.Minute, WakeOnJoin: true})
	restore := &v1alpha1.MinecraftRestore{Name: "rollback", Namespace: "games",
		Spec:   v1alpha1.MinecraftRestoreSpec{ServerName: "blocked", ServerUID: v1alpha1.UID(srv.UID)},
		Status: v1alpha1.MinecraftRestoreStatus{Phase: v1alpha1.OperationRunning}}
	tests := []struct {
		name     string
		objs     []client.Object
		replicas int32
		why      string // in the Ready message of a stopped server
	}{
		{"an edited configuration", []client.Object{class, catalog, edited}, 0, "missing or was edited"},
		{"a deleted configuration without its class", nil, 0, "missing or was edited"},
		{"a verified configuration without its class", []client.Object{written}, 1, ""},
		{"a verified configuration without its class, held for a restore", []client.Object{written, restore}, 0, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sts := StatefulSet(srv, StatefulSetInput{Applied: applied, Hash: applied.Hash(),
				ClaimName: srv.Name + "-data", Replicas: 1})
			c := fakeClientWith(interceptor.Funcs{Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
				if u, ok := obj.(interface{ GetKind() string }); ok && u.GetKind() == "NetworkPolicy" {
					return nil // the fake cannot apply the restore's hold
				}
				return c.Apply(ctx, obj, opts...)
			}}, append([]client.Object{srv.DeepCopy(), sts}, tt.objs...)...)
			r := &Reconciler{Client: c, APIReader: c}
			if err := r.apply(t.Context(), route.DeepCopy()); err != nil {
				t.Fatal(err)
			}
			if _, err := r.reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key(srv.Name)}); err != nil {
				t.Fatal(err)
			}
			var got appsv1.StatefulSet
			if err := c.Get(t.Context(), optest.Key(srv.Name), &got); err != nil {
				t.Fatal(err)
			}
			if *got.Spec.Replicas != tt.replicas {
				t.Fatalf("replicas = %d, want %d", *got.Spec.Replicas, tt.replicas)
			}
			var s v1alpha1.MinecraftServer
			if err := c.Get(t.Context(), optest.Key(srv.Name), &s); err != nil {
				t.Fatal(err)
			}
			if ready := optest.Condition(&s, v1alpha1.ServerConditionReady); !strings.Contains(ready.Message, tt.why) {
				t.Errorf("Ready = %s: %q does not say why the server stays stopped", ready.Reason, ready.Message)
			}
			var rt gatewayv1alpha1.MinecraftRoute
			if err := c.Get(t.Context(), optest.Key(srv.Name), &rt); err != nil {
				t.Fatal(err)
			}
			u := rt.Spec.Unavailable
			want := gatewayv1alpha1.MOTD("Server failed to start")
			if tt.replicas == 0 && tt.why == "" {
				want = "Restoring the world"
			}
			stopped := rt.Spec.Drain && u.HoldTimeout == nil && !u.WakeOnJoin && u.MOTD == want
			if stopped != (tt.replicas == 0) || rt.Spec.ProxyProtocol != gatewayv1alpha1.ProxyProtocolV2 || len(rt.Spec.ParentRefs) != 1 {
				t.Errorf("route drain %v, %+v, proxy %s, parents %v; want stopped %v with its references kept",
					rt.Spec.Drain, *u, rt.Spec.ProxyProtocol, rt.Spec.ParentRefs, tt.replicas == 0)
			}
		})
	}
}

// A failed read is not an absent object: a missing StatefulSet or Pod
// rewrites the template of a running server, a missing PVC creates a new
// one.
func TestObserveFailsOnReadErrors(t *testing.T) {
	srv := optest.NewServer("observed", "observed-class")
	srv.UID = "8f2b9a1e-4c3d-4e5f-9a6b-7c8d9e0f1a2b"
	class := &v1alpha1.MinecraftServerClass{Name: "observed-class",
		Spec: v1alpha1.MinecraftServerClassSpec{CatalogName: "observed-class"}}
	catalog := &v1alpha1.MinecraftRuntimeCatalog{Name: "observed-class"}
	sts := &appsv1.StatefulSet{Name: srv.Name, Namespace: srv.Namespace}
	pvc := &corev1.PersistentVolumeClaim{Name: srv.Name + "-data", Namespace: srv.Namespace}
	pod := &corev1.Pod{Name: srv.Name + "-0", Namespace: srv.Namespace,
		Labels: map[string]string{v1alpha1.LabelServerUID: string(srv.UID)}}
	for _, failing := range []client.Object{&appsv1.StatefulSet{}, &corev1.PersistentVolumeClaim{}, &corev1.Pod{}} {
		t.Run(fmt.Sprintf("%T", failing), func(t *testing.T) {
			r := &Reconciler{Client: failingReads(t, failing, srv, class, catalog, sts, pvc, pod)}
			if _, err := r.observe(t.Context(), srv); !apierrors.IsServiceUnavailable(err) {
				t.Errorf("observe = %v, want the read error", err)
			}
		})
	}
}

// A configuration read back is trusted only while it matches its hash:
// namespace editors can edit the ConfigMap, and a forged runtime would
// start an image the catalog does not offer. One an older operator wrote,
// with other fields or another order, still matches the hash it was named by.
func TestAppliedConfigMatchesItsHash(t *testing.T) {
	srv := optest.NewServer("forged", "forged")
	srv.UID = "8f2b9a1e-4c3d-4e5f-9a6b-7c8d9e0f1a2b"
	applied := &resolve.Applied{
		Runtime: runtimev1.Runtime{Type: runtimev1.SoftwarePaper, Version: "1.21.4", Image: optest.PaperImage, DataVersion: 4189},
		Server: runtimev1.ServerConfig{EULAAccepted: true, Software: runtimev1.Software{Type: runtimev1.SoftwarePaper, Version: "1.21.4"},
			Game: runtimev1.Game{MOTD: "Tom & Jerry <3>"}},
		Pod: resolve.PodSettings{Memory: resource.MustParse("4Gi"), CPU: resource.MustParse("1500m")}}
	hash := applied.Hash()
	written, err := ConfigMap(srv, applied, hash)
	if err != nil {
		t.Fatal(err)
	}
	// An older operator's Applied: keys in another order and a field this
	// one lacks, hashed with json.Marshal and stored without HTML escaping.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(written.Data[ConfigFile]), &fields); err != nil {
		t.Fatal(err)
	}
	fields["removed"] = json.RawMessage(`"<gone>"`)
	var older bytes.Buffer
	enc := json.NewEncoder(&older)
	enc.SetEscapeHTML(false)
	escaped, err := json.Marshal(fields)
	if err == nil {
		err = enc.Encode(fields)
	}
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(escaped)
	tests := []struct {
		name, hash, stored string
		trusted            bool
	}{
		{"as written", hash, written.Data[ConfigFile], true},
		{"by an older operator", hex.EncodeToString(sum[:])[:10], strings.TrimSuffix(older.String(), "\n"), true},
		{"forged", hash, strings.Replace(written.Data[ConfigFile], optest.PaperImage, optest.FoliaImage, 1), false},
	}
	for _, tt := range tests {
		cm := written.DeepCopy()
		cm.Name, cm.Data[ConfigFile] = ConfigName(srv, tt.hash), tt.stored
		sts := &appsv1.StatefulSet{Name: srv.Name, Namespace: srv.Namespace,
			Spec: appsv1.StatefulSetSpec{Template: corev1.PodTemplateSpec{
				Annotations: map[string]string{AnnotationConfigHash: tt.hash}}}}
		got, gotHash, err := AppliedConfig(t.Context(), fakeClient(cm), srv, sts)
		if trusted := got != nil; err != nil || trusted != tt.trusted || trusted && (gotHash != tt.hash || got.Runtime.Image != optest.PaperImage) {
			t.Errorf("%s: read back %+v, %q, %v", tt.name, got, gotHash, err)
		}
	}
}

// A transient read error of the catalog's pull secret or the CA bundle is
// returned, not taken for a missing source: the applied configuration
// would drop them and restart the server without them. Only a missing
// source means none.
func TestCopiedPodSettingsFailOnReadErrors(t *testing.T) {
	srv := optest.NewServer("copying", "copying")
	catalog := &v1alpha1.MinecraftRuntimeCatalog{Name: "private",
		Spec: v1alpha1.MinecraftRuntimeCatalogSpec{ImagePullSecretRef: &v1alpha1.OperatorSecretReference{Name: "registry"}}}
	tests := []struct {
		name    string
		source  client.Object
		copyFor func(*Reconciler) (string, error)
	}{
		{"pull secret", &corev1.Secret{}, func(r *Reconciler) (string, error) { return r.ensurePullSecret(t.Context(), srv, catalog) }},
		{"CA bundle", &corev1.ConfigMap{}, func(r *Reconciler) (string, error) { return r.ensureCABundle(t.Context(), srv) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &Reconciler{APIReader: failingReads(t, tt.source), OperatorNamespace: optest.OperatorNamespace, CABundle: "extra-ca"}
			if name, err := tt.copyFor(r); !apierrors.IsServiceUnavailable(err) {
				t.Errorf("with the API unavailable = %q, %v; want the read error", name, err)
			}
			r.APIReader = fakeClient()
			if name, err := tt.copyFor(r); name != "" || err != nil {
				t.Errorf("without a source = %q, %v; want none", name, err)
			}
		})
	}
}

// A files Pod on a stopped server is removed after filesPodIdle without
// use, also when nothing else reconciles the server in between.
func TestIdleFilesPodIsReaped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		srv := optest.NewServer("browsed", "browsed")
		srv.UID = "8f2b9a1e-4c3d-4e5f-9a6b-7c8d9e0f1a2b"
		srv.Status.Runtime = &v1alpha1.RuntimeStatus{Image: optest.PaperImage}
		pod := workload.FilesPod(srv, "browsed-data", &corev1.PodSpec{})
		pod.Annotations = map[string]string{workload.AnnotationLastUsed: now.Add(-4 * time.Minute).Format(time.RFC3339)}
		c := fakeClient(pod)
		r := &Reconciler{Client: c}
		after, _, err := r.reapFilesPod(t.Context(), srv, false)
		if err != nil || after != 6*time.Minute+time.Second {
			t.Fatalf("a files Pod used 4 minutes ago: look again after %v (%v), want 6m1s", after, err)
		}
		time.Sleep(after)
		if _, _, err := r.reapFilesPod(t.Context(), srv, false); err != nil {
			t.Fatal(err)
		}
		if err := c.Get(t.Context(), client.ObjectKeyFromObject(pod), pod); !apierrors.IsNotFound(err) {
			t.Errorf("the idle files Pod was kept: %v", err)
		}
	})
}

// A draining server stops once every parent reports Programmed (True, or
// False when it does not serve the route) at the drained generation, or
// after stopGracePeriod, but never on a route that does not ask for the
// drain: that would drop players the gateway still sends.
func TestDrainWaitsForTheGateway(t *testing.T) {
	tests := []struct {
		name       string
		started    time.Duration // before now
		drain      bool
		programmed metav1.ConditionStatus
		observed   int64
		want       int32
	}{
		{"programmed at the drained generation", time.Second, true, metav1.ConditionTrue, 3, 0},
		{"not served at the drained generation", time.Second, true, metav1.ConditionFalse, 3, 0},
		{"unknown at the drained generation", time.Second, true, metav1.ConditionUnknown, 3, 1},
		{"programmed before the drain", time.Second, true, metav1.ConditionTrue, 2, 1},
		{"the gateway never answers", 3 * time.Minute, true, "", 0, 0},
		{"the drain was never published", 3 * time.Minute, false, "", 0, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				now := time.Now()
				srv := optest.NewServer("draining", "draining")
				route := &gatewayv1alpha1.MinecraftRoute{Generation: 3, Spec: gatewayv1alpha1.MinecraftRouteSpec{Drain: tt.drain, ParentRefs: []gwapiv1.ParentReference{{Name: "minecraft"}}}}
				if tt.programmed != "" {
					route.Status.Parents = []gatewayv1alpha1.RouteParentStatus{{
						ParentRef: route.Spec.ParentRefs[0], ControllerName: gatewayv1alpha1.ControllerName,
						Conditions: []metav1.Condition{{Type: gatewayv1alpha1.RouteConditionProgrammed, Status: tt.programmed, ObservedGeneration: tt.observed}}}}
				}
				obs := &observed{route: route, sts: &appsv1.StatefulSet{
					Annotations: map[string]string{AnnotationDrainStarted: now.Add(-tt.started).Format(time.RFC3339)}}}
				p := resolve.Result{Accepted: resolve.Accepted{RunStrategy: v1alpha1.RunOnDemand, IdleTimeout: metav1.Duration{Duration: time.Hour}}}
				r := &Reconciler{}
				if got := r.decideRun(srv, obs, p, 2*time.Minute, false).replicas; got != tt.want {
					t.Errorf("replicas = %d, want %d", got, tt.want)
				}
			})
		})
	}
}

// An idle OnDemand server does not sleep while its agent captures a
// backup, which would fail when the server stops: the drain neither starts
// nor finishes until the capture is done.
func TestAgentCaptureHoldsTheServerUp(t *testing.T) {
	for _, draining := range []bool{false, true} {
		t.Run(fmt.Sprintf("draining=%v", draining), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				idle := metav1.NewTime(time.Now().Add(-2 * time.Hour))
				route := &gatewayv1alpha1.MinecraftRoute{UID: "route-1", Generation: 3, Spec: gatewayv1alpha1.MinecraftRouteSpec{Drain: true, ParentRefs: []gwapiv1.ParentReference{{Name: "minecraft"}}},
					Status: gatewayv1alpha1.MinecraftRouteStatus{Parents: []gatewayv1alpha1.RouteParentStatus{{
						ParentRef: gwapiv1.ParentReference{Name: "minecraft"}, ControllerName: gatewayv1alpha1.ControllerName,
						Conditions: []metav1.Condition{{Type: gatewayv1alpha1.RouteConditionProgrammed, Status: metav1.ConditionTrue, ObservedGeneration: 3}}}}}}
				pod := &corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodRunning,
					Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: idle}}}}
				p := resolve.Result{Accepted: resolve.Accepted{RunStrategy: v1alpha1.RunOnDemand, IdleTimeout: metav1.Duration{Duration: time.Hour}},
					Hostnames: []string{"idle.play.example.com"}}
				srv := optest.NewServer("idle", "idle")
				srv.UID = "8f2b9a1e-4c3d-4e5f-9a6b-7c8d9e0f1a2b"
				srv.Status.Activity = &v1alpha1.ActivityStatus{RouteUID: "route-1", ChangeTime: idle}
				srv.Status.Wake = &v1alpha1.WakeStatus{RouteUID: "route-1"}
				sts := &appsv1.StatefulSet{}
				if draining {
					sts.Annotations = map[string]string{AnnotationDrainStarted: time.Now().Add(-time.Minute).Format(time.RFC3339)}
				}
				r := &Reconciler{}
				obs := &observed{route: route, pod: pod, sts: sts}
				if !draining {
					r.decideRun(srv, obs, p, 2*time.Minute, false)
					route.Status.Activity = &gatewayv1alpha1.RouteActivity{ReportSequence: 1}
				}
				if d := r.decideRun(srv, obs, p, 2*time.Minute, false); d.replicas != 0 && d.annotations[AnnotationDrainStarted] == "" {
					t.Fatalf("an idle server without a backup must drain: %+v", d)
				}
				d := r.decideRun(srv, obs, p, 2*time.Minute, true)
				if d.replicas != 1 || d.sleeping || d.persistWakeFirst || (!draining && d.annotations[AnnotationDrainStarted] != "") {
					t.Errorf("replicas %d, sleeping %v, drain started %q", d.replicas, d.sleeping, d.annotations[AnnotationDrainStarted])
				}
			})
		})
	}
}

// After downtime one backup is taken, for the newest missed slot, and the
// checkpoint moves past every missed slot: the next pass must not replay
// the downtime one slot at a time.
func TestDueSlotSkipsMissedSlots(t *testing.T) {
	sched, err := cron.ParseStandard("@hourly")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 5, 12, 30, 0, 0, time.UTC)
	tests := []struct {
		name string
		last time.Time
		want time.Time
		ok   bool
	}{
		{"nothing due", now.Add(-10 * time.Minute), time.Time{}, false},
		{"five slots missed", now.Add(-5 * time.Hour), time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := dueSlot(sched, tt.last, now)
			if ok != tt.ok || (ok && !got.Equal(tt.want)) {
				t.Errorf("dueSlot = %v, %v; want %v, %v", got, ok, tt.want, tt.ok)
			}
		})
	}
}

type cronFunc func(time.Time) time.Time

func (f cronFunc) Next(t time.Time) time.Time { return f(t) }

// cron returns the zero time for a schedule without an occurrence in the
// next five years (February 30th, say). Feeding that back into Next never
// ends and blocks the server controller's only worker.
func TestDueSlotStopsWithoutAnOccurrence(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 30, 0, 0, time.UTC)
	for _, tt := range []struct {
		name string
		// slots is how many occurrences Next finds before none is left.
		slots int
		ok    bool
	}{
		{"no occurrence", 0, false},
		{"none after the first", 1, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			sched := cronFunc(func(t0 time.Time) time.Time {
				if calls++; calls > 10 {
					t.Fatal("Next was called again after it found no occurrence")
				}
				if calls > tt.slots {
					return time.Time{}
				}
				return t0.Add(time.Minute)
			})
			if _, ok := dueSlot(sched, now.Add(-time.Hour), now); ok != tt.ok {
				t.Errorf("due = %v, want %v", ok, tt.ok)
			}
		})
	}

	synctest.Test(t, func(t *testing.T) {
		srv := optest.NewServer("feb30", "feb30")
		srv.Spec.Backups = &v1alpha1.BackupPolicy{Schedule: "0 0 30 2 *"}
		class := &v1alpha1.MinecraftServerClass{Spec: v1alpha1.MinecraftServerClassSpec{Backups: &v1alpha1.ClassBackups{LocationName: "default"}}}
		r := &Reconciler{Client: fakeClient(srv)}
		res, err := r.scheduleBackups(t.Context(), srv, class, nil, "", true)
		if err != nil {
			t.Fatal(err)
		}
		if res.violation == nil || res.violation.Reason != v1alpha1.ServerReasonInvalidSchedule || res.next != nil {
			t.Errorf("violation %+v, next %v; want InvalidSchedule and no next time", res.violation, res.next)
		}
	})
}

// A pass applies an object only when the API server may not hold what the
// operator applies: an unchanged object costs no write, another manager's
// edit to a field the operator owns is reverted on the next pass, and a
// changed object is applied.
func TestUnchangedAppliesAreSkipped(t *testing.T) {
	srv := optest.NewServer("skipping", "skipping")
	srv.UID = "8f2b9a1e-4c3d-4e5f-9a6b-7c8d9e0f1a2b"
	patches := 0
	c := fakeClientWith(interceptor.Funcs{Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
		patches++
		return c.Apply(ctx, obj, opts...)
	}}, srv)
	r := &Reconciler{Client: c}
	pass := func(want int, allowlist bool) *corev1.ConfigMap {
		t.Helper()
		srv := srv.DeepCopy()
		srv.Spec.Access = &v1alpha1.Access{Allowlist: &v1alpha1.Allowlist{Enabled: allowlist}}
		cm, _, err := AccessConfigMap(srv, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := r.ensure(t.Context(), srv, cm); err != nil {
			t.Fatal(err)
		}
		if patches != want {
			t.Fatalf("%d PATCH requests, want %d", patches, want)
		}
		got := &corev1.ConfigMap{}
		if err := c.Get(t.Context(), client.ObjectKeyFromObject(cm), got); err != nil {
			t.Fatal(err)
		}
		if got.Data[accessFile] != cm.Data[accessFile] {
			t.Fatalf("the API server holds %s, want %s", got.Data[accessFile], cm.Data[accessFile])
		}
		return got
	}
	pass(1, false)
	edited := pass(1, false)
	edited.Data[accessFile] = "{}"
	if err := c.Update(t.Context(), edited, client.FieldOwner("kubectl-edit")); err != nil {
		t.Fatal(err)
	}
	pass(2, false)
	pass(3, true)
}

// A start is counted once, even when the StatefulSet write that records
// its session failed and the next pass sees the old session again.
func TestStartsCountOnceAfterAFailedWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &Reconciler{}
		srv := optest.NewServer("counted", "counted")
		srv.UID = "8f2b9a1e-4c3d-4e5f-9a6b-7c8d9e0f1a2b"
		pod := &corev1.Pod{UID: "pod-1", Status: corev1.PodStatus{Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{{Name: "server", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}}}
		var usage *v1alpha1.UsageStatus
		for range 2 {
			if u, _, _ := r.accountUsage(srv, pod, ""); u != nil {
				usage = u
			}
		}
		if usage == nil || usage.Starts != 1 {
			t.Errorf("usage = %+v, want one start", usage)
		}
	})
}

// The poller ticks while passes run, so a tick or a pass can hold a clock
// read before the other ticked: running time never moves back for it.
func TestRunningTimeNeverMovesBack(t *testing.T) {
	for _, c := range []struct {
		name      string
		passFirst bool
	}{
		{"a tick after a pass", true},
		{"a pass after a tick", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := &Reconciler{}
			srv := optest.NewServer("ticked", "ticked")
			srv.UID = "8f2b9a1e-4c3d-4e5f-9a6b-7c8d9e0f1a2b"
			pod := &corev1.Pod{UID: "pod-1", Status: corev1.PodStatus{Phase: corev1.PodRunning,
				ContainerStatuses: []corev1.ContainerStatus{{Name: "server", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}}}
			var session string
			pass := func() { r.accountUsage(srv, pod, session) }
			tick := func() { r.tickUsage(srv.UID, session) }
			first, second := tick, pass
			if c.passFirst {
				first, second = pass, tick
			}
			// Every bubble's clock starts at the same instant, so the
			// second bubble runs 2s behind the first: the first counts up
			// to 62s, then the second reads the clock at 60s.
			synctest.Test(t, func(*testing.T) {
				srv.Status.Usage, session, _ = r.accountUsage(srv, pod, "")
				time.Sleep(62 * time.Second)
				first()
			})
			synctest.Test(t, func(t *testing.T) {
				time.Sleep(60 * time.Second)
				second()
				time.Sleep(2 * time.Second)
				pod.Status.ContainerStatuses[0].State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}}
				if u, _, _ := r.accountUsage(srv, pod, session); u == nil || u.RunningSeconds != 62 {
					t.Errorf("usage = %+v, want 62 running seconds", u)
				}
			})
		})
	}
}

// Running time keeps the fraction of a second each tick or pass leaves
// over, so a minute ticked in fractions still counts as a minute.
func TestRunningTimeKeepsFractions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &Reconciler{}
		srv := optest.NewServer("ticked", "ticked")
		srv.UID = "8f2b9a1e-4c3d-4e5f-9a6b-7c8d9e0f1a2b"
		pod := &corev1.Pod{UID: "pod-1", Status: corev1.PodStatus{Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{{Name: "server", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}}}
		var session string
		srv.Status.Usage, session, _ = r.accountUsage(srv, pod, "")
		time.Sleep(1500 * time.Millisecond)
		r.tickUsage(srv.UID, session)
		time.Sleep(1700 * time.Millisecond)
		r.accountUsage(srv, pod, session)
		time.Sleep(800 * time.Millisecond)
		r.tickUsage(srv.UID, session)
		pod.Status.ContainerStatuses[0].State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}}
		if u, _, _ := r.accountUsage(srv, pod, session); u == nil || u.RunningSeconds != 4 {
			t.Errorf("usage = %+v, want 4 running seconds", u)
		}
	})
}

// Edits never interrupt a running server: the template is rewritten only
// when the server does not run, on a new restart request, for platform
// changes on an Immediate class, or once an update is overdue.
func TestPlanUpdate(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	running := &corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{
		{Name: "server", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}}}
	applied := &resolve.Applied{Runtime: runtimev1.Runtime{Type: runtimev1.SoftwarePaper, Version: "1.21.4", Image: optest.PaperImage}}
	specEdit := func(a *resolve.Applied) { a.Server.Game.Hardcore = new(true) }
	rebuiltImage := func(a *resolve.Applied) { a.Runtime.Image = optest.OlderPaper }
	overdue := &v1alpha1.ClassLifecycle{MaxUpdateDelay: &metav1.Duration{Duration: time.Hour}}
	tests := []struct {
		name       string
		edit       func(*resolve.Applied)
		pod        *corev1.Pod
		generation int64  // of the server; the template applied generation 1
		restart    string // spec.restartRequest; the template recorded "r1"
		lifecycle  *v1alpha1.ClassLifecycle
		waited     time.Duration // since the platform update became pending
		players    int32
		full       bool
	}{
		{name: "a spec edit waits while the server runs", edit: specEdit, pod: running, generation: 2, restart: "r1"},
		{name: "a stopped server takes the edit", edit: specEdit, generation: 2, restart: "r1", full: true},
		{name: "a new restart request applies it", edit: specEdit, pod: running, generation: 2, restart: "r2", full: true},
		{name: "an Immediate class applies a platform change", edit: rebuiltImage, pod: running, generation: 1, restart: "r1",
			lifecycle: &v1alpha1.ClassLifecycle{UpdatePolicy: v1alpha1.UpdateImmediate}, full: true},
		{name: "an Immediate class keeps spec edits for the next start", edit: specEdit, pod: running, generation: 2, restart: "r1",
			lifecycle: &v1alpha1.ClassLifecycle{UpdatePolicy: v1alpha1.UpdateImmediate}},
		{name: "an overdue update restarts an empty server", edit: rebuiltImage, pod: running, generation: 1, restart: "r1",
			lifecycle: overdue, waited: 61 * time.Minute, full: true},
		{name: "an overdue update waits for players to leave", edit: rebuiltImage, pod: running, generation: 1, restart: "r1",
			lifecycle: overdue, waited: 61 * time.Minute, players: 3},
		{name: "an overdue update stops waiting for players", edit: rebuiltImage, pod: running, generation: 1, restart: "r1",
			lifecycle: overdue, waited: 2 * time.Hour, players: 3, full: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := optest.NewServer("planned", "planned")
			srv.Generation, srv.Spec.RestartRequest = tt.generation, tt.restart
			srv.Status.Players = &v1alpha1.PlayersStatus{Online: tt.players}
			if tt.waited > 0 {
				srv.Status.PlatformUpdatePendingSince = &metav1.Time{Time: now.Add(-tt.waited)}
			}
			desired := *applied
			tt.edit(&desired)
			class := &v1alpha1.MinecraftServerClass{Spec: v1alpha1.MinecraftServerClassSpec{Lifecycle: tt.lifecycle}}
			obs := &observed{class: class, pod: tt.pod, applied: applied, appliedHash: applied.Hash(), appliedGeneration: 1,
				sts: &appsv1.StatefulSet{Spec: appsv1.StatefulSetSpec{Template: corev1.PodTemplateSpec{
					Annotations: map[string]string{AnnotationRestartRequest: "r1"}}}}}
			plan := planUpdate(srv, obs, &desired, now)
			if plan.full != tt.full {
				t.Fatalf("full = %v, want %v", plan.full, tt.full)
			}
			want := applied.Hash()
			if tt.full {
				want = desired.Hash()
			}
			if got := plan.template(srv, obs).hash; got != want {
				t.Errorf("the template runs %s, want %s", got, want)
			}
		})
	}
}

// A BeforeUpdate backup gates one update of one server: a server recreated
// under the same name, and a later update to the same configuration (after
// a restore brought back an older world, say), take their own.
func TestBeforeUpdateBackupBelongsToOneUpdate(t *testing.T) {
	srv := optest.NewServer("updating", "updating")
	srv.UID = "8f2b9a1e-4c3d-4e5f-9a6b-7c8d9e0f1a2b"
	c := fakeClient(srv)
	r := &Reconciler{Client: c}
	phase := func(srv *v1alpha1.MinecraftServer, appliedGeneration int64) v1alpha1.OperationPhase {
		t.Helper()
		p, _, err := r.beforeUpdatePhase(t.Context(), srv, beforeUpdateKey(srv, appliedGeneration, "0123456789"))
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	phase(srv, 3)
	var list v1alpha1.MinecraftBackupList
	if err := c.List(t.Context(), &list); err != nil || len(list.Items) != 1 {
		t.Fatalf("backups = %v %v", list.Items, err)
	}
	b := &list.Items[0]
	b.Status.Phase = v1alpha1.OperationCompleted
	if err := c.Status().Update(t.Context(), b); err != nil {
		t.Fatal(err)
	}
	if p := phase(srv, 3); p != v1alpha1.OperationCompleted {
		t.Errorf("the update's own backup = %q, want Completed", p)
	}
	if p := phase(srv, 7); p != "" {
		t.Errorf("a later update reuses a backup in phase %q", p)
	}
	recreated := srv.DeepCopy()
	recreated.UID = "00000000-0000-4000-8000-000000000000"
	if p := phase(recreated, 3); p != "" {
		t.Errorf("a recreated server reuses a backup in phase %q", p)
	}
}

// A configuration whose ConfigMap is missing or was edited says nothing
// about the world on an initialized volume, so it never waives the backup
// before an update to a newer world format: the world recorded on the
// volume decides, and without one the backup is taken. A ConfigMap only the
// cache has not seen yet is still trusted, and a template that names the
// desired hash already runs that configuration: there is no update.
func TestUnknownConfigurationKeepsTheBackupBeforeUpdate(t *testing.T) {
	srv := optest.NewServer("unknown", "unknown")
	srv.UID = "8f2b9a1e-4c3d-4e5f-9a6b-7c8d9e0f1a2b"
	class := &v1alpha1.MinecraftServerClass{Name: "unknown",
		Spec: v1alpha1.MinecraftServerClassSpec{CatalogName: "unknown", Backups: &v1alpha1.ClassBackups{LocationName: "default"}}}
	older := &resolve.Applied{}
	older.Runtime = runtimev1.Runtime{Type: runtimev1.SoftwarePaper, Version: "1.21.1", Image: optest.OlderPaper, DataVersion: 3955}
	older.Server.Software = runtimev1.Software{Type: runtimev1.SoftwarePaper, Version: "1.21.1"}
	older.Server.Game.MOTD = "original"
	desired := *older
	desired.Runtime = runtimev1.Runtime{Type: runtimev1.SoftwarePaper, Version: "1.21.4", Image: optest.PaperImage, DataVersion: 4189}
	desired.Server.Software = runtimev1.Software{Type: runtimev1.SoftwarePaper, Version: "1.21.4"}
	configMap := func(a *resolve.Applied) *corev1.ConfigMap {
		cm, err := ConfigMap(srv, a, a.Hash())
		if err != nil {
			t.Fatal(err)
		}
		return cm
	}
	// The desired runtime with another MOTD: a settings change, which takes
	// no backup once the configuration is read.
	motd := desired
	motd.Server.Game.MOTD = "before"
	// Edited to claim the desired runtime: trusted, it would waive the backup.
	forged := *older
	forged.Runtime = desired.Runtime
	edited := configMap(older)
	edited.Data[ConfigFile] = configMap(&forged).Data[ConfigFile]
	paper := map[string]string{workload.AnnotationWorldSoftwareType: string(v1alpha1.SoftwarePaper), workload.AnnotationWorldDataVersion: "3955"}
	tests := []struct {
		name         string
		template     *resolve.Applied // the configuration the StatefulSet references
		cached, live *corev1.ConfigMap
		world        map[string]string
		backup       bool
	}{
		{name: "an edited ConfigMap", template: older, cached: edited, live: edited, world: paper, backup: true},
		{name: "a deleted ConfigMap", template: older, world: paper, backup: true},
		{name: "no recorded world", template: older, backup: true},
		{name: "a ConfigMap behind the cache", template: &motd, live: configMap(&motd)},
		{name: "a deleted ConfigMap of the desired configuration", template: &desired},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sts := &appsv1.StatefulSet{Name: srv.Name, Namespace: srv.Namespace,
				Spec: appsv1.StatefulSetSpec{Template: corev1.PodTemplateSpec{
					Annotations: map[string]string{AnnotationConfigHash: tt.template.Hash()}}}}
			pvc := workload.PersistentVolumeClaim(srv, resource.MustParse("10Gi"), nil)
			pvc.Annotations = map[string]string{workload.AnnotationDataInitializedTime: "2026-12-01T10:00:00Z"}
			maps.Copy(pvc.Annotations, tt.world)
			objects := func(cm *corev1.ConfigMap) client.Client {
				objs := []client.Object{srv, class, sts, pvc}
				if cm != nil {
					objs = append(objs, cm.DeepCopy())
				}
				return fakeClient(objs...)
			}
			r := &Reconciler{Client: objects(tt.cached), APIReader: objects(tt.live)}
			obs, err := r.observe(t.Context(), srv)
			if err != nil {
				t.Fatal(err)
			}
			plan := planUpdate(srv, obs, &desired, time.Now())
			if backup := plan.full && !plan.same && beforeUpdateNeeded(srv, obs, &desired); backup != tt.backup {
				t.Errorf("the update to Paper 1.21.4 takes a backup: %v, want %v (configuration trusted %v)", backup, tt.backup, obs.applied != nil)
			}
		})
	}
}

// A modpack change can delete modded blocks from the world for good, so it
// takes the backup before the update, as a new world format does. Without
// a trusted configuration only the world on the volume decides.
func TestModpackChangeTakesTheBackupBeforeUpdate(t *testing.T) {
	srv := optest.NewServer("modded", "modded")
	srv.Spec.Software = v1alpha1.Software{Type: v1alpha1.SoftwareFabric, Version: "1.21.4"}
	class := &v1alpha1.MinecraftServerClass{Name: "modded",
		Spec: v1alpha1.MinecraftServerClassSpec{CatalogName: "modded", Backups: &v1alpha1.ClassBackups{LocationName: "default"}}}
	pack := func(version string) *runtimev1.Modpack {
		return &runtimev1.Modpack{URL: "https://cdn.modrinth.com/pack-" + version + ".mrpack", Checksum: "sha512:" + strings.Repeat("e", 128),
			Exclude: []string{"config/a/*"}}
	}
	running := func(mp *runtimev1.Modpack) *resolve.Applied {
		a := &resolve.Applied{}
		a.Runtime = runtimev1.Runtime{Type: runtimev1.SoftwareFabric, Version: "1.21.4", Image: optest.PaperImage, DataVersion: 4189,
			LoaderVersion: "0.16.10"}
		a.Server.Software = runtimev1.Software{Type: runtimev1.SoftwareFabric, Version: "1.21.4"}
		a.Server.Modpack = mp
		return a
	}
	excluded := pack("1")
	excluded.Exclude = append(excluded.Exclude, "mods/journeymap-*.jar")
	fabric := &v1alpha1.WorldStatus{SoftwareType: v1alpha1.SoftwareFabric, DataVersion: 4189}
	tests := []struct {
		name             string
		applied, desired *resolve.Applied
		unknown          bool // the configuration is not trusted
		backup           bool
	}{
		{name: "the same modpack", applied: running(pack("1")), desired: running(pack("1"))},
		{name: "a new modpack version", applied: running(pack("1")), desired: running(pack("2")), backup: true},
		{name: "a new exclude", applied: running(pack("1")), desired: running(excluded), backup: true},
		{name: "a modpack added", applied: running(nil), desired: running(pack("1")), backup: true},
		{name: "a modpack removed", applied: running(pack("1")), desired: running(nil), backup: true},
		{name: "an unknown configuration", applied: running(pack("1")), desired: running(pack("2")), unknown: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			obs := &observed{class: class, sts: &appsv1.StatefulSet{}, dataInitialized: &metav1.Time{}, world: fabric, applied: tt.applied}
			if tt.unknown {
				obs.applied = nil
			}
			if got := beforeUpdateNeeded(srv, obs, tt.desired); got != tt.backup {
				t.Errorf("backup before the update = %v, want %v", got, tt.backup)
			}
		})
	}
}

// A cache that still shows the StatefulSet from before an update names a
// ConfigMap collected since. That says nothing about the configuration: the
// pass waits for the cache instead of taking a backup before an update
// that is already applied.
func TestStaleStatefulSetTakesNoBackupBeforeUpdate(t *testing.T) {
	srv := optest.NewServer("lagging", "lagging")
	srv.UID = "8f2b9a1e-4c3d-4e5f-9a6b-7c8d9e0f1a2b"
	class := &v1alpha1.MinecraftServerClass{Name: "lagging",
		Spec: v1alpha1.MinecraftServerClassSpec{CatalogName: "lagging", Backups: &v1alpha1.ClassBackups{LocationName: "default"}}}
	catalog := &v1alpha1.MinecraftRuntimeCatalog{Name: "lagging",
		Spec: v1alpha1.MinecraftRuntimeCatalogSpec{Images: []v1alpha1.RuntimeImage{
			{Type: v1alpha1.SoftwarePaper, Version: "1.21.4", Image: optest.PaperImage, DataVersion: 4189}}}}
	pvc := workload.PersistentVolumeClaim(srv, resource.MustParse("10Gi"), nil)
	pvc.Annotations = map[string]string{workload.AnnotationDataInitializedTime: "2026-12-01T10:00:00Z"}
	older := &resolve.Applied{}
	older.Runtime = runtimev1.Runtime{Type: runtimev1.SoftwarePaper, Version: "1.21.1", Image: optest.OlderPaper, DataVersion: 3955}
	older.Server.Software = runtimev1.Software{Type: runtimev1.SoftwarePaper, Version: "1.21.1"}
	updated := *older
	updated.Runtime = runtimev1.Runtime{Type: runtimev1.SoftwarePaper, Version: "1.21.4", Image: optest.PaperImage, DataVersion: 4189}
	updated.Server.Software = runtimev1.Software{Type: runtimev1.SoftwarePaper, Version: "1.21.4"}
	statefulSet := func(a *resolve.Applied) *appsv1.StatefulSet {
		return StatefulSet(srv, StatefulSetInput{Applied: a, Hash: a.Hash(), ClaimName: pvc.Name})
	}
	cm, err := ConfigMap(srv, &updated, updated.Hash())
	if err != nil {
		t.Fatal(err)
	}
	cached := fakeClient(srv, class, catalog, pvc, statefulSet(older))
	r := &Reconciler{Client: cached, APIReader: fakeClient(srv, class, catalog, pvc, statefulSet(&updated), cm), Agents: optest.Keyring}
	res, err := r.Reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key(srv.Name)})
	var list v1alpha1.MinecraftBackupList
	if err := cached.List(t.Context(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 0 {
		t.Errorf("a pass on the stale StatefulSet took backup %s before an update already applied", list.Items[0].Name)
	}
	if err != nil || res.RequeueAfter == 0 {
		t.Errorf("the pass does not wait for the cache: %+v, %v", res, err)
	}
}

// A bootstrapped server whose volume was deleted names the way out instead
// of waiting once a second for a volume that never comes; one the cache
// shows uninitialized only because it lags waits for it.
func TestBootstrappedServerWithoutItsVolume(t *testing.T) {
	for _, volumeKept := range []bool{false, true} {
		t.Run(fmt.Sprintf("volume kept %v", volumeKept), func(t *testing.T) {
			srv := optest.NewServer("bootstrapped", "bootstrapped")
			srv.UID = "8f2b9a1e-4c3d-4e5f-9a6b-7c8d9e0f1a2b"
			srv.Spec.Bootstrap = &v1alpha1.DataSource{Backup: &v1alpha1.LocalBackupReference{Name: "world", UID: "44444444-5555-4666-8777-888888888888"}}
			rs := &v1alpha1.MinecraftRestore{Name: "bootstrapped-bootstrap", Namespace: "games",
				Spec:   v1alpha1.MinecraftRestoreSpec{ServerName: "bootstrapped", ServerUID: v1alpha1.UID(srv.UID)},
				Status: v1alpha1.MinecraftRestoreStatus{Phase: v1alpha1.OperationCompleted}}
			objs := []client.Object{srv, rs}
			if volumeKept {
				pvc := workload.PersistentVolumeClaim(srv, resource.MustParse("10Gi"), nil)
				pvc.Annotations = map[string]string{workload.AnnotationDataInitializedTime: "2026-12-01T10:00:00Z"}
				objs = append(objs, pvc)
			}
			c := fakeClientWith(interceptor.Funcs{Apply: func(context.Context, client.WithWatch, runtime.ApplyConfiguration, ...client.ApplyOption) error {
				return nil // the Jobs' NetworkPolicy
			}}, objs...)
			r := &Reconciler{Client: c, APIReader: c}
			res, err := r.bootstrap(t.Context(), srv, resolve.Result{}, newStatusBuilder(srv, &observed{}, time.Now()))
			if err != nil {
				t.Fatal(err)
			}
			if err := c.Get(t.Context(), optest.Key(srv.Name), srv); err != nil {
				t.Fatal(err)
			}
			cond := optest.Condition(srv, v1alpha1.ServerConditionDataInitialized)
			if volumeKept {
				if res.RequeueAfter == 0 || cond.Reason == v1alpha1.ServerReasonBootstrapFailed {
					t.Errorf("with the volume behind the cache: %+v, %s; want to wait for it", res, cond.Reason)
				}
				return
			}
			if res != (reconcile.Result{}) || cond.Reason != v1alpha1.ServerReasonBootstrapFailed || !strings.Contains(cond.Message, rs.Name) {
				t.Errorf("without the volume: %+v, %s: %s; want BootstrapFailed naming %s and no requeue", res, cond.Reason, cond.Message, rs.Name)
			}
		})
	}
}

// A failure on the first resource must leave a visible phase without
// acknowledging a start that has not reached the StatefulSet.
func TestProvisioningBeforeVolumeApply(t *testing.T) {
	srv := optest.NewServer("new", "standard")
	srv.UID = "8f2b9a1e-4c3d-4e5f-9a6b-7c8d9e0f1a2b"
	srv.Spec.StartRequest = "request-1"
	srv.Generation = 1
	class := optest.Class()
	class.Spec.CatalogName = "default"
	catalog := &v1alpha1.MinecraftRuntimeCatalog{Name: "default",
		Spec: v1alpha1.MinecraftRuntimeCatalogSpec{Images: []v1alpha1.RuntimeImage{
			{Type: v1alpha1.SoftwarePaper, Version: "1.21.4", Image: optest.PaperImage, DataVersion: 4189},
		}}}
	failure := errors.New("volume provisioning delayed")
	c := fakeClientWith(interceptor.Funcs{Apply: func(context.Context, client.WithWatch, runtime.ApplyConfiguration, ...client.ApplyOption) error {
		return failure
	}}, srv, class, catalog)
	r := &Reconciler{Client: c, APIReader: c, Agents: optest.Keyring, Network: optest.Network}
	key := optest.Key(srv.Name)
	for range 2 {
		if _, err := r.reconcile(t.Context(), reconcile.Request{NamespacedName: key}); !errors.Is(err, failure) {
			t.Fatalf("first apply: %v", err)
		}
		var got v1alpha1.MinecraftServer
		if err := c.Get(t.Context(), key, &got); err != nil {
			t.Fatal(err)
		}
		if got.Status.Phase != v1alpha1.ServerProvisioning || got.Status.ObservedStartRequest != "" || got.Status.AppliedGeneration != 0 || got.Status.Usage != nil {
			t.Fatalf("a start was lost or acknowledged early: %+v", got.Status)
		}
		if err := optest.ExpectCondition(&got, v1alpha1.ServerConditionProgressing, metav1.ConditionTrue, reasonProvisioning); err != nil {
			t.Fatal(err)
		}
	}
}

func TestProvisioningEndsAtTheServerContainer(t *testing.T) {
	waiting := corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}}
	running := corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
	crash := corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}
	for _, tt := range []struct {
		name      string
		container corev1.ContainerStatus
		phase     v1alpha1.ServerPhase
		detail    string
	}{
		{"sidecar alone", corev1.ContainerStatus{Name: "sidecar", State: running}, v1alpha1.ServerProvisioning, "server container"},
		{"image pull", corev1.ContainerStatus{Name: "server", State: waiting}, v1alpha1.ServerProvisioning, "ImagePullBackOff"},
		{"agent running", corev1.ContainerStatus{Name: "server", State: running}, v1alpha1.ServerStarting, "does not accept players"},
		{"retry", corev1.ContainerStatus{Name: "server", State: crash, RestartCount: 1}, v1alpha1.ServerStarting, "CrashLoopBackOff"},
		{"crash loop", corev1.ContainerStatus{Name: "server", State: crash, RestartCount: 4}, v1alpha1.ServerFailed, "CrashLoopBackOff"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := optest.NewServer("launch", "standard")
			pod := &corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{tt.container}}}
			st := newStatusBuilder(srv, &observed{pod: pod}, time.Now())
			st.replicas = new(int32(1))
			srv.Status = st.build()
			ready := optest.Condition(srv, v1alpha1.ServerConditionReady)
			if srv.Status.Phase != tt.phase || ready.Status != metav1.ConditionFalse || !strings.Contains(ready.Message, tt.detail) {
				t.Fatalf("phase %s, ready %+v", srv.Status.Phase, ready)
			}
		})
	}
}

func TestStatusBuilderDoesNotChangeBorrowedServer(t *testing.T) {
	srv := optest.Server()
	srv.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue}}
	srv.Status.Storage = &v1alpha1.StorageStatus{UsedBytes: 42}
	srv.Status.Upgrade = &v1alpha1.UpgradeStatus{TargetHash: "pending"}
	before := srv.Status.DeepCopy()

	st := newStatusBuilder(srv, &observed{}, time.Now())
	st.setCondition("Ready", metav1.ConditionFalse, "Starting", "waiting for the game")
	st.usedBytes(64)
	st.next.Upgrade.AttemptedContentSHA256 = "attempted"
	if !reflect.DeepEqual(&srv.Status, before) {
		t.Fatal("building status modified the cached server before the API write")
	}
}

func TestStatusResponseDoesNotChangeBorrowedServer(t *testing.T) {
	cached := optest.NewServer("demo", "standard")
	cached.Labels = map[string]string{"source": "cache"}
	cached.Status.Conditions = []metav1.Condition{{Type: "Ready", Message: "cached"}}
	r := &Reconciler{Client: fakeClientWith(interceptor.Funcs{
		SubResourceUpdate: func(_ context.Context, _ client.Client, _ string, obj client.Object, _ ...client.SubResourceUpdateOption) error {
			// The client decodes the entire server returned by the API in place.
			response := obj.(*v1alpha1.MinecraftServer)
			response.Labels["source"] = "response"
			response.Spec.Hostnames[0] = "updated.example.com"
			response.Status.Conditions[0].Message = "updated"
			response.ResourceVersion = "2"
			return nil
		},
	})}
	srv := *cached
	if err := r.updateStatus(t.Context(), &srv); err != nil {
		t.Fatal(err)
	}
	if srv.ResourceVersion != "2" || cached.Labels["source"] != "cache" ||
		cached.Spec.Hostnames[0] != "demo.play.example.com" || cached.Status.Conditions[0].Message != "cached" {
		t.Fatal("the response must refresh the working copy alone")
	}
}

func TestAppliedAddonsFollowStoredConfig(t *testing.T) {
	srv := optest.Server()
	srv.Generation, srv.Status.AppliedGeneration = 1, 1
	srv.Spec.Addons = []v1alpha1.Addon{{Name: "requested"}}
	for _, raw := range []string{
		`{"server":{}}`,
		`{"server":{"addons":null}}`,
		`{"server":{"addons":[]}}`,
		`{"server":{"addons":[{"name":"one"},{"name":"two"}]}}`,
	} {
		var want resolve.Applied
		if err := json.Unmarshal([]byte(raw), &want); err != nil {
			t.Fatal(err)
		}
		hash := resolve.HashOf([]byte(raw))
		cm := &corev1.ConfigMap{Namespace: srv.Namespace, Name: ConfigName(srv, hash), Data: map[string]string{ConfigFile: raw}}
		sts := &appsv1.StatefulSet{}
		sts.Spec.Template.Annotations = map[string]string{AnnotationConfigHash: hash}
		got, _, err := AppliedConfig(t.Context(), fakeClient(cm), srv, sts)
		if err != nil || got == nil || !reflect.DeepEqual(got.Server.Addons, want.Server.Addons) {
			t.Fatalf("stored addons changed when reading %s: %v", raw, err)
		}
	}
}
