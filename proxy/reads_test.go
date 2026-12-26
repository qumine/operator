package proxy

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
)

// A web map reads hundreds of files at once, which must not become as many
// checks at the API server. What was checked a moment ago never lets a write
// through, and never reaches the address of a Pod that is gone.
func TestReadsShareOneCheck(t *testing.T) {
	srv, sts := stoppedServer(), statefulSet(stoppedServer(), 0)
	var checks atomic.Int32
	funcs := interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if pod, ok := obj.(*corev1.Pod); ok {
				pod.UID = "0c1d2e3f-0000-4000-8000-000000000001"
				pod.Status = corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.1.2.5",
					Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}
			}
			return c.Create(ctx, obj, opts...)
		},
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*appsv1.StatefulSet); ok {
				checks.Add(1)
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}
	ts, ag, c := setupWith(t, funcs, srv, sts)
	url := ts.URL + "/v1/namespaces/t/servers/cold/files/bluemap/web/settings.json"

	if resp := do(t, http.MethodGet, url, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("first read: %s", resp.Status)
	}
	one := checks.Load()
	for range 50 {
		if resp := do(t, http.MethodGet, url, ""); resp.StatusCode != http.StatusOK {
			t.Fatalf("read: %s", resp.Status)
		}
	}
	if n := checks.Load(); n != one {
		t.Errorf("50 more reads made %d checks, want none", n-one)
	}

	rs := &v1alpha1.MinecraftRestore{Name: "restore", Namespace: "t",
		Spec:   v1alpha1.MinecraftRestoreSpec{ServerUID: v1alpha1.UID(srv.UID), ServerName: v1alpha1.ServerName(srv.Name)},
		Status: v1alpha1.MinecraftRestoreStatus{Phase: v1alpha1.OperationRunning}}
	if err := c.Create(t.Context(), rs); err != nil {
		t.Fatal(err)
	}
	if resp := do(t, http.MethodPut, url, "{}"); resp.StatusCode != http.StatusConflict {
		t.Errorf("a write during a restore: %s, want 409", resp.Status)
	}

	pod := &corev1.Pod{}
	if err := c.Get(t.Context(), client.ObjectKey{Namespace: "t", Name: "cold-files"}, pod); err != nil {
		t.Fatal(err)
	}
	pod.Finalizers = []string{"example.com/terminating"}
	if err := c.Update(t.Context(), pod); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(t.Context(), pod); err != nil {
		t.Fatal(err)
	}
	before := len(ag.calls)
	if resp := do(t, http.MethodGet, url, ""); resp.StatusCode != http.StatusConflict {
		t.Errorf("a read after the restore took the volume: %s, want 409", resp.Status)
	}
	if got := ag.calls[before:]; len(got) != 0 {
		t.Errorf("reached a Pod that is going away: %s", strings.Join(got, ", "))
	}
}
