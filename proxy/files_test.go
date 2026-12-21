package proxy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	agentv1 "github.com/qumine/operator/api/agent/v1"

	"github.com/qumine/operator/agent"
)

// reviews records every access review and denies the ones listed.
type reviews struct {
	mu     sync.Mutex
	asked  []string
	denied map[string]bool
}

func (a *reviews) Authorize(_ *http.Request, verb, resource, sub string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	review := verb + " " + resource + "/" + sub
	a.asked = append(a.asked, review)
	if a.denied[review] {
		return &httpError{http.StatusForbidden, "denied"}
	}
	return nil
}

// filesAgent answers like the agent's file API: a write or an operation
// with 204, a read with the file, both with the file's version as ETag.
type filesAgent struct {
	mu    sync.Mutex
	calls []string
}

const etag = `"2c26b46b68ffc68ff99b453c1d30413413422d706483bfa0f98a5e886266e7ae"`

func (a *filesAgent) Status(context.Context, agent.Endpoint) (agentv1.Status, error) {
	return agentv1.Status{}, nil
}

func (a *filesAgent) Console(context.Context, agent.Endpoint, string) error { return nil }

func (a *filesAgent) Proxy(_ context.Context, ep agent.Endpoint, method, path string, query url.Values, _ io.Reader) (*http.Response, error) {
	a.mu.Lock()
	a.calls = append(a.calls, method+" "+ep.Address+" "+path+"?"+query.Encode())
	a.mu.Unlock()
	if method == http.MethodGet {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/octet-stream"}, "Etag": {etag}},
			Body: io.NopCloser(strings.NewReader("foo"))}, nil
	}
	return &http.Response{StatusCode: http.StatusNoContent, Header: http.Header{"Etag": {etag}}, Body: http.NoBody}, nil
}

func serveFiles(t *testing.T, denied map[string]bool, funcs interceptor.Funcs, objs ...client.Object) (*httptest.Server, *filesAgent, *reviews) {
	t.Helper()
	c := fake.NewClientBuilder().WithScheme(testScheme()).WithObjects(objs...).WithInterceptorFuncs(funcs).Build()
	ag, rv := &filesAgent{}, &reviews{denied: denied}
	s := &Server{Client: c, APIReader: c, Agents: agent.NewKeyring([]byte("0123456789abcdef0123456789abcdef")), AgentClient: ag, authorizer: rv}
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return ts, ag, rv
}

// File operations are a POST with the operation in the query: creating a
// folder is a write, and a move is a write and a delete, so a role that may
// write but not delete cannot move files away.
func TestFileOperations(t *testing.T) {
	srv := server("srv")
	const base = "/v1/namespaces/t/servers/srv/files/"
	for _, tt := range []struct {
		name, query string
		denied      map[string]bool
		code        int
		reviews     []string
		calls       []string
	}{
		{name: "mkdir", query: "op=mkdir", code: http.StatusNoContent,
			reviews: []string{"update minecraftservers/files"},
			calls:   []string{"POST 10.1.2.3:8080 /v1/files/plugins/new?op=mkdir"}},
		{name: "rename", query: "op=rename&to=plugins%2Fold", code: http.StatusNoContent,
			reviews: []string{"update minecraftservers/files", "delete minecraftservers/files"},
			calls:   []string{"POST 10.1.2.3:8080 /v1/files/plugins/new?op=rename&to=plugins%2Fold"}},
		{name: "rename without delete", query: "op=rename&to=plugins%2Fold", code: http.StatusForbidden,
			denied:  map[string]bool{"delete minecraftservers/files": true},
			reviews: []string{"update minecraftservers/files", "delete minecraftservers/files"}},
		{name: "mkdir without update", query: "op=mkdir", code: http.StatusForbidden,
			denied:  map[string]bool{"update minecraftservers/files": true},
			reviews: []string{"update minecraftservers/files"}},
		{name: "an unknown operation", query: "op=chmod", code: http.StatusBadRequest},
		{name: "no operation", query: "", code: http.StatusBadRequest},
		{name: "two operations", query: "op=mkdir&op=rename", code: http.StatusBadRequest},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ts, ag, rv := serveFiles(t, tt.denied, interceptor.Funcs{}, srv, runningPod(srv))
			resp := do(t, http.MethodPost, ts.URL+base+"plugins/new?"+tt.query, "")
			if resp.StatusCode != tt.code {
				t.Fatalf("POST ?%s: %s, want %d", tt.query, resp.Status, tt.code)
			}
			if resp.StatusCode == http.StatusBadRequest {
				var e agentv1.Error
				if err := json.Unmarshal(resp.Body, &e); err != nil || e.Message == "" {
					t.Errorf("a refused operation must say why: %v %q", err, e.Message)
				}
			}
			if !slices.Equal(rv.asked, tt.reviews) {
				t.Errorf("reviews = %v, want %v", rv.asked, tt.reviews)
			}
			if !slices.Equal(ag.calls, tt.calls) {
				t.Errorf("agent calls = %v, want %v", ag.calls, tt.calls)
			}
		})
	}
}

// An operation on a stopped server runs in a files Pod, as a write does.
func TestFileOperationsOnAStoppedServer(t *testing.T) {
	srv := stoppedServer()
	started := interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
		if pod, ok := obj.(*corev1.Pod); ok {
			pod.Status = corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.1.2.5",
				Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}
		}
		return c.Create(ctx, obj, opts...)
	}}
	ts, ag, _ := serveFiles(t, nil, started, srv, statefulSet(srv, 0))
	if resp := do(t, http.MethodPost, ts.URL+"/v1/namespaces/t/servers/cold/files/config?op=mkdir", ""); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("mkdir on a stopped server: %s", resp.Status)
	}
	if want := []string{"POST 10.1.2.5:8080 /v1/files/config?op=mkdir"}; !slices.Equal(ag.calls, want) {
		t.Errorf("agent calls = %v, want %v", ag.calls, want)
	}
}

// A file's version reaches the client on a read and a write, and the
// conditions of a write reach the agent.
func TestFileVersions(t *testing.T) {
	srv := server("srv")
	ts, ag, _ := serveFiles(t, nil, interceptor.Funcs{}, srv, runningPod(srv))
	const u = "/v1/namespaces/t/servers/srv/files/server.properties"
	if resp := do(t, http.MethodGet, ts.URL+u, ""); resp.StatusCode != http.StatusOK || resp.Header.Get("ETag") != etag {
		t.Errorf("GET: %s, ETag %q, want %q", resp.Status, resp.Header.Get("ETag"), etag)
	}
	ifMatch := strings.Trim(etag, `"`)
	if resp := do(t, http.MethodPut, ts.URL+u+"?ifMatch="+ifMatch, "motd=x"); resp.StatusCode != http.StatusNoContent || resp.Header.Get("ETag") != etag {
		t.Errorf("PUT: %s, ETag %q, want %q", resp.Status, resp.Header.Get("ETag"), etag)
	}
	want := []string{"GET 10.1.2.3:8080 /v1/files/server.properties?", "PUT 10.1.2.3:8080 /v1/files/server.properties?ifMatch=" + ifMatch}
	if !slices.Equal(ag.calls, want) {
		t.Errorf("agent calls = %v, want %v", ag.calls, want)
	}
}
