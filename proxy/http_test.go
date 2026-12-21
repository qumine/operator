package proxy

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	agentv1 "github.com/qumine/operator/api/agent/v1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/workload"
)

// portBackend is a server's HTTP port: it records the requests that reach
// it.
type portBackend struct {
	port int32
	mu   sync.Mutex
	reqs []*http.Request
}

func (b *portBackend) requests() []*http.Request {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.reqs)
}

// listen starts h on 127.0.0.1, where localPod says the server runs.
func listen(t *testing.T, h http.HandlerFunc) *portBackend {
	t.Helper()
	b := &portBackend{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.mu.Lock()
		b.reqs = append(b.reqs, r)
		b.mu.Unlock()
		h(w, r)
	}))
	t.Cleanup(ts.Close)
	b.port = int32(ts.Listener.Addr().(*net.TCPAddr).Port)
	return b
}

func localPod(srv *v1alpha1.MinecraftServer) *corev1.Pod {
	pod := runningPod(srv)
	pod.Status.PodIP = "127.0.0.1"
	return pod
}

func webServer(ports ...v1alpha1.ServerPort) *v1alpha1.MinecraftServer {
	srv := server("srv")
	srv.Spec.Ports = ports
	return srv
}

func mapPort(port int32) v1alpha1.ServerPort {
	return v1alpha1.ServerPort{Name: "map", Protocol: v1alpha1.PortProtocolTCP, Port: port, AppProtocol: v1alpha1.AppProtocolHTTP}
}

func httpProxy(t *testing.T, denied map[string]bool, objs ...client.Object) string {
	t.Helper()
	ts := httptest.NewServer(statsServer(t, &recordingAgent{}, denied, objs...).Handler())
	t.Cleanup(ts.Close)
	return ts.URL + "/v1/namespaces/t/servers/srv/http/"
}

