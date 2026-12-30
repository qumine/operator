package proxy

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	authnv1 "k8s.io/api/authentication/v1"
	authzv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	agentv1 "github.com/qumine/operator/api/agent/v1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/agent"
	"github.com/qumine/operator/optest"
	servers "github.com/qumine/operator/server"
	"github.com/qumine/operator/workload"
)

// reviews is a client that accepts any bearer token, records the access
// reviews and allows all but the denied ones, listed as "verb resource".
type reviews struct {
	client.Client
	asked  []string
	denied map[string]bool
}

func (c *reviews) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	switch r := obj.(type) {
	case *authnv1.TokenReview:
		r.Status.Authenticated = true
	case *authzv1.SubjectAccessReview:
		a := r.Spec.ResourceAttributes
		review := a.Verb + " " + a.Resource + "/" + a.Subresource
		c.asked = append(c.asked, review)
		r.Status.Allowed = !c.denied[review]
	default:
		return c.Client.Create(ctx, obj, opts...)
	}
	return nil
}

type recordingAgent struct {
	calls []string
	// status is what Status answers.
	status agentv1.Status
}

func (a *recordingAgent) Status(_ context.Context, ep agent.Endpoint) (agentv1.Status, error) {
	a.calls = append(a.calls, "status "+ep.Address)
	return a.status, nil
}

func (a *recordingAgent) Console(_ context.Context, ep agent.Endpoint, cmd string) error {
	a.calls = append(a.calls, "console "+ep.Address+" "+cmd)
	return nil
}

func (a *recordingAgent) Proxy(_ context.Context, ep agent.Endpoint, method, path string, _ url.Values, _ io.Reader) (*http.Response, error) {
	a.calls = append(a.calls, method+" "+ep.Address+" "+path)
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/plain"}, "X-Content-Type-Options": {"nosniff"}},
		Body: io.NopCloser(strings.NewReader("ok"))}, nil
}

type presigner struct{}

func (presigner) PresignGet(_ context.Context, key string, _ time.Duration) (string, error) {
	return "https://s3.example.com/" + key, nil
}

func setup(t *testing.T, objs ...client.Object) (*httptest.Server, *recordingAgent) {
	t.Helper()
	ts, ag, _ := setupWith(t, interceptor.Funcs{}, objs...)
	return ts, ag
}

func setupWith(t *testing.T, funcs interceptor.Funcs, objs ...client.Object) (*httptest.Server, *recordingAgent, client.Client) {
	t.Helper()
	for _, o := range objs {
		if srv, ok := o.(*v1alpha1.MinecraftServer); ok {
			objs = append(objs, servers.FilesNetworkPolicy(srv, optest.Network))
		}
	}
	c := fake.NewClientBuilder().WithScheme(optest.Scheme).WithObjects(objs...).WithInterceptorFuncs(funcs).Build()
	ts, ag := serve(t, c, c)
	return ts, ag, c
}

// serve runs the proxy on cache, the manager's cached client, and live,
// the API server.
func serve(t *testing.T, cache client.Client, live client.Reader) (*httptest.Server, *recordingAgent) {
	t.Helper()
	ag := &recordingAgent{}
	s := &Server{Client: &reviews{Client: cache}, APIReader: live, Agents: optest.Keyring, AgentClient: ag,
		Stores: func(context.Context, *v1alpha1.MinecraftBackupLocation) (Presigner, error) { return presigner{}, nil }}
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return ts, ag
}

func server(name string) *v1alpha1.MinecraftServer {
	return &v1alpha1.MinecraftServer{Name: name, Namespace: "t", UID: "8f2b9a1e-4c3d-4e5f-9a6b-7c8d9e0f1a2b"}
}

func runningPod(srv *v1alpha1.MinecraftServer) *corev1.Pod {
	return &corev1.Pod{
		Name: workload.PodName(srv), Namespace: srv.Namespace, Labels: map[string]string{v1alpha1.LabelServerUID: string(srv.UID)},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.1.2.3",
			ContainerStatuses: []corev1.ContainerStatus{{Name: "server", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}},
	}
}

// Test requests return a buffered response. The body limit tests also
// need the partial bytes when the proxy ends a stream early.
type testResponse struct {
	Status        string
	StatusCode    int
	Header        http.Header
	ContentLength int64
	Body          []byte
}

func readResponse(resp *http.Response) (testResponse, error) {
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	return testResponse{Status: resp.Status, StatusCode: resp.StatusCode, Header: resp.Header, ContentLength: resp.ContentLength, Body: body}, err
}

