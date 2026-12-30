// Package proxy is the operator's API for UIs, CLIs and other tools:
// console, logs, stats and files of a server, HTTP to a port its software
// serves, and download URLs of backups.
//
// Every request carries a Kubernetes bearer token (a user's, or a tool's
// service account). The proxy authenticates it with a TokenReview and
// authorizes each request with a SubjectAccessReview on a subresource, so
// access is ordinary RBAC (the qumine-proxy ClusterRole, aggregated into
// edit and admin; stats and http are also in qumine-view, aggregated into
// view):
//
//	POST   /v1/namespaces/{ns}/servers/{name}/console       create minecraftservers/console
//	GET    /v1/namespaces/{ns}/servers/{name}/logs          get    minecraftservers/logs
//	GET    /v1/namespaces/{ns}/servers/{name}/stats         get    minecraftservers/stats
//	GET    /v1/namespaces/{ns}/servers/{name}/files/{path}  get    minecraftservers/files
//	PUT    /v1/namespaces/{ns}/servers/{name}/files/{path}  update minecraftservers/files
//	DELETE /v1/namespaces/{ns}/servers/{name}/files/{path}  delete minecraftservers/files
//	POST   /v1/namespaces/{ns}/servers/{name}/files/{path}  update minecraftservers/files (?op=mkdir)
//	                                                        update and delete minecraftservers/files (?op=rename&to=…)
//	GET    /v1/namespaces/{ns}/servers/{name}/http/{port}/{path}
//	                                                        get    minecraftservers/http (and HEAD)
//	GET    /v1/namespaces/{ns}/backups/{name}/download      get    minecraftbackups/download
//
// The query of a files request passes to the agent as is (the agent API,
// package agentv1, documents its options), and a file's version comes back
// as ETag. A file operation other than mkdir and rename is refused before
// any review: a move is also a delete, so a role that may write but not
// delete files cannot move them away.
//
// Files of a server that is not running are served by a temporary
// agent-only Pod on its volume (see workload.FilesPod).
//
// The http route reaches a spec.ports entry with appProtocol http, by its
// number or name, on the server's running Pod (else a 503 with reason
// NotRunning); see serverHTTP for what passes.
package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	authnv1 "k8s.io/api/authentication/v1"
	authzv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	agentv1 "github.com/qumine/operator/api/agent/v1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/agent"
	"github.com/qumine/operator/kube"
	"github.com/qumine/operator/queue"
	servers "github.com/qumine/operator/server"
	"github.com/qumine/operator/workload"
)

const (
	downloadTTL = 15 * time.Minute
	// bodyTimeout bounds how long a request body may take to arrive, except
	// an authorized upload's.
	bodyTimeout = 30 * time.Second
)

type agentClient interface {
	Status(ctx context.Context, ep agent.Endpoint) (agentv1.Status, error)
	Console(ctx context.Context, ep agent.Endpoint, command string) error
	Proxy(ctx context.Context, ep agent.Endpoint, method, path string, query url.Values, body io.Reader) (*http.Response, error)
}

// Presigner signs backup download URLs.
type Presigner interface {
	PresignGet(ctx context.Context, key string, ttl time.Duration) (string, error)
}

type Server struct {
	Client client.Client
	// APIReader reads, uncached, what decides whether a files Pod may use
	// a server's volume.
	APIReader   client.Reader
	Agents      *agent.Keyring
	AgentClient agentClient
	Stores      func(ctx context.Context, loc *v1alpha1.MinecraftBackupLocation) (Presigner, error)

	reads fileReads
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/namespaces/{ns}/servers/{name}/console", s.console)
	mux.HandleFunc("GET /v1/namespaces/{ns}/servers/{name}/logs", s.logs)
	mux.HandleFunc("GET /v1/namespaces/{ns}/servers/{name}/stats", s.stats)
	mux.HandleFunc("GET /v1/namespaces/{ns}/servers/{name}/files/{path...}", s.files)
	mux.HandleFunc("PUT /v1/namespaces/{ns}/servers/{name}/files/{path...}", s.files)
	mux.HandleFunc("DELETE /v1/namespaces/{ns}/servers/{name}/files/{path...}", s.files)
	mux.HandleFunc("POST /v1/namespaces/{ns}/servers/{name}/files/{path...}", s.files)
	mux.HandleFunc("GET /v1/namespaces/{ns}/servers/{name}/http/{port}/{path...}", s.serverHTTP(nil))
	mux.HandleFunc("GET /v1/namespaces/{ns}/backups/{name}/download", s.download)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Only a request with a body gets the deadline: net/http's background
		// read of a request without one inherits it, and would cancel a log
		// stream once it passes.
		if r.ContentLength != 0 {
			_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(bodyTimeout))
		}
		mux.ServeHTTP(w, r)
	})
}