func send(t *testing.T, method, u string, header http.Header) (testResponse, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, u, nil)
	if err != nil {
		t.Fatal(err)
	}
	if header != nil {
		req.Header = header.Clone()
	}
	// No redirects followed and no Accept-Encoding added: the test sees
	// what the proxy sent.
	c := &http.Client{Transport: &http.Transport{DisableCompression: true, DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return readResponse(resp)
}

// A GET reaches the server's HTTP port with its path and query, and only
// the caching and range headers: never the bearer token or cookies. Only
// the content headers come back: never Set-Cookie.
func TestHTTP(t *testing.T) {
	b := listen(t, func(w http.ResponseWriter, _ *http.Request) {
		h := w.Header()
		h.Set("Content-Type", "application/json")
		h.Set("Content-Encoding", "gzip")
		h.Set("ETag", `"v1"`)
		h.Set("Cache-Control", "max-age=60")
		h.Set("Last-Modified", "Tue, 15 Dec 2026 10:00:00 GMT")
		h.Set("Set-Cookie", "session=secret")
		h.Set("X-Plugin", "bluemap")
		h.Set("Access-Control-Allow-Origin", "*")
		_, _ = io.WriteString(w, "not really gzip")
	})
	base := httpProxy(t, nil, webServer(mapPort(b.port)), localPod(server("srv")))
	resp, err := send(t, http.MethodGet, base+strconv.Itoa(int(b.port))+"/maps/world/tiles/1.json?x=1&y=-2", http.Header{
		"Authorization":   {"Bearer user-token"},
		"Cookie":          {"session=app"},
		"Accept-Encoding": {"gzip"},
		"If-None-Match":   {`"v0"`},
		"Range":           {"bytes=0-"},
		"X-Forwarded-For": {"203.0.113.7"},
		"Origin":          {"https://evil.example"},
	})
	if err != nil || resp.StatusCode != http.StatusOK || string(resp.Body) != "not really gzip" {
		t.Fatalf("GET: %d %q %v", resp.StatusCode, resp.Body, err)
	}
	for h, want := range map[string]string{"Content-Type": "application/json", "Content-Encoding": "gzip", "ETag": `"v1"`,
		"Cache-Control": "max-age=60", "Last-Modified": "Tue, 15 Dec 2026 10:00:00 GMT", "Content-Length": "15",
		"Set-Cookie": "", "X-Plugin": "", "Access-Control-Allow-Origin": ""} {
		if got := resp.Header.Get(h); got != want {
			t.Errorf("response %s = %q, want %q", h, got, want)
		}
	}
	reqs := b.requests()
	if len(reqs) != 1 {
		t.Fatalf("the port saw %d requests", len(reqs))
	}
	r := reqs[0]
	if r.Method != http.MethodGet || r.URL.Path != "/maps/world/tiles/1.json" || r.URL.RawQuery != "x=1&y=-2" {
		t.Errorf("the port saw %s %s?%s", r.Method, r.URL.Path, r.URL.RawQuery)
	}
	for h, want := range map[string]string{"Accept-Encoding": "gzip", "If-None-Match": `"v0"`, "Range": "bytes=0-",
		"Authorization": "", "Cookie": "", "X-Forwarded-For": "", "Origin": ""} {
		if got := r.Header.Get(h); got != want {
			t.Errorf("request %s = %q, want %q", h, got, want)
		}
	}

	// The port by name, and its root.
	resp, _ = send(t, http.MethodGet, base+"map/", nil)
	if resp.StatusCode != http.StatusOK {
		t.Errorf("by name: %d", resp.StatusCode)
	}
	reqs = b.requests()
	if r := reqs[len(reqs)-1]; r.URL.Path != "/" || r.Header.Get("Accept-Encoding") != "" {
		t.Errorf("by name the port saw %s, Accept-Encoding %q", r.URL.Path, r.Header.Get("Accept-Encoding"))
	}
}

// HEAD passes as HEAD, with the length of what a GET would answer; other
// methods are not routed.
func TestHTTPMethods(t *testing.T) {
	b := listen(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, "<html></html>")
	})
	base := httpProxy(t, nil, webServer(mapPort(b.port)), localPod(server("srv")))
	u := base + strconv.Itoa(int(b.port)) + "/index.html"
	resp, err := send(t, http.MethodHead, u, nil)
	if err != nil || resp.StatusCode != http.StatusOK || len(resp.Body) != 0 || resp.ContentLength != 13 || resp.Header.Get("Content-Type") != "text/html" {
		t.Errorf("HEAD: %d, length %d, %q, %v", resp.StatusCode, resp.ContentLength, resp.Body, err)
	}
	if reqs := b.requests(); len(reqs) != 1 || reqs[0].Method != http.MethodHead {
		t.Errorf("the port saw %d requests", len(reqs))
	}
	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch, http.MethodOptions} {
		if resp, _ := send(t, m, u, nil); resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s: %d", m, resp.StatusCode)
		}
	}
	if reqs := b.requests(); len(reqs) != 1 {
		t.Errorf("other methods reached the port: %d requests", len(reqs))
	}
}

// The route needs get on minecraftservers/http, checked before anything
// else; an unknown server is a 404.
func TestHTTPAccess(t *testing.T) {
	b := listen(t, func(http.ResponseWriter, *http.Request) {})
	base := httpProxy(t, map[string]bool{"get minecraftservers/http": true}, webServer(mapPort(b.port)), localPod(server("srv")))
	if resp, _ := send(t, http.MethodGet, base+"map/", nil); resp.StatusCode != http.StatusForbidden {
		t.Errorf("without access: %d", resp.StatusCode)
	}
	base = httpProxy(t, nil)
	if resp, _ := send(t, http.MethodGet, base+"map/", nil); resp.StatusCode != http.StatusNotFound {
		t.Errorf("an unknown server: %d", resp.StatusCode)
	}
	if n := len(b.requests()); n > 0 {
		t.Errorf("the port saw %d requests", n)
	}
}

// Only a declared TCP port with appProtocol http is reached: not another
// port the software listens on, not one declared without http.
func TestHTTPPorts(t *testing.T) {
	b := listen(t, func(http.ResponseWriter, *http.Request) {})
	plain := v1alpha1.ServerPort{Name: "plain", Protocol: v1alpha1.PortProtocolTCP, Port: b.port}
	udp := v1alpha1.ServerPort{Name: "voice", Protocol: v1alpha1.PortProtocolUDP, Port: b.port, AppProtocol: v1alpha1.AppProtocolHTTP}
	base := httpProxy(t, nil, webServer(plain, udp, mapPort(b.port+1)), localPod(server("srv")))
	for _, port := range []string{"plain", "voice", strconv.Itoa(int(b.port)), "8080", "25565", "agent", "minecraft", "0" + strconv.Itoa(int(b.port+1))} {
		resp, _ := send(t, http.MethodGet, base+port+"/", nil)
		var e agentv1.Error
		_ = json.Unmarshal(resp.Body, &e)
		if resp.StatusCode != http.StatusNotFound || !strings.Contains(e.Message, "no HTTP port") {
			t.Errorf("port %s: %d %s", port, resp.StatusCode, resp.Body)
		}
	}
	if n := len(b.requests()); n > 0 {
		t.Errorf("the port saw %d requests", n)
	}
}