func do(t *testing.T, method, u, body string) testResponse {
	t.Helper()
	// Well short of the 90 seconds the proxy waits for a files Pod, which a
	// broken guard would start and which never gets ready here.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, u, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer t")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	result, err := readResponse(resp)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestConsoleAndFiles(t *testing.T) {
	srv := server("srv")
	ts, ag := setup(t, srv, runningPod(srv))
	// Commands are limited to 1024 characters, including four-byte runes.
	cmd := "say " + strings.Repeat("🟩", 1020)
	body, err := json.Marshal(agentv1.ConsoleRequest{Command: cmd})
	if err != nil {
		t.Fatal(err)
	}
	if resp := do(t, http.MethodPost, ts.URL+"/v1/namespaces/t/servers/srv/console", string(body)); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("console: %s", resp.Status)
	}
	// A browser must not sniff a type into the server's files, which
	// plugins and players write.
	if resp := do(t, http.MethodGet, ts.URL+"/v1/namespaces/t/servers/srv/files/plugins/x.yml", ""); resp.StatusCode != http.StatusOK ||
		resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("files: %s, X-Content-Type-Options %q", resp.Status, resp.Header.Get("X-Content-Type-Options"))
	}
	want := []string{"console 10.1.2.3:8080 " + cmd, "GET 10.1.2.3:8080 /v1/files/plugins/x.yml"}
	if strings.Join(ag.calls, "|") != strings.Join(want, "|") {
		t.Errorf("agent calls = %v, want %v", ag.calls, want)
	}
}

// agentAt sends console commands to addr, a test agent, with the real
// client.
type agentAt struct {
	*agent.Client
	addr string
}

func (a agentAt) Console(ctx context.Context, ep agent.Endpoint, cmd string) error {
	ep.Address = a.addr
	return a.Client.Console(ctx, ep, cmd)
}

func (a agentAt) Proxy(ctx context.Context, ep agent.Endpoint, method, path string, query url.Values, body io.Reader) (*http.Response, error) {
	ep.Address = a.addr
	return a.Client.Proxy(ctx, ep, method, path, query, body)
}

// The agent refuses an invalid request, one its server process cannot
// take, and an upload its volume has no room for; the proxy passes the
// refusal on instead of failing itself. Any other failure is a 500 that
// tells the client nothing of the operator's internals, such as the
// agent's address and answer.
func TestAgentRefusals(t *testing.T) {
	tests := []struct {
		agent, status int
		message       string
		uploadOnly    bool // only an upload is refused so
	}{
		{http.StatusBadRequest, http.StatusBadRequest, "refused", false},
		{http.StatusConflict, http.StatusConflict, "refused", false},
		// A full volume or quota.
		{http.StatusRequestEntityTooLarge, http.StatusRequestEntityTooLarge, "refused", true},
		// The agent's own 500, or a mesh's 502 to 504 in front of it.
		{http.StatusBadGateway, http.StatusInternalServerError, internalError, false},
	}
	for _, tt := range tests {
		t.Run(http.StatusText(tt.agent), func(t *testing.T) {
			ag := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.agent)
				_ = json.NewEncoder(w).Encode(agentv1.Error{Message: "refused"})
			}))
			t.Cleanup(ag.Close)
			srv := server("srv")
			c := fake.NewClientBuilder().WithScheme(optest.Scheme).WithObjects(srv, runningPod(srv)).Build()
			s := &Server{Client: &reviews{Client: c}, APIReader: c, Agents: optest.Keyring,
				AgentClient: agentAt{agent.NewClient(), strings.TrimPrefix(ag.URL, "http://")}}
			ts := httptest.NewServer(s.Handler())
			t.Cleanup(ts.Close)
			reqs := [][3]string{{"POST", "console", `{"command":"say hi"}`}, {"GET", "files/world/level.dat", ""}}
			if tt.uploadOnly {
				reqs = [][3]string{{"PUT", "files/world/level.dat", "level"}}
			}
			for _, req := range reqs {
				resp := do(t, req[0], ts.URL+"/v1/namespaces/t/servers/srv/"+req[1], req[2])
				var e agentv1.Error
				_ = json.Unmarshal(resp.Body, &e)
				if resp.StatusCode != tt.status || e.Message != tt.message {
					t.Errorf("%s %s: status %s, message %q; want %d and %q", req[0], req[1], resp.Status, e.Message, tt.status, tt.message)
				}
			}
		})
	}
}