// internalError is the whole message of a 500: the error's details (from
// the API server, an agent or an object store) go to the operator's log.
const internalError = "internal error; the operator logged the details"

type httpError struct {
	code int
	msg  string
}

func (e *httpError) Error() string { return e.msg }

func fail(w http.ResponseWriter, r *http.Request, err error) {
	code, msg := http.StatusInternalServerError, internalError
	log := logf.FromContext(r.Context())
	if he, ok := errors.AsType[*httpError](err); ok {
		code, msg = he.code, he.msg
	} else if r.Context().Err() != nil {
		// The client went away; any client can do that, with any token.
		log.V(1).Info("a client left its proxy request", "method", r.Method, "path", r.URL.Path, "err", err.Error())
	} else {
		log.Error(err, "serving a proxy request", "method", r.Method, "path", r.URL.Path)
	}
	writeJSON(w, code, agentv1.Error{Message: msg})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) authorize(r *http.Request, resource, subresource string, verbs ...string) error {
	if len(verbs) == 0 {
		return &httpError{http.StatusForbidden, "no permissions requested"}
	}
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || token == "" {
		return &httpError{http.StatusUnauthorized, "a bearer token is required"}
	}
	tr := &authnv1.TokenReview{Spec: authnv1.TokenReviewSpec{Token: token}}
	if err := s.Client.Create(r.Context(), tr); err != nil {
		return fmt.Errorf("reviewing the token: %w", err)
	}
	if !tr.Status.Authenticated {
		return &httpError{http.StatusUnauthorized, "the token is not valid"}
	}
	u := tr.Status.User
	extra := map[string]authzv1.ExtraValue{}
	for k, v := range u.Extra {
		extra[k] = authzv1.ExtraValue(v)
	}
	// A rename requires two independent permission checks for one identity.
	for _, verb := range verbs {
		sar := &authzv1.SubjectAccessReview{Spec: authzv1.SubjectAccessReviewSpec{
			User: u.Username, UID: u.UID, Groups: u.Groups, Extra: extra,
			ResourceAttributes: &authzv1.ResourceAttributes{
				Namespace: r.PathValue("ns"), Name: r.PathValue("name"), Verb: verb,
				Group: v1alpha1.GroupName, Resource: resource, Subresource: subresource,
			},
		}}
		if err := s.Client.Create(r.Context(), sar); err != nil {
			return fmt.Errorf("reviewing access: %w", err)
		}
		if !sar.Status.Allowed {
			return &httpError{http.StatusForbidden, fmt.Sprintf("%s may not %s %s/%s", u.Username, verb, resource, subresource)}
		}
	}
	return nil
}

// authorizedServer checks access before lookup so a denial never reveals
// whether the server exists.
func (s *Server) authorizedServer(r *http.Request, verb, subresource string) (*v1alpha1.MinecraftServer, error) {
	if err := s.authorize(r, "minecraftservers", subresource, verb); err != nil {
		return nil, err
	}
	return s.server(r)
}

func (s *Server) server(r *http.Request) (*v1alpha1.MinecraftServer, error) {
	srv := &v1alpha1.MinecraftServer{}
	err := s.APIReader.Get(r.Context(), types.NamespacedName{Namespace: r.PathValue("ns"), Name: r.PathValue("name")}, srv)
	if apierrors.IsNotFound(err) {
		return nil, &httpError{http.StatusNotFound, "the server does not exist"}
	}
	return srv, err
}