// A server whose process does not run is a 503 NotRunning; a files Pod is
// never used.
func TestHTTPNotRunning(t *testing.T) {
	b := listen(t, func(http.ResponseWriter, *http.Request) {})
	srv := webServer(mapPort(b.port))
	pending := localPod(srv)
	pending.Status.Phase = corev1.PodPending
	filesPod := localPod(srv)
	filesPod.Name = workload.FilesPodName(srv)
	noIP := localPod(srv)
	noIP.Status.PodIP = ""
	other := localPod(srv)
	other.Labels[v1alpha1.LabelServerUID] = "0b7d2c4e-1111-4222-8333-944455556666"
	for name, objs := range map[string][]client.Object{
		"no Pod":      nil,
		"pending":     {pending},
		"a files Pod": {filesPod},
		"no address":  {noIP},
		"another's":   {other},
		"terminating": {terminating(localPod(srv))},
	} {
		t.Run(name, func(t *testing.T) {
			resp, _ := send(t, http.MethodGet, httpProxy(t, nil, append(objs, srv)...)+"map/", nil)
			var got httpNotRunning
			_ = json.Unmarshal(resp.Body, &got)
			if resp.StatusCode != http.StatusServiceUnavailable || got.Reason != "NotRunning" || got.Message == "" {
				t.Errorf("GET: %d %s", resp.StatusCode, resp.Body)
			}
		})
	}
	if n := len(b.requests()); n > 0 {
		t.Errorf("the port saw %d requests", n)
	}
}

// Redirects are not followed; one that stays on the port passes to the
// client, one to another host is a 502.
func TestHTTPRedirects(t *testing.T) {
	var loc atomic.Pointer[string]
	b := listen(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", *loc.Load())
		w.WriteHeader(http.StatusFound)
	})
	base := httpProxy(t, nil, webServer(mapPort(b.port)), localPod(server("srv"))) + "map/old"
	for _, l := range []string{"/new", "new/", "../up?x=1", "#top"} {
		loc.Store(&l)
		resp, _ := send(t, http.MethodGet, base, nil)
		if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != l {
			t.Errorf("Location %q: %d, Location %q", l, resp.StatusCode, resp.Header.Get("Location"))
		}
	}
	others := []string{"https://evil.example/", "//evil.example/x", "/\\evil.example", "\\\\evil.example", "/\t/evil.example",
		" //evil.example", "javascript:alert(1)", "http://127.0.0.1:" + strconv.Itoa(int(b.port)) + "/new", "mailto:a@example.com"}
	for _, l := range others {
		loc.Store(&l)
		resp, _ := send(t, http.MethodGet, base, nil)
		if resp.StatusCode != http.StatusBadGateway || resp.Header.Get("Location") != "" {
			t.Errorf("Location %q: %d, Location %q, %s", l, resp.StatusCode, resp.Header.Get("Location"), resp.Body)
		}
	}
	if n, want := len(b.requests()), 4+len(others); n != want {
		t.Errorf("the port saw %d requests, want %d: a redirect was followed", n, want)
	}
}

// zeros reads n zero bytes.
func zeros(n int64) io.Reader { return io.LimitReader(zeroReader{}, n) }

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) { clear(p); return len(p), nil }