// A client that follows the logs of a quiet server gets its answer at once,
// not with the server's next line: until then it could not tell the stream
// from a proxy that hangs, and would give up.
func TestQuietLogsAnswerAtOnce(t *testing.T) {
	line := make(chan string, 1)
	ag := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		_ = rc.Flush()
		select {
		case l := <-line:
			_, _ = io.WriteString(w, l)
			_ = rc.Flush()
			<-r.Context().Done()
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(ag.Close)
	srv := server("srv")
	c := fake.NewClientBuilder().WithScheme(optest.Scheme).WithObjects(srv, runningPod(srv)).Build()
	s := &Server{Client: &reviews{Client: c}, APIReader: c, Agents: optest.Keyring,
		AgentClient: agentAt{agent.NewClient(), strings.TrimPrefix(ag.URL, "http://")}}
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/v1/namespaces/t/servers/srv/logs?follow=true&tail=0", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer t")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("no answer while the server prints nothing: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("logs: %s", resp.Status)
	}
	const want = "[Server thread/INFO]: Done\n"
	line <- want
	got := make([]byte, len(want))
	if _, err := io.ReadFull(resp.Body, got); err != nil || string(got) != want {
		t.Fatalf("the next line: %q, %v", got, err)
	}
}

// The proxy reviews the bearer token, then asks the API server whether its
// user may act on the request's subresource, before anything reaches an
// agent.
func TestAuthorization(t *testing.T) {
	srv := server("srv")
	tests := []struct {
		name          string
		token         string
		authenticated bool
		allowed       bool
		status        int
	}{
		{name: "no bearer token", status: http.StatusUnauthorized},
		{name: "a token the API server rejects", token: "stolen", status: http.StatusUnauthorized},
		{name: "a user without access", token: "t", authenticated: true, status: http.StatusForbidden},
		{name: "a user with access", token: "t", authenticated: true, allowed: true, status: http.StatusNoContent},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var reviewed []string
			var sar authzv1.SubjectAccessReviewSpec
			c := fake.NewClientBuilder().WithScheme(optest.Scheme).WithObjects(srv, runningPod(srv)).WithInterceptorFuncs(interceptor.Funcs{
				Create: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
					switch r := obj.(type) {
					case *authnv1.TokenReview:
						reviewed = append(reviewed, "token "+r.Spec.Token)
						r.Status.Authenticated = tt.authenticated
						r.Status.User = authnv1.UserInfo{Username: "alice", UID: "a1", Groups: []string{"players"},
							Extra: map[string]authnv1.ExtraValue{"scope": {"games"}}}
					case *authzv1.SubjectAccessReview:
						reviewed = append(reviewed, "access")
						sar, r.Status.Allowed = r.Spec, tt.allowed
					}
					return nil
				},
			}).Build()
			ag := &recordingAgent{}
			s := &Server{Client: c, APIReader: c, Agents: optest.Keyring, AgentClient: ag}
			ts := httptest.NewServer(s.Handler())
			defer ts.Close()
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+"/v1/namespaces/t/servers/srv/console", strings.NewReader(`{"command":"op alice"}`))
			if err != nil {
				t.Fatal(err)
			}
			if tt.token != "" {
				req.Header.Set("Authorization", "Bearer "+tt.token)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != tt.status {
				t.Fatalf("status = %s, want %d (reviews %v)", resp.Status, tt.status, reviewed)
			}
			if forwarded := len(ag.calls) > 0; forwarded != tt.allowed {
				t.Errorf("forwarded to the agent: %v", ag.calls)
			}
			if tt.authenticated {
				want := authzv1.SubjectAccessReviewSpec{User: "alice", UID: "a1", Groups: []string{"players"},
					Extra: map[string]authzv1.ExtraValue{"scope": {"games"}},
					ResourceAttributes: &authzv1.ResourceAttributes{Namespace: "t", Name: "srv", Verb: "create",
						Group: v1alpha1.GroupName, Resource: "minecraftservers", Subresource: "console"}}
				if !reflect.DeepEqual(sar, want) {
					t.Errorf("SubjectAccessReview = %+v, want %+v", sar, want)
				}
			} else if slices.Contains(reviewed, "access") {
				t.Error("an unauthenticated request must not reach the access review")
			}
		})
	}
}