func (s *Server) runningEndpoint(ctx context.Context, srv *v1alpha1.MinecraftServer) (agent.Endpoint, error) {
	pod, err := workload.ServerPod(ctx, s.APIReader, srv)
	if err != nil {
		return agent.Endpoint{}, err
	}
	if !workload.Started(pod) {
		return agent.Endpoint{}, &httpError{http.StatusConflict, "the server is not running"}
	}
	return agent.EndpointFor(pod, s.Agents.Token(srv))
}

func (s *Server) console(w http.ResponseWriter, r *http.Request) {
	srv, err := s.authorizedServer(r, "create", "console")
	if err != nil {
		fail(w, r, err)
		return
	}
	var req agentv1.ConsoleRequest
	// The agent's own limit: a command of 1024 characters may take 4 KiB.
	if err := json.NewDecoder(io.LimitReader(r.Body, 8<<10)).Decode(&req); err != nil {
		fail(w, r, &httpError{http.StatusBadRequest, "the body must be a ConsoleRequest"})
		return
	}
	ep, err := s.runningEndpoint(r.Context(), srv)
	if err != nil {
		fail(w, r, err)
		return
	}
	if err := s.AgentClient.Console(r.Context(), ep, req.Command); err != nil {
		// The agent refuses an invalid command (400) and any command while
		// its server process is not running (409).
		if ae, ok := errors.AsType[*agent.StatusError](err); ok && (ae.Code == http.StatusBadRequest || ae.Code == http.StatusConflict) {
			err = &httpError{ae.Code, ae.Message}
		}
		fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) logs(w http.ResponseWriter, r *http.Request) {
	srv, err := s.authorizedServer(r, "get", "logs")
	if err != nil {
		fail(w, r, err)
		return
	}
	ep, err := s.runningEndpoint(r.Context(), srv)
	if err != nil {
		fail(w, r, err)
		return
	}
	s.forward(w, r, ep, agentv1.PathLogs)
}

// fileVerbs are the verbs a files request needs on minecraftservers/files.
func fileVerbs(r *http.Request) ([]string, error) {
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		return []string{"get"}, nil
	case http.MethodPut:
		return []string{"update"}, nil
	case http.MethodDelete:
		return []string{"delete"}, nil
	}
	switch op := r.URL.Query()["op"]; {
	case slices.Equal(op, []string{"mkdir"}):
		return []string{"update"}, nil
	case slices.Equal(op, []string{"rename"}):
		return []string{"update", "delete"}, nil
	}
	return nil, &httpError{http.StatusBadRequest, "op must be mkdir or rename"}
}

func (s *Server) files(w http.ResponseWriter, r *http.Request) {
	verbs, err := fileVerbs(r)
	if err != nil {
		fail(w, r, err)
		return
	}
	if err := s.authorize(r, "minecraftservers", "files", verbs...); err != nil {
		fail(w, r, err)
		return
	}
	srv, err := s.server(r)
	if err != nil {
		fail(w, r, err)
		return
	}
	pod, err := workload.ServerPod(r.Context(), s.APIReader, srv)
	if err != nil {
		fail(w, r, err)
		return
	}
	var ep agent.Endpoint
	switch {
	case workload.Started(pod):
		ep, err = agent.EndpointFor(pod, s.Agents.Token(srv))
	case pod != nil:
		// A files Pod would share the volume with the starting server.
		err = &httpError{http.StatusConflict, "the server is starting or stopping; retry once it runs or stopped"}
	case r.Method == http.MethodGet || r.Method == http.MethodHead:
		ep, err = s.readEndpoint(r.Context(), srv)
	default:
		var files *corev1.Pod
		if files, err = s.filesPod(r.Context(), srv); err == nil {
			ep, err = agent.EndpointFor(files, s.Agents.Token(srv))
		}
	}
	if err != nil {
		fail(w, r, err)
		return
	}
	s.forward(w, r, ep, agentv1.PathFiles+r.PathValue("path"))
}

