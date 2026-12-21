package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/yaml"

	agentv1 "github.com/qumine/operator/api/agent/v1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/agent"
	"github.com/qumine/operator/workload"
)

func statsServer(t *testing.T, ag agentClient, denied map[string]bool, objs ...client.Object) *Server {
	t.Helper()
	c := fake.NewClientBuilder().WithScheme(testScheme()).WithObjects(objs...).Build()
	return &Server{Client: c, APIReader: c, Agents: agent.NewKeyring([]byte("0123456789abcdef0123456789abcdef")),
		AgentClient: ag, authorizer: allow{denied: denied}}
}

func get(t *testing.T, s *Server, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
	return rec
}

// The stats of a running server are the agent's display fields; what the
// agent reports for the operator (its access report) stays with the
// operator.
func TestStats(t *testing.T) {
	srv := server("srv")
	at := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	want := agentv1.Status{
		State: agentv1.StateRunning, Players: agentv1.Players{Online: 3, Max: 20}, DataUsedBytes: 1 << 30, StartedAt: at.Add(-time.Hour),
		Voice:        &agentv1.VoiceStatus{Probe: true, Gateways: 2, Registrations: 3},
		Ticks:        &agentv1.Ticks{At: at, TPS: 19.9, MSPT: new(8.5)},
		Roster:       &agentv1.Roster{Names: []string{"Alex", "Sam", "Robin"}, Complete: true},
		Installation: &agentv1.Installation{Phase: "Ready", Source: "cache", Cache: "verified", PhaseStartedAt: at},
		Resources: &agentv1.Resources{At: at, Session: "s1", CPUUsageMicros: 123456789, CPUMillis: 850, CPULimitMillis: 2000,
			MemoryBytes: 3 << 30, MemoryLimitBytes: 4 << 30, Heap: &agentv1.Heap{UsedBytes: 1 << 30, MaxBytes: 3 << 30, At: at}},
	}
	reported := want
	reported.Access = &agentv1.AccessReport{Generation: 2, PlayersAdded: []agentv1.AccessPlayer{{UUID: "069a79f4-44e9-4726-a5be-fca90e38aaf5", Name: "Notch"}}}
	ag := &recordingAgent{status: reported}
	s := statsServer(t, ag, nil, srv, runningPod(srv))
	rec := get(t, s, "/v1/namespaces/t/servers/srv/stats")
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("stats: %d, Content-Type %q: %s", rec.Code, rec.Header().Get("Content-Type"), rec.Body)
	}
	var got agentv1.Status
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("stats = %+v, want %+v", got, want)
	}
	if strings.Contains(rec.Body.String(), `"access"`) {
		t.Errorf("the access report must not pass: %s", rec.Body)
	}
	if want := []string{"status 10.1.2.3:8080"}; !slices.Equal(ag.calls, want) {
		t.Errorf("agent calls = %v, want %v", ag.calls, want)
	}

	// An older agent or one without cgroup v2 omits resource readings.
	ag.status = agentv1.Status{State: agentv1.StateStarting}
	rec = get(t, s, "/v1/namespaces/t/servers/srv/stats")
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "resources") {
		t.Fatalf("stats: %d %s", rec.Code, rec.Body)
	}
}

// Stats need get on minecraftservers/stats, checked before anything else;
// an unknown server is a 404.
func TestStatsAccess(t *testing.T) {
	srv := server("srv")
	ag := &recordingAgent{}
	s := statsServer(t, ag, map[string]bool{"get minecraftservers/stats": true}, srv, runningPod(srv))
	if rec := get(t, s, "/v1/namespaces/t/servers/srv/stats"); rec.Code != http.StatusForbidden {
		t.Errorf("without access: %d %s", rec.Code, rec.Body)
	}
	if len(ag.calls) > 0 {
		t.Errorf("a refused request reached the agent: %v", ag.calls)
	}
	s = statsServer(t, ag, nil)
	if rec := get(t, s, "/v1/namespaces/t/servers/gone/stats"); rec.Code != http.StatusNotFound {
		t.Errorf("an unknown server: %d %s", rec.Code, rec.Body)
	}
}