// Every route needs its verbs on its subresource, a rename both of them. A
// denial comes before any lookup, so it does not tell whether the server or
// backup exists, and nothing reaches an agent, a port or an object store.
func TestDeniedRequests(t *testing.T) {
	port := listen(t, func(http.ResponseWriter, *http.Request) {})
	srv := webServer(mapPort(port.port))
	existing := []client.Object{srv, localPod(srv), completedBackup(), &v1alpha1.MinecraftBackupLocation{Name: "default"}}
	for _, tt := range []struct{ method, path, denied string }{
		{http.MethodPost, "servers/srv/console", "create minecraftservers/console"},
		{http.MethodGet, "servers/srv/logs", "get minecraftservers/logs"},
		{http.MethodGet, "servers/srv/stats", "get minecraftservers/stats"},
		{http.MethodGet, "servers/srv/files/world", "get minecraftservers/files"},
		{http.MethodHead, "servers/srv/files/world?op=mkdir", "get minecraftservers/files"},
		{http.MethodPut, "servers/srv/files/world", "update minecraftservers/files"},
		{http.MethodDelete, "servers/srv/files/world", "delete minecraftservers/files"},
		{http.MethodPost, "servers/srv/files/world?op=mkdir", "update minecraftservers/files"},
		{http.MethodPost, "servers/srv/files/world?op=rename&to=old", "update minecraftservers/files"},
		{http.MethodPost, "servers/srv/files/world?op=rename&to=old", "delete minecraftservers/files"},
		{http.MethodGet, "servers/srv/http/map/", "get minecraftservers/http"},
		{http.MethodGet, "backups/b1/download", "get minecraftbackups/download"},
	} {
		t.Run(tt.method+" "+tt.path+" without "+tt.denied, func(t *testing.T) {
			for _, objs := range [][]client.Object{existing, nil} {
				ag := &recordingAgent{}
				s := statsServer(t, ag, map[string]bool{tt.denied: true}, objs...)
				s.Stores = func(context.Context, *v1alpha1.MinecraftBackupLocation) (Presigner, error) {
					t.Error("a denied request opened the object store")
					return presigner{}, nil
				}
				req := httptest.NewRequestWithContext(t.Context(), tt.method, "/v1/namespaces/t/"+tt.path, strings.NewReader(`{"command":"stop"}`))
				req.Header.Set("Authorization", "Bearer t")
				rec := httptest.NewRecorder()
				s.Handler().ServeHTTP(rec, req)
				if rec.Code != http.StatusForbidden || len(ag.calls) != 0 {
					t.Errorf("with %d objects: %d %s, agent calls %v; want 403 and none", len(objs), rec.Code, rec.Body, ag.calls)
				}
			}
		})
	}
	if n := len(port.requests()); n > 0 {
		t.Errorf("the server's port saw %d denied requests", n)
	}
}

func stoppedServer() *v1alpha1.MinecraftServer {
	srv := server("cold")
	srv.Status.Runtime = &v1alpha1.RuntimeStatus{Image: "ghcr.io/qumine/runtime@sha256:abc"}
	return srv
}

func statefulSet(srv *v1alpha1.MinecraftServer, replicas int32) *appsv1.StatefulSet {
	return &appsv1.StatefulSet{Name: srv.Name, Namespace: srv.Namespace, Labels: map[string]string{v1alpha1.LabelServerUID: string(srv.UID)},
		Spec: appsv1.StatefulSetSpec{Replicas: &replicas}}
}

// Files are served by the server's agent or, on a stopped server, by a
// files Pod on its active volume. Never by an agent whose container is not
// running, or by a Pod next to a starting server, a restore, a backup Job
// or a deleted server's final backup, or on a volume the server no longer
// uses, also before the cache shows them.
func TestFilesNeedTheServersVolume(t *testing.T) {
	srv := stoppedServer()
	starting := runningPod(srv)
	starting.Status.Phase = corev1.PodPending
	// The Pod stays Running while its container restarts.
	crashing := runningPod(srv)
	crashing.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "server", RestartCount: 3,
		State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}}}
	deleted := stoppedServer()
	deleted.DeletionTimestamp, deleted.Finalizers = new(metav1.Now()), []string{"qumine.io/server"}
	restore := &v1alpha1.MinecraftRestore{Name: "rollback", Namespace: "t",
		Spec:   v1alpha1.MinecraftRestoreSpec{ServerName: "cold", ServerUID: v1alpha1.UID(srv.UID)},
		Status: v1alpha1.MinecraftRestoreStatus{Phase: v1alpha1.OperationRunning}}
	capture := &v1alpha1.MinecraftBackup{Name: "nightly", Namespace: "t",
		Spec:   v1alpha1.MinecraftBackupSpec{ServerName: "cold", ServerUID: v1alpha1.UID(srv.UID)},
		Status: v1alpha1.MinecraftBackupStatus{Phase: v1alpha1.OperationRunning, CapturedBy: v1alpha1.BackupCapturedByOperator}}
	restored := statefulSet(srv, 0)
	restored.Annotations = map[string]string{workload.AnnotationVolume: "cold-data-aaaa"}
	stale := workload.FilesPod(srv, "cold-data", &corev1.PodSpec{})
	stale.Status = corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.1.2.4",
		Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}
	stopped := []client.Object{stoppedServer(), statefulSet(srv, 0)}
	next := stoppedServer()
	next.UID = "9a3c0b2f-5d4e-4f60-8b7c-8d9e0f1a2b3c"
	nextRestore := restore.DeepCopy()
	nextRestore.Spec.ServerUID = v1alpha1.UID(next.UID)
	tests := []struct {
		name   string
		objs   []client.Object
		cached []client.Object // what the cache shows, when it lags behind objs
		want   int
	}{
		{"the server Pod is starting", []client.Object{srv, statefulSet(srv, 1), starting}, nil, http.StatusConflict},
		{"the server container is restarting", []client.Object{srv, statefulSet(srv, 1), crashing}, nil, http.StatusConflict},
		{"a backup Job reads the volume", []client.Object{stoppedServer(), statefulSet(srv, 0), capture}, nil, http.StatusConflict},
		{"the files Pod is on a replaced volume", []client.Object{stoppedServer(), restored, stale}, nil, http.StatusServiceUnavailable},
		{"a start the cache does not show", []client.Object{stoppedServer(), statefulSet(srv, 1)}, stopped, http.StatusConflict},
		{"a restore the cache does not show", []client.Object{stoppedServer(), statefulSet(srv, 0), restore}, stopped, http.StatusConflict},
		{"a deletion the cache does not show", []client.Object{deleted, statefulSet(srv, 0)}, stopped, http.StatusConflict},
		{"a replacement the cache does not show", []client.Object{next, statefulSet(next, 0), nextRestore}, stopped, http.StatusConflict},
		{"a deleted namesake's StatefulSet", []client.Object{next, statefulSet(srv, 0)}, nil, http.StatusConflict},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			live := fake.NewClientBuilder().WithScheme(optest.Scheme).WithObjects(tt.objs...).Build()
			cache := live
			if tt.cached != nil {
				cache = fake.NewClientBuilder().WithScheme(optest.Scheme).WithObjects(tt.cached...).Build()
			}
			ts, ag := serve(t, cache, live)
			resp := do(t, http.MethodGet, ts.URL+"/v1/namespaces/t/servers/cold/files/world", "")
			if resp.StatusCode != tt.want || len(ag.calls) != 0 {
				t.Errorf("status %s, agent calls %v; want %d and none", resp.Status, ag.calls, tt.want)
			}
			if err := cache.Get(t.Context(), client.ObjectKey{Namespace: "t", Name: workload.FilesPodName(srv)}, &corev1.Pod{}); tt.want == http.StatusConflict && !apierrors.IsNotFound(err) {
				t.Errorf("a refused request started a files Pod: %v", err)
			}
		})
	}
}