func (s *Server) forward(w http.ResponseWriter, r *http.Request, ep agent.Endpoint, path string) {
	var body io.Reader
	if r.Method == http.MethodPut {
		_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
		body = r.Body
	}
	resp, err := s.AgentClient.Proxy(r.Context(), ep, r.Method, path, r.URL.Query(), body)
	if err != nil {
		fail(w, r, fmt.Errorf("reaching the agent: %w", err))
		return
	}
	defer func() { _ = resp.Body.Close() }()
	// Also a mesh's 502 to 504 in front of the agent, which can name hosts.
	if resp.StatusCode >= http.StatusInternalServerError {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		fail(w, r, fmt.Errorf("the agent answered %s: %s", resp.Status, msg))
		return
	}
	for _, h := range []string{"Content-Type", "Content-Length", "Last-Modified", "ETag", "X-Content-Type-Options"} {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	// Only live logs need a flush after each read. Let net/http buffer
	// file responses and reuse its copy buffer.
	if path != agentv1.PathLogs {
		_, _ = io.Copy(w, resp.Body)
		return
	}
	rc := http.NewResponseController(w)
	// The headers now: a quiet server may not print a line for hours.
	_ = rc.Flush()
	buf := make([]byte, 32<<10)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			_ = rc.Flush()
		}
		if err != nil {
			return
		}
	}
}

type downloadResponse struct {
	URL       string      `json:"url"`
	ExpiresAt metav1.Time `json:"expiresAt"`
}

func (s *Server) download(w http.ResponseWriter, r *http.Request) {
	if err := s.authorize(r, "minecraftbackups", "download", "get"); err != nil {
		fail(w, r, err)
		return
	}
	b := &v1alpha1.MinecraftBackup{}
	if err := s.Client.Get(r.Context(), types.NamespacedName{Namespace: r.PathValue("ns"), Name: r.PathValue("name")}, b); apierrors.IsNotFound(err) {
		fail(w, r, &httpError{http.StatusNotFound, "the backup does not exist"})
		return
	} else if err != nil {
		fail(w, r, err)
		return
	}
	if b.Status.Phase != v1alpha1.OperationCompleted || b.Status.ObjectStore == nil {
		fail(w, r, &httpError{http.StatusConflict, "only completed object-store backups can be downloaded"})
		return
	}
	loc := &v1alpha1.MinecraftBackupLocation{}
	if err := s.Client.Get(r.Context(), types.NamespacedName{Name: string(b.Status.LocationName)}, loc); err != nil {
		fail(w, r, err)
		return
	}
	store, err := s.Stores(r.Context(), loc)
	if err != nil {
		fail(w, r, err)
		return
	}
	u, err := store.PresignGet(r.Context(), b.Status.ObjectStore.Key, downloadTTL)
	if err != nil {
		fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, downloadResponse{URL: u, ExpiresAt: metav1.NewTime(time.Now().Add(downloadTTL))})
}

// filesPod returns the server's ready files Pod, started if there is none,
// after checking that the volume is its to use.
func (s *Server) filesPod(ctx context.Context, srv *v1alpha1.MinecraftServer) (*corev1.Pod, error) {
	if srv.Status.Runtime == nil || srv.Status.Runtime.Image == "" {
		return nil, &httpError{http.StatusConflict, "the server never ran, so it has no files yet"}
	}
	if !srv.DeletionTimestamp.IsZero() {
		return nil, &httpError{http.StatusConflict, "the server is being deleted"}
	}
	sts, claim, err := s.volume(ctx, srv)
	if err != nil {
		return nil, err
	}
	key := types.NamespacedName{Namespace: srv.Namespace, Name: workload.FilesPodName(srv)}
	pod := &corev1.Pod{}
	found, err := kube.Get(ctx, s.APIReader, key, pod)
	if err != nil {
		return nil, err
	}
	// Before creating or replacing a Pod we need a free volume. A ready Pod
	// needs only the live handover check below.
	if !found || !filesPodOf(pod, srv, claim) || !reachable(pod) {
		if err := s.volumeFree(ctx, srv, sts); err != nil {
			return nil, err
		}
		if !found {
			if has, err := servers.HasPolicy(ctx, s.APIReader, srv, "files"); err != nil {
				return nil, err
			} else if !has {
				return nil, &httpError{http.StatusServiceUnavailable, "the NetworkPolicy of the server's file manager is not there yet; retry shortly"}
			}
			err := s.Client.Create(ctx, workload.FilesPod(srv, claim, &sts.Spec.Template.Spec))
			switch {
			// The namespace's quota, LimitRange or Pod Security refused it: the
			// tenant's to fix, so they get the API server's reason. It is logged
			// too, as a Pod the operator renders wrong is refused the same way.
			case kube.Refused(err) || apierrors.IsInvalid(err):
				logf.FromContext(ctx).Info("the API server refused the files Pod", "server", client.ObjectKeyFromObject(srv), "reason", err.Error())
				return nil, &httpError{http.StatusConflict, "starting the files Pod: " + err.Error()}
			case err != nil && !apierrors.IsAlreadyExists(err):
				return nil, fmt.Errorf("starting the files Pod: %w", err)
			}
		}
		pod, err = s.readyFilesPod(ctx, key, srv, claim)
		if err != nil {
			return nil, err
		}
	}
	// The server may have been asked to start, or a restore or capture to
	// begin, while the files Pod started.
	if err := s.handedOver(ctx, srv, claim); err != nil {
		return nil, err
	}
	now := time.Now().UTC().Format(time.RFC3339)
	if pod.Annotations[workload.AnnotationLastUsed] != now {
		patch := client.MergeFrom(pod.DeepCopy())
		if pod.Annotations == nil {
			pod.Annotations = map[string]string{}
		}
		pod.Annotations[workload.AnnotationLastUsed] = now
		if err := s.Client.Patch(ctx, pod, patch); err != nil {
			logf.FromContext(ctx).Error(err, "recording files Pod use")
		}
	}
	return pod, nil
}