// Only the server's own running Pod is asked: a files Pod's agent would
// report the files Pod's numbers.
func TestStatsNotRunning(t *testing.T) {
	srv := server("srv")
	pending := runningPod(srv)
	pending.Status.Phase = corev1.PodPending
	crashing := runningPod(srv)
	crashing.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "server",
		State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}}}
	filesPod := runningPod(srv)
	filesPod.Name = workload.FilesPodName(srv)
	filesPod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	// A Pod of a deleted server of the same name.
	other := runningPod(srv)
	other.Labels[v1alpha1.LabelServerUID] = "0b7d2c4e-1111-4222-8333-944455556666"
	for name, objs := range map[string][]client.Object{
		"no Pod":      nil,
		"pending":     {pending},
		"crashing":    {crashing},
		"a files Pod": {filesPod},
		"another's":   {other},
		"terminating": {terminating(runningPod(srv))},
	} {
		t.Run(name, func(t *testing.T) {
			ag := &recordingAgent{}
			s := statsServer(t, ag, nil, append(objs, srv)...)
			rec := get(t, s, "/v1/namespaces/t/servers/srv/stats")
			var body struct{ Error, Message string }
			_ = json.Unmarshal(rec.Body.Bytes(), &body)
			if rec.Code != http.StatusConflict || body.Error != "not_running" || body.Message == "" {
				t.Errorf("stats: %d %s", rec.Code, rec.Body)
			}
			if len(ag.calls) > 0 {
				t.Errorf("agent calls = %v", ag.calls)
			}
		})
	}
}

func terminating(pod *corev1.Pod) *corev1.Pod {
	pod.DeletionTimestamp, pod.Finalizers = new(metav1.Now()), []string{"test"}
	return pod
}

// stuckAgent answers no status until its request is cancelled.
type stuckAgent struct {
	recordingAgent
	deadline time.Time
}

func (a *stuckAgent) Status(ctx context.Context, _ agent.Endpoint) (agentv1.Status, error) {
	a.deadline, _ = ctx.Deadline()
	<-ctx.Done()
	return agentv1.Status{}, errors.New("dial tcp 10.1.2.3:8080: " + ctx.Err().Error())
}

// An agent that does not answer within 5 seconds is a 500 that names
// nothing of the operator's internals, such as the agent's address.
func TestStatsAgentTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := server("srv")
		ag := &stuckAgent{}
		s := statsServer(t, ag, nil, srv, runningPod(srv))
		start := time.Now()
		rec := get(t, s, "/v1/namespaces/t/servers/srv/stats")
		var e agentv1.Error
		_ = json.Unmarshal(rec.Body.Bytes(), &e)
		if rec.Code != http.StatusInternalServerError || e.Message != internalError {
			t.Errorf("stats: %d %s", rec.Code, rec.Body)
		}
		if want := start.Add(5 * time.Second); !ag.deadline.Equal(want) {
			t.Errorf("agent deadline = %v, want %v", ag.deadline, want)
		}
	})
}

// The user roles grant what the proxy authorizes: the proxy routes come
// with edit and admin (qumine-proxy), and stats, which reveal no more than
// kubectl top, also with view (qumine-view).
func TestUserRoles(t *testing.T) {
	data, err := os.ReadFile("../config/rbac/user-roles.yaml")
	if err != nil {
		t.Fatal(err)
	}
	roles := map[string]rbacv1.ClusterRole{}
	for doc := range strings.SplitSeq(string(data), "\n---\n") {
		var r rbacv1.ClusterRole
		if err := yaml.UnmarshalStrict([]byte(doc), &r); err != nil {
			t.Fatal(err)
		}
		roles[r.Name] = r
	}
	grants := func(role, verb, resource string) bool {
		for _, rule := range roles[role].Rules {
			if slices.Contains(rule.APIGroups, v1alpha1.GroupName) && slices.Contains(rule.Resources, resource) && slices.Contains(rule.Verbs, verb) {
				return true
			}
		}
		return false
	}
	proxied := [][2]string{
		{"create", "minecraftservers/console"}, {"get", "minecraftservers/logs"}, {"get", "minecraftservers/stats"},
		{"get", "minecraftservers/files"}, {"update", "minecraftservers/files"}, {"delete", "minecraftservers/files"},
		{"get", "minecraftbackups/download"},
	}
	for _, p := range proxied {
		if !grants("qumine-proxy", p[0], p[1]) {
			t.Errorf("qumine-proxy does not grant %s %s", p[0], p[1])
		}
		if view := p == [2]string{"get", "minecraftservers/stats"}; grants("qumine-view", p[0], p[1]) != view {
			t.Errorf("qumine-view grants %s %s: %v, want %v", p[0], p[1], !view, view)
		}
	}
	if roles["qumine-view"].Labels["rbac.authorization.k8s.io/aggregate-to-view"] != "true" {
		t.Error("qumine-view must aggregate into view")
	}
}