func TestReadyFilesPodStillChecksLiveRestore(t *testing.T) {
	srv := stoppedServer()
	sts := statefulSet(srv, 0)
	claim := workload.PVCName(srv)
	sts.Annotations = map[string]string{workload.AnnotationVolume: claim}
	files := workload.FilesPod(srv, claim, &sts.Spec.Template.Spec)
	files.Status = corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.1.2.5",
		Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}
	rs := &v1alpha1.MinecraftRestore{Namespace: srv.Namespace, Name: "restore",
		Spec:   v1alpha1.MinecraftRestoreSpec{ServerUID: v1alpha1.UID(srv.UID), ServerName: v1alpha1.ServerName(srv.Name)},
		Status: v1alpha1.MinecraftRestoreStatus{Phase: v1alpha1.OperationRunning}}
	cache := fake.NewClientBuilder().WithScheme(optest.Scheme).WithObjects(srv, sts, files).Build()
	live := fake.NewClientBuilder().WithScheme(optest.Scheme).WithObjects(srv, sts, files, rs).Build()
	ts, ag := serve(t, cache, live)
	resp := do(t, http.MethodGet, ts.URL+"/v1/namespaces/t/servers/cold/files/world", "")
	if resp.StatusCode != http.StatusConflict || len(ag.calls) != 0 {
		t.Fatalf("status %s, agent calls %v", resp.Status, ag.calls)
	}
}