// readyFilesPod waits for the files Pod to be ready, and replaces one that
// is not the server's on claim, also when it appears while waiting. It waits
// on the cache, and judges the Pod live once the cache shows it ready, not
// the server's, or not at all.
func (s *Server) readyFilesPod(ctx context.Context, key types.NamespacedName, srv *v1alpha1.MinecraftServer, claim string) (*corev1.Pod, error) {
	wait, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	for live := true; ; {
		if live {
			pod := &corev1.Pod{}
			err := s.APIReader.Get(ctx, key, pod)
			switch {
			case apierrors.IsNotFound(err):
				return nil, &httpError{http.StatusServiceUnavailable, "the files Pod was deleted; retry shortly"}
			case err != nil:
				return nil, err
			case !filesPodOf(pod, srv, claim):
				if pod.DeletionTimestamp.IsZero() {
					if err := s.Client.Delete(ctx, pod, client.Preconditions{UID: &pod.UID}); client.IgnoreNotFound(err) != nil {
						return nil, fmt.Errorf("replacing the files Pod: %w", err)
					}
				}
				return nil, &httpError{http.StatusServiceUnavailable, "the files Pod is being replaced; retry shortly"}
			case reachable(pod):
				return pod, nil
			}
		}
		select {
		case <-wait.Done():
			return nil, &httpError{http.StatusServiceUnavailable, "the files Pod did not become ready; retry shortly"}
		case <-time.After(time.Second):
		}
		cached := &corev1.Pod{}
		err := s.Client.Get(ctx, key, cached)
		live = err != nil || reachable(cached) || !filesPodOf(cached, srv, claim)
	}
}

// volumeFree refuses a files Pod next to anything else that uses the
// volume or is about to: a starting server, the final backup of a deleted
// one, a restore, or a backup Job.
func (s *Server) volumeFree(ctx context.Context, srv *v1alpha1.MinecraftServer, sts *appsv1.StatefulSet) error {
	conflict := func(msg string) error { return &httpError{http.StatusConflict, msg} }
	switch {
	case sts == nil:
		return conflict("the server has no StatefulSet; retry shortly")
	case ptr.Deref(sts.Spec.Replicas, 0) > 0:
		return conflict("the server is starting; retry once it runs")
	}
	// The reads are uncached, so they cannot use the queue's serverUID index.
	var restores v1alpha1.MinecraftRestoreList
	if err := s.APIReader.List(ctx, &restores, client.InNamespace(srv.Namespace)); err != nil {
		return err
	}
	other := func(uid v1alpha1.UID) bool { return string(uid) != string(srv.UID) }
	rs := slices.DeleteFunc(restores.Items, func(rs v1alpha1.MinecraftRestore) bool { return other(rs.Spec.ServerUID) })
	if queue.ActiveRestore(queue.Operations(nil, rs)) != nil {
		return conflict("a restore is replacing the server's data")
	}
	var backups v1alpha1.MinecraftBackupList
	if err := s.APIReader.List(ctx, &backups, client.InNamespace(srv.Namespace)); err != nil {
		return err
	}
	bs := slices.DeleteFunc(backups.Items, func(b v1alpha1.MinecraftBackup) bool { return other(b.Spec.ServerUID) })
	if queue.CaptureRunning(queue.Operations(bs, nil), v1alpha1.BackupCapturedByOperator) {
		return conflict("a backup is reading the server's volume; retry once it finished")
	}
	return nil
}