// A body is at most 64 MiB: one that says it is longer is a 502, one that
// turns out longer breaks off, so the client cannot take it for complete.
func TestHTTPBodyCap(t *testing.T) {
	var size atomic.Int64
	var declared atomic.Bool
	b := listen(t, func(w http.ResponseWriter, _ *http.Request) {
		size := size.Load()
		if declared.Load() {
			w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
		} else {
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush() // chunked
		}
		_, _ = io.Copy(w, zeros(size))
	})
	base := httpProxy(t, nil, webServer(mapPort(b.port)), localPod(server("srv"))) + "map/world.bin"

	size.Store(httpMaxBody + 1)
	declared.Store(true)
	resp, _ := send(t, http.MethodGet, base, nil)
	if resp.StatusCode != http.StatusBadGateway || !strings.Contains(string(resp.Body), "64 MiB") {
		t.Errorf("declared %d: %d %.200s", size.Load(), resp.StatusCode, resp.Body)
	}
	resp, _ = send(t, http.MethodHead, base, nil)
	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("HEAD declaring %d: %d", size.Load(), resp.StatusCode)
	}

	declared.Store(false)
	resp, err := send(t, http.MethodGet, base, nil)
	if resp.StatusCode != http.StatusOK || err == nil || int64(len(resp.Body)) > httpMaxBody {
		t.Errorf("chunked %d: %d, %d bytes, %v", size.Load(), resp.StatusCode, len(resp.Body), err)
	}

	size.Store(httpMaxBody)
	for _, declare := range []bool{true, false} {
		declared.Store(declare)
		resp, err = send(t, http.MethodGet, base, nil)
		if resp.StatusCode != http.StatusOK || err != nil || int64(len(resp.Body)) != httpMaxBody {
			t.Errorf("%d bytes, declared %v: %d, %d bytes, %v", httpMaxBody, declare, resp.StatusCode, len(resp.Body), err)
		}
	}
}

// A port nothing listens on is a 502 that names the port, not the Pod's
// address.
func TestHTTPUnanswered(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := int32(l.Addr().(*net.TCPAddr).Port)
	_ = l.Close()
	resp, _ := send(t, http.MethodGet, httpProxy(t, nil, webServer(mapPort(port)), localPod(server("srv")))+"map/", nil)
	if resp.StatusCode != http.StatusBadGateway || strings.Contains(string(resp.Body), "127.0.0.1") {
		t.Errorf("GET: %d %s", resp.StatusCode, resp.Body)
	}
}

// Connecting to the port, and then its response headers, may take 10
// seconds each; then the request is a 504.
func TestHTTPTimeouts(t *testing.T) {
	for name, dial := range map[string]dialFunc{
		"connect": func(ctx context.Context, _, _ string) (net.Conn, error) {
			<-ctx.Done()
			return nil, &net.OpError{Op: "dial", Net: "tcp", Err: ctx.Err()}
		},
		"headers": func(context.Context, string, string) (net.Conn, error) {
			c, port := net.Pipe()
			// The port reads the request and never answers.
			go func() { _, _ = io.Copy(io.Discard, port) }()
			return c, nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				srv := webServer(mapPort(8100))
				s := statsServer(t, &recordingAgent{}, nil, srv, runningPod(srv))
				mux := http.NewServeMux()
				mux.HandleFunc("GET /v1/namespaces/{ns}/servers/{name}/http/{port}/{path...}", s.serverHTTP(dial))
				rec := httptest.NewRecorder()
				start := time.Now()
				mux.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/namespaces/t/servers/srv/http/map/", nil))
				if rec.Code != http.StatusGatewayTimeout || strings.Contains(rec.Body.String(), "10.1.2.3") {
					t.Errorf("GET: %d %s", rec.Code, rec.Body)
				}
				if took := time.Since(start); took != httpTimeout {
					t.Errorf("took %v, want %v", took, httpTimeout)
				}
			})
		})
	}
}

// A server's HTTP port comes with view (qumine-view): it serves what the
// server's players see, such as a web map. The proxy's role lists it with
// the other routes.
func TestHTTPRoles(t *testing.T) {
	data, err := os.ReadFile("../config/rbac/user-roles.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for doc := range strings.SplitSeq(string(data), "\n---\n") {
		var r rbacv1.ClusterRole
		if err := yaml.UnmarshalStrict([]byte(doc), &r); err != nil {
			t.Fatal(err)
		}
		if r.Name != "qumine-view" && r.Name != "qumine-proxy" {
			continue
		}
		granted := slices.ContainsFunc(r.Rules, func(rule rbacv1.PolicyRule) bool {
			return slices.Contains(rule.APIGroups, v1alpha1.GroupName) && slices.Contains(rule.Resources, "minecraftservers/http") &&
				slices.Equal(rule.Verbs, []string{"get"})
		})
		if !granted {
			t.Errorf("%s does not grant get minecraftservers/http", r.Name)
		}
	}
}