// A files Pod runs in the server's sandbox, and requests only reach the
// server's own files Pod on its active volume, also when a stale one turns
// up while the new one starts.
func TestFilesPodStart(t *testing.T) {
	srv := stoppedServer()
	sts := statefulSet(srv, 0)
	sts.Spec.Template.Spec = corev1.PodSpec{
		RuntimeClassName: new("gvisor"), ImagePullSecrets: []corev1.LocalObjectReference{{Name: "qumine-pull-private"}},
		NodeSelector: map[string]string{"pool": "game"},
		Tolerations:  []corev1.Toleration{{Key: "game", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule}},
		Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
			NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: []corev1.NodeSelectorRequirement{
				{Key: "topology.kubernetes.io/zone", Operator: corev1.NodeSelectorOpIn, Values: []string{"a"}}}}}}}},
	}
	// kubelet's part: a files Pod is ready as soon as it exists.
	ready := func(pod *corev1.Pod, ip string) {
		pod.Status = corev1.PodStatus{Phase: corev1.PodRunning, PodIP: ip,
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}
	}
	started := interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
		if pod, ok := obj.(*corev1.Pod); ok {
			ready(pod, "10.1.2.5")
		}
		return c.Create(ctx, obj, opts...)
	}}

	t.Run("in the server's sandbox", func(t *testing.T) {
		ts, ag, c := setupWith(t, started, srv, sts)
		if resp := do(t, http.MethodGet, ts.URL+"/v1/namespaces/t/servers/cold/files/world", ""); resp.StatusCode != http.StatusOK {
			t.Fatalf("files: %s", resp.Status)
		}
		if want := []string{"GET 10.1.2.5:8080 /v1/files/world"}; !slices.Equal(ag.calls, want) {
			t.Errorf("agent calls = %v, want %v", ag.calls, want)
		}
		var pod corev1.Pod
		if err := c.Get(t.Context(), client.ObjectKey{Namespace: "t", Name: "cold-files"}, &pod); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(pod.Spec.RuntimeClassName, sts.Spec.Template.Spec.RuntimeClassName) ||
			!reflect.DeepEqual(pod.Spec.ImagePullSecrets, sts.Spec.Template.Spec.ImagePullSecrets) {
			t.Errorf("the files Pod runs with RuntimeClass %v and pull secrets %v, not the server's", pod.Spec.RuntimeClassName, pod.Spec.ImagePullSecrets)
		}
		// A volume bound to the server's node or zone is only reachable there.
		if !reflect.DeepEqual(pod.Spec.NodeSelector, sts.Spec.Template.Spec.NodeSelector) ||
			!reflect.DeepEqual(pod.Spec.Tolerations, sts.Spec.Template.Spec.Tolerations) ||
			!reflect.DeepEqual(pod.Spec.Affinity, sts.Spec.Template.Spec.Affinity) {
			t.Errorf("the files Pod is placed by %v, %v, %v, not like the server", pod.Spec.NodeSelector, pod.Spec.Tolerations, pod.Spec.Affinity)
		}
	})

	t.Run("not before its NetworkPolicy", func(t *testing.T) {
		others := servers.FilesNetworkPolicy(srv, optest.Network)
		others.Name, others.Spec.PodSelector.MatchLabels = "cold-files", map[string]string{v1alpha1.LabelServerUID: "another"}
		c := fake.NewClientBuilder().WithScheme(optest.Scheme).WithObjects(srv, sts, others).WithInterceptorFuncs(started).Build()
		ts, _ := serve(t, c, c)
		files := ts.URL + "/v1/namespaces/t/servers/cold/files/world"
		if resp := do(t, http.MethodGet, files, ""); resp.StatusCode != http.StatusServiceUnavailable {
			t.Errorf("files without a policy: %s", resp.Status)
		}
		if err := c.Get(t.Context(), client.ObjectKey{Namespace: "t", Name: "cold-files"}, &corev1.Pod{}); !apierrors.IsNotFound(err) {
			t.Errorf("the files Pod started without a policy: %v", err)
		}
		if err := c.Create(t.Context(), servers.FilesNetworkPolicy(srv, optest.Network)); err != nil {
			t.Fatal(err)
		}
		if resp := do(t, http.MethodGet, files, ""); resp.StatusCode != http.StatusOK {
			t.Errorf("files with a policy: %s", resp.Status)
		}
	})

	t.Run("a stale files Pod is never used", func(t *testing.T) {
		stale := workload.FilesPod(srv, "cold-data-aaaa", &corev1.PodSpec{})
		ready(stale, "10.1.2.4")
		// The first read misses it, as when it appears right after that read.
		var missed bool
		funcs := started
		funcs.Get = func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.Pod); ok && key.Name == "cold-files" && !missed {
				missed = true
				return apierrors.NewNotFound(corev1.Resource("pods"), key.Name)
			}
			return c.Get(ctx, key, obj, opts...)
		}
		ts, ag, _ := setupWith(t, funcs, srv, sts, stale)
		if resp := do(t, http.MethodGet, ts.URL+"/v1/namespaces/t/servers/cold/files/world", ""); resp.StatusCode != http.StatusServiceUnavailable || len(ag.calls) != 0 {
			t.Errorf("status %s, agent calls %v; want 503 and none", resp.Status, ag.calls)
		}
	})

	t.Run("a start while the files Pod starts", func(t *testing.T) {
		funcs := started
		funcs.Create = func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if err := started.Create(ctx, c, obj, opts...); err != nil {
				return err
			}
			// The server controller starts the server meanwhile.
			sts := &appsv1.StatefulSet{}
			if err := c.Get(ctx, client.ObjectKey{Namespace: "t", Name: "cold"}, sts); err != nil {
				return err
			}
			sts.Spec.Replicas = new(int32(1))
			return c.Update(ctx, sts)
		}
		ts, ag, _ := setupWith(t, funcs, srv, sts)
		if resp := do(t, http.MethodPut, ts.URL+"/v1/namespaces/t/servers/cold/files/server.properties", "motd=x"); resp.StatusCode != http.StatusConflict || len(ag.calls) != 0 {
			t.Errorf("status %s, agent calls %v; want 409 and none", resp.Status, ag.calls)
		}
	})

	// A server deleted, or replaced under its name, while its files Pod
	// starts gets no more writes: its volume is about to be backed up and
	// deleted.
	for name, replace := range map[string]bool{"a deletion while the files Pod starts": false, "a replacement while the files Pod starts": true} {
		t.Run(name, func(t *testing.T) {
			held := srv.DeepCopy()
			held.Finalizers = []string{"qumine.io/server"}
			funcs := started
			funcs.Create = func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if err := started.Create(ctx, c, obj, opts...); err != nil {
					return err
				}
				cur := &v1alpha1.MinecraftServer{}
				if err := c.Get(ctx, client.ObjectKey{Namespace: "t", Name: "cold"}, cur); err != nil {
					return err
				}
				if replace {
					cur.Finalizers = nil
					if err := c.Update(ctx, cur); err != nil {
						return err
					}
				}
				if err := c.Delete(ctx, cur); err != nil || !replace {
					return err
				}
				next := stoppedServer()
				next.UID = "9a3c0b2f-5d4e-4f60-8b7c-8d9e0f1a2b3c"
				return started.Create(ctx, c, next)
			}
			ts, ag, _ := setupWith(t, funcs, held, sts)
			if resp := do(t, http.MethodPut, ts.URL+"/v1/namespaces/t/servers/cold/files/server.properties", "motd=x"); resp.StatusCode != http.StatusConflict || len(ag.calls) != 0 {
				t.Errorf("status %s, agent calls %v; want 409 and none", resp.Status, ag.calls)
			}
		})
	}

	// The namespace's quota, LimitRange or Pod Security refusing the files
	// Pod is the tenant's to fix, so the tenant sees the API server's reason.
	// The operator's own missing RBAC is not.
	rbac := apierrors.NewForbidden(corev1.Resource("pods"), "",
		errors.New(`User "system:serviceaccount:qumine-system:qumine-operator" cannot create resource "pods" in API group "" in the namespace "t"`))
	for name, tt := range map[string]struct {
		err  error
		code int
		msg  string
	}{
		"a quota refuses the files Pod": {apierrors.NewForbidden(corev1.Resource("pods"), "cold-files",
			errors.New("exceeded quota: compute, requested: limits.cpu=2, used: limits.cpu=4, limited: limits.cpu=4")), http.StatusConflict, ""},
		"a LimitRange refuses the files Pod": {apierrors.NewInvalid(corev1.SchemeGroupVersion.WithKind("Pod").GroupKind(), "cold-files",
			field.ErrorList{field.Invalid(field.NewPath("spec", "containers").Index(0).Child("resources", "requests"), "2", "must be less than or equal to cpu limit of 1")}),
			http.StatusConflict, ""},
		"the operator may not create Pods": {rbac, http.StatusInternalServerError, internalError},
	} {
		t.Run(name, func(t *testing.T) {
			ts, ag, _ := setupWith(t, interceptor.Funcs{Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
				return tt.err
			}}, srv, sts)
			resp := do(t, http.MethodGet, ts.URL+"/v1/namespaces/t/servers/cold/files/world", "")
			var e agentv1.Error
			_ = json.Unmarshal(resp.Body, &e)
			if want := cmp.Or(tt.msg, "starting the files Pod: "+tt.err.Error()); resp.StatusCode != tt.code || e.Message != want || len(ag.calls) != 0 {
				t.Errorf("status %s, message %q, agent calls %v; want %d, %q and none", resp.Status, e.Message, ag.calls, tt.code, want)
			}
		})
	}
}