// handedOver re-checks that the server and its volume are still the files
// Pod's to use.
func (s *Server) handedOver(ctx context.Context, srv *v1alpha1.MinecraftServer, claim string) error {
	cur := &v1alpha1.MinecraftServer{}
	switch err := s.APIReader.Get(ctx, client.ObjectKeyFromObject(srv), cur); {
	case apierrors.IsNotFound(err) || err == nil && cur.UID != srv.UID:
		return &httpError{http.StatusConflict, "the server was deleted"}
	case err != nil:
		return err
	case !cur.DeletionTimestamp.IsZero():
		return &httpError{http.StatusConflict, "the server is being deleted"}
	}
	sts, current, err := s.volume(ctx, srv)
	if err != nil {
		return err
	}
	if current != claim {
		return &httpError{http.StatusConflict, "the server's volume changed; retry shortly"}
	}
	if err := s.volumeFree(ctx, srv, sts); err != nil {
		return err
	}
	if pod, err := workload.ServerPod(ctx, s.APIReader, srv); err != nil {
		return err
	} else if pod != nil {
		return &httpError{http.StatusConflict, "the server is starting; retry once it runs"}
	}
	return nil
}

// volume returns the server's StatefulSet (nil when it does not exist, or
// is a deleted server's of the same name) and active data volume.
func (s *Server) volume(ctx context.Context, srv *v1alpha1.MinecraftServer) (*appsv1.StatefulSet, string, error) {
	sts := &appsv1.StatefulSet{}
	if err := s.APIReader.Get(ctx, types.NamespacedName{Namespace: srv.Namespace, Name: workload.StatefulSetName(srv)}, sts); apierrors.IsNotFound(err) ||
		err == nil && sts.Labels[v1alpha1.LabelServerUID] != string(srv.UID) {
		sts = nil
	} else if err != nil {
		return nil, "", err
	}
	// The StatefulSet selects the volume explicitly during and after a
	// restore. Only legacy or missing templates need the PVC fallback.
	if claim := workload.StatefulSetClaim(sts); claim != "" {
		return sts, claim, nil
	}
	var pvcs corev1.PersistentVolumeClaimList
	if err := s.APIReader.List(ctx, &pvcs, client.InNamespace(srv.Namespace),
		client.MatchingLabels{v1alpha1.LabelServerUID: string(srv.UID), kube.LabelComponent: "data"}); err != nil {
		return nil, "", err
	}
	claim, err := workload.ActiveClaim(srv, sts, pvcs.Items)
	if errors.Is(err, workload.ErrAmbiguousClaim) {
		return nil, "", &httpError{http.StatusConflict, err.Error()}
	}
	return sts, claim, err
}

// filesPodOf rejects a files Pod on another volume: one left from before a
// restore shows the replaced world.
func filesPodOf(pod *corev1.Pod, srv *v1alpha1.MinecraftServer, claim string) bool {
	if ref := metav1.GetControllerOf(pod); ref == nil || ref.UID != srv.UID || !pod.DeletionTimestamp.IsZero() {
		return false
	}
	for _, v := range pod.Spec.Volumes {
		if v.Name == "data" {
			return v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName == claim
		}
	}
	return false
}

// reachable reports a Pod that is ready and has an address for its agent.
func reachable(pod *corev1.Pod) bool {
	return workload.Ready(pod) && pod.Status.PodIP != ""
}
