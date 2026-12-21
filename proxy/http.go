package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	logf "sigs.k8s.io/controller-runtime/pkg/log"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/workload"
)

const (
	// httpTimeout bounds connecting to a server's HTTP port, and then
	// waiting for the response's headers.
	httpTimeout = 10 * time.Second
	// httpMaxBody caps the body of a response from a server's HTTP port.
	httpMaxBody = 64 << 20
)

// httpRequestHeaders pass from the client to the server's port. Nothing
// else does: not the bearer token, not cookies.
var httpRequestHeaders = []string{"Accept-Encoding", "If-None-Match", "If-Modified-Since", "Range", "If-Range"}

// httpResponseHeaders pass back from the server's port. Nothing else does:
// not Set-Cookie, not hop-by-hop headers. Location passes only when it
// stays on the port (see localRedirect).
var httpResponseHeaders = []string{
	"Content-Type", "Content-Encoding", "Content-Length", "Content-Range", "Accept-Ranges",
	"ETag", "Last-Modified", "Cache-Control", "Vary",
}

// httpNotRunning is the body of the 503 for a server whose process does not
// run. Reason is a fixed code for clients; Message is the proxy's usual
// error field.
type httpNotRunning struct {
	Reason  string `json:"reason"`
	Message string `json:"message"`
}

type dialFunc func(ctx context.Context, network, address string) (net.Conn, error)

// serverHTTP serves GET and HEAD requests to a server's own HTTP port: a
// spec.ports entry with appProtocol http, named by its number or its name,
// on the server's running Pod, dialled directly (not through the agent; a
// files Pod is never used). The request path after the port and the query
// pass as they are. Redirects are not followed, and one to another host is
// a 502, so the route reaches nothing but the port.
//
// dial connects to the port; nil is the network. Tests replace it.
func (s *Server) serverHTTP(dial dialFunc) http.HandlerFunc {
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	hc := &http.Client{
		Transport: &http.Transport{
			// Not the environment's proxy: the port is the Pod's.
			Proxy: nil,
			DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				ctx, cancel := context.WithTimeout(ctx, httpTimeout)
				defer cancel()
				return dial(ctx, network, address)
			},
			ResponseHeaderTimeout: httpTimeout,
			// The client's Accept-Encoding passes; the body passes as encoded.
			DisableCompression:  true,
			MaxIdleConnsPerHost: 4,
			IdleConnTimeout:     90 * time.Second,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return func(w http.ResponseWriter, r *http.Request) {
		srv, err := s.authorizedServer(r, "get", "http")
		if err != nil {
			fail(w, r, err)
			return
		}
		port, ok := httpPort(srv, r.PathValue("port"))
		if !ok {
			fail(w, r, &httpError{http.StatusNotFound, fmt.Sprintf("the server has no HTTP port %q", r.PathValue("port"))})
			return
		}
		pod, err := workload.ServerPod(r.Context(), s.APIReader, srv)
		if err != nil {
			fail(w, r, err)
			return
		}
		if !workload.Started(pod) || pod.Status.PodIP == "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(httpNotRunning{Reason: "NotRunning", Message: "the server is not running"})
			return
		}
		target := url.URL{Scheme: "http", Host: net.JoinHostPort(pod.Status.PodIP, strconv.Itoa(int(port))),
			Path: "/" + r.PathValue("path"), RawQuery: r.URL.RawQuery}
		req, err := http.NewRequestWithContext(r.Context(), r.Method, target.String(), nil)
		if err != nil {
			fail(w, r, &httpError{http.StatusBadRequest, "the path is not valid"})
			return
		}
		for _, h := range httpRequestHeaders {
			if v := r.Header.Values(h); len(v) > 0 {
				req.Header[h] = v
			}
		}
		resp, err := hc.Do(req)
		if err != nil {
			fail(w, r, unanswered(r, port, err))
			return
		}
		defer func() { _ = resp.Body.Close() }()
		if loc := resp.Header.Get("Location"); loc != "" {
			if !localRedirect(loc) {
				fail(w, r, &httpError{http.StatusBadGateway, fmt.Sprintf("the server's port %d redirected to another host", port)})
				return
			}
			w.Header().Set("Location", loc)
		}
		if resp.ContentLength > httpMaxBody {
			fail(w, r, &httpError{http.StatusBadGateway, fmt.Sprintf("the server's port %d answered with more than %d MiB", port, httpMaxBody>>20)})
			return
		}
		for _, h := range httpResponseHeaders {
			if v := resp.Header.Values(h); len(v) > 0 {
				w.Header()[h] = v
			}
		}
		w.WriteHeader(resp.StatusCode)
		n, err := io.Copy(w, io.LimitReader(resp.Body, httpMaxBody))
		if err == nil && (n < httpMaxBody || ended(resp.Body)) {
			return
		}
		// The body was longer than the cap, or broke off: the client must
		// not take what it got for the whole response.
		panic(http.ErrAbortHandler)
	}
}

// ended reports a body with nothing more to read.
func ended(body io.Reader) bool {
	_, err := io.ReadFull(body, make([]byte, 1))
	return err == io.EOF
}

// httpPort is the number of the server's HTTP port named by its number or
// its name.
func httpPort(srv *v1alpha1.MinecraftServer, port string) (int32, bool) {
	for _, p := range srv.Spec.Ports {
		if p.AppProtocol == v1alpha1.AppProtocolHTTP && p.Protocol == v1alpha1.PortProtocolTCP &&
			(p.Name == port || strconv.Itoa(int(p.Port)) == port) {
			return p.Port, true
		}
	}
	return 0, false
}

// unanswered is the error for a request the server's port did not answer.
// It is the tenant's software that does not answer, so the client gets
// what happened, and the operator's log only a debug line.
func unanswered(r *http.Request, port int32, err error) error {
	if r.Context().Err() != nil {
		return err
	}
	logf.FromContext(r.Context()).V(1).Info("a server's HTTP port did not answer", "path", r.URL.Path, "err", err.Error())
	if ne, ok := errors.AsType[net.Error](err); ok && ne.Timeout() {
		return &httpError{http.StatusGatewayTimeout, fmt.Sprintf("the server's port %d did not answer within %s", port, httpTimeout)}
	}
	return &httpError{http.StatusBadGateway, fmt.Sprintf("the server's port %d did not answer", port)}
}

// localRedirect reports a Location that stays on the server's port: a
// path, relative or absolute, without a scheme or host. A browser reads a
// backslash as a slash and drops spaces and control characters, so those
// are refused too.
func localRedirect(loc string) bool {
	if strings.HasPrefix(loc, "//") || strings.ContainsFunc(loc, func(c rune) bool { return c <= ' ' || c == 0x7f || c == '\\' }) {
		return false
	}
	u, err := url.Parse(loc)
	return err == nil && u.Scheme == "" && u.Host == "" && u.Opaque == "" && u.User == nil
}