// pipeListener hands http.Server the server end of a net.Pipe, whose
// deadlines follow synctest's clock.
type pipeListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error   { l.once.Do(func() { close(l.closed) }); return nil }
func (l *pipeListener) Addr() net.Addr { return &net.TCPAddr{} }

// serveOnPipe serves s as cmd/operator does and returns the client's connection.
func serveOnPipe(t *testing.T, s *Server) net.Conn {
	srvConn, cliConn := net.Pipe()
	l := &pipeListener{conns: make(chan net.Conn, 1), closed: make(chan struct{})}
	l.conns <- srvConn
	hs := &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = hs.Serve(l) }()
	t.Cleanup(func() { _ = hs.Close(); _ = cliConn.Close() })
	return cliConn
}

// streamingAgent reads an upload whole, hands over the request's context
// and answers with body.
type streamingAgent struct {
	ctxs   chan context.Context
	upload []byte
	body   io.ReadCloser
}

func (a *streamingAgent) Console(context.Context, agent.Endpoint, string) error { return nil }

func (a *streamingAgent) Status(context.Context, agent.Endpoint) (agentv1.Status, error) {
	return agentv1.Status{}, nil
}

func (a *streamingAgent) Proxy(ctx context.Context, _ agent.Endpoint, _, _ string, _ url.Values, body io.Reader) (*http.Response, error) {
	a.ctxs <- ctx
	if body != nil {
		var err error
		if a.upload, err = io.ReadAll(body); err != nil {
			return nil, err
		}
	}
	return &http.Response{StatusCode: http.StatusOK, Body: a.body}, nil
}

