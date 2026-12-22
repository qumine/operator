package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/agent"
	"github.com/qumine/operator/optest"
	"github.com/qumine/operator/workload"
)

// Geyser's health is reported next to a Java server that stays ready.
func TestBedrockReady(t *testing.T) {
	srv, now := optest.Server(), time.Now()
	srv.Spec.Bedrock = &v1alpha1.Bedrock{}
	pod := &corev1.Pod{Status: corev1.PodStatus{
		Phase:             corev1.PodRunning,
		Conditions:        []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		ContainerStatuses: []corev1.ContainerStatus{{Name: "server", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}},
	}}
	obs := &observed{class: optest.Class(), pod: pod}
	condition := func(r agentReading) *metav1.Condition {
		t.Helper()
		b := newStatusBuilder(srv, obs, now)
		b.replicas = new(int32(1))
		if r.current(pod, now) {
			b.geyser = r.geyser
		}
		next := b.build()
		if !meta.IsStatusConditionTrue(next.Conditions, v1alpha1.ServerConditionReady) {
			t.Fatalf("Java is not ready: %+v", next.Conditions)
		}
		return meta.FindStatusCondition(next.Conditions, v1alpha1.ServerConditionBedrockReady)
	}
	session := workload.Session(pod)
	for _, tt := range []struct {
		name    string
		reading agentReading
		status  metav1.ConditionStatus
		reason  string
	}{
		{"answering", agentReading{session: session, readAt: now, geyser: sidecarHealth{checked: true, ready: true}}, metav1.ConditionTrue, reasonReady},
		{"broken", agentReading{session: session, readAt: now, geyser: sidecarHealth{checked: true}}, metav1.ConditionFalse, "GeyserUnavailable"},
		{"not checked", agentReading{session: session, readAt: now}, metav1.ConditionUnknown, "GeyserCheckPending"},
		{"another Pod's", agentReading{session: "previous", readAt: now, geyser: sidecarHealth{checked: true, ready: true}}, metav1.ConditionUnknown, "GeyserCheckPending"},
		{"stale", agentReading{session: session, readAt: now.Add(-2 * playersPollPeriod), geyser: sidecarHealth{checked: true, ready: true}}, metav1.ConditionUnknown, "GeyserCheckPending"},
	} {
		if got := condition(tt.reading); got == nil || got.Status != tt.status || got.Reason != tt.reason {
			t.Errorf("%s: %+v, want %s/%s", tt.name, got, tt.status, tt.reason)
		}
	}
	srv.Spec.Bedrock = nil
	if got := condition(agentReading{}); got != nil {
		t.Errorf("a Java-only server reports %+v", got)
	}
}

// A change in Geyser's health alone reaches the status.
func TestPollerReportsGeyserChanges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPoller(&emptyingAgents{}, func(types.UID, string) {})
		var broken atomic.Bool
		p.translator = func(_ context.Context, address string) error {
			if address != "10.0.0.1:19132" {
				t.Errorf("checked %s", address)
			}
			if broken.Load() {
				return errors.New("connection refused")
			}
			return nil
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error)
		go func() { done <- p.Start(ctx) }()
		srv := types.NamespacedName{Namespace: "games", Name: "crossplay"}
		p.watch(ctx, pollTarget{server: srv, uid: "uid", session: "pod-1/0", endpoint: agent.Endpoint{Address: "10.0.0.1:8080"}, geyser: "10.0.0.1:19132"})
		<-p.changed
		if r, _ := p.reading(srv); r.geyser != (sidecarHealth{checked: true, ready: true}) {
			t.Errorf("reading = %+v", r.geyser)
		}
		// The second read settles the player count.
		time.Sleep(playersPollPeriod)
		synctest.Wait()
		select {
		case <-p.changed:
		default:
		}
		broken.Store(true)
		<-p.changed
		if r, _ := p.reading(srv); r.geyser != (sidecarHealth{checked: true}) {
			t.Errorf("reading = %+v", r.geyser)
		}
		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}

func TestCheckGeyser(t *testing.T) {
	code := http.StatusOK
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/join" {
			t.Errorf("asked for %s", r.URL.Path)
		}
		w.WriteHeader(code)
	}))
	address := strings.TrimPrefix(s.URL, "http://")
	if err := checkGeyser(t.Context(), address); err != nil {
		t.Error(err)
	}
	code = http.StatusServiceUnavailable
	if checkGeyser(t.Context(), address) == nil {
		t.Error("accepted an unavailable answer")
	}
	s.Close()
	if checkGeyser(t.Context(), address) == nil {
		t.Error("accepted a closed port")
	}
}