// A request body must arrive within 30 seconds, so a client without a
// token cannot hold a connection by trickling one. An authorized upload
// and a log stream take as long as they need.
func TestRequestBodyDeadline(t *testing.T) {
	srv := server("srv")
	t.Run("a trickled body without a token", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			c := fake.NewClientBuilder().WithScheme(optest.Scheme).Build()
			conn := serveOnPipe(t, &Server{Client: c, APIReader: c, Agents: optest.Keyring, AgentClient: &recordingAgent{}})
			_, _ = io.WriteString(conn, "POST /v1/namespaces/t/servers/srv/console HTTP/1.1\r\nHost: proxy\r\nContent-Length: 100000\r\n\r\n{")
			r := bufio.NewReader(conn)
			resp, err := http.ReadResponse(r, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusUnauthorized {
				t.Errorf("response %s, want 401", resp.Status)
			}
			// The server closes a connection whose body it could not read.
			_, _ = io.Copy(io.Discard, r)
		})
	})
	t.Run("a slow authorized upload", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			c := fake.NewClientBuilder().WithScheme(optest.Scheme).WithObjects(srv, runningPod(srv)).Build()
			ag := &streamingAgent{ctxs: make(chan context.Context, 1), body: http.NoBody}
			conn := serveOnPipe(t, &Server{Client: &reviews{Client: c}, APIReader: c, Agents: optest.Keyring, AgentClient: ag})
			upload := strings.Repeat("x", 1000)
			_, _ = io.WriteString(conn, "PUT /v1/namespaces/t/servers/srv/files/world.zip HTTP/1.1\r\nHost: proxy\r\nAuthorization: Bearer t\r\nContent-Length: 1000\r\n\r\n"+upload[:500])
			time.Sleep(time.Minute)
			_, _ = io.WriteString(conn, upload[500:])
			resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK || string(ag.upload) != upload {
				t.Errorf("response %s, %d bytes uploaded; want 200 and all %d", resp.Status, len(ag.upload), len(upload))
			}
		})
	})
	t.Run("a long log stream", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			c := fake.NewClientBuilder().WithScheme(optest.Scheme).WithObjects(srv, runningPod(srv)).Build()
			logs, w := io.Pipe()
			ag := &streamingAgent{ctxs: make(chan context.Context, 1), body: logs}
			conn := serveOnPipe(t, &Server{Client: &reviews{Client: c}, APIReader: c, Agents: optest.Keyring, AgentClient: ag})
			_, _ = io.WriteString(conn, "GET /v1/namespaces/t/servers/srv/logs HTTP/1.1\r\nHost: proxy\r\nAuthorization: Bearer t\r\n\r\n")
			ctx := <-ag.ctxs
			time.Sleep(time.Minute)
			if err := ctx.Err(); err != nil {
				t.Errorf("the log stream ended after a minute: %v", err)
			}
			_ = w.Close()
		})
	})
}

func completedBackup() *v1alpha1.MinecraftBackup {
	return &v1alpha1.MinecraftBackup{Name: "b1", Namespace: "t",
		Status: v1alpha1.MinecraftBackupStatus{Phase: v1alpha1.OperationCompleted, LocationName: "default",
			ObjectStore: &v1alpha1.BackupObjectStatus{Key: "t/s/b"}}}
}

func TestDownload(t *testing.T) {
	pending := &v1alpha1.MinecraftBackup{Name: "b2", Namespace: "t"}
	loc := &v1alpha1.MinecraftBackupLocation{Name: "default"}
	ts, _ := setup(t, completedBackup(), pending, loc)
	resp := do(t, http.MethodGet, ts.URL+"/v1/namespaces/t/backups/b1/download", "")
	var out downloadResponse
	if err := json.Unmarshal(resp.Body, &out); err != nil || out.URL != "https://s3.example.com/t/s/b" {
		t.Fatalf("download = %+v, %v (%s)", out, err, resp.Status)
	}
	if resp := do(t, http.MethodGet, ts.URL+"/v1/namespaces/t/backups/b2/download", ""); resp.StatusCode != http.StatusConflict {
		t.Errorf("an incomplete backup cannot be downloaded: %s", resp.Status)
	}
}
