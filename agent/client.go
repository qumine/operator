package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"

	agentv1 "github.com/qumine/operator/api/agent/v1"
	runtimev1 "github.com/qumine/operator/api/runtime/v1"
)

// ErrNotFound is returned when the agent does not know an operation.
var ErrNotFound = errors.New("not found on the agent")

// errUnavailable is returned when the Pod has no address yet.
var errUnavailable = errors.New("the agent is not reachable")

// StatusError is an error status the agent answered a request with.
type StatusError struct {
	Method, Path string
	Code         int
	Message      string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("agent %s %s: %d %s: %s", e.Method, e.Path, e.Code, http.StatusText(e.Code), e.Message)
}

type Endpoint struct {
	Address string
	Token   string
}

func EndpointFor(pod *corev1.Pod, token string) (Endpoint, error) {
	if pod == nil || pod.Status.PodIP == "" {
		return Endpoint{}, errUnavailable
	}
	return Endpoint{Address: net.JoinHostPort(pod.Status.PodIP, strconv.Itoa(runtimev1.AgentPort)), Token: token}, nil
}

type Client struct {
	http *http.Client
}

// NewClient sets no overall timeout: log streams end with their context.
func NewClient() *Client {
	return &Client{http: &http.Client{Transport: &http.Transport{
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		ResponseHeaderTimeout: 30 * time.Second,
		MaxIdleConnsPerHost:   2,
		IdleConnTimeout:       90 * time.Second,
	}}}
}

// Proxy sends a request to the agent and returns its response, which the
// caller must close.
func (c *Client) Proxy(ctx context.Context, ep Endpoint, method, path string, query url.Values, body io.Reader) (*http.Response, error) {
	u := url.URL{Scheme: "http", Host: ep.Address, Path: path, RawQuery: query.Encode()}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+ep.Token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return c.http.Do(req)
}

func (c *Client) json(ctx context.Context, ep Endpoint, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	resp, err := c.Proxy(ctx, ep, method, path, nil, body)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return ErrNotFound
	}
	if resp.StatusCode >= 300 {
		return statusError(resp, method, path)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out)
}

func statusError(resp *http.Response, method, path string) error {
	var e agentv1.Error
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if json.Unmarshal(data, &e) != nil || e.Message == "" {
		e.Message = string(data)
	}
	return &StatusError{Method: method, Path: path, Code: resp.StatusCode, Message: e.Message}
}

func (c *Client) Status(ctx context.Context, ep Endpoint) (agentv1.Status, error) {
	var s agentv1.Status
	return s, c.json(ctx, ep, http.MethodGet, agentv1.PathStatus, nil, &s)
}

func (c *Client) Console(ctx context.Context, ep Endpoint, command string) error {
	return c.json(ctx, ep, http.MethodPost, agentv1.PathConsole, agentv1.ConsoleRequest{Command: command}, nil)
}

func (c *Client) StartBackup(ctx context.Context, ep Endpoint, req agentv1.BackupRequest) (agentv1.BackupOperation, error) {
	var op agentv1.BackupOperation
	return op, c.json(ctx, ep, http.MethodPost, agentv1.PathBackups, req, &op)
}

func (c *Client) GetBackup(ctx context.Context, ep Endpoint, id string) (agentv1.BackupOperation, error) {
	var op agentv1.BackupOperation
	return op, c.json(ctx, ep, http.MethodGet, agentv1.PathBackups+"/"+url.PathEscape(id), nil, &op)
}

func (c *Client) PauseSaves(ctx context.Context, ep Endpoint, req agentv1.PauseRequest) (agentv1.PauseResponse, error) {
	var res agentv1.PauseResponse
	return res, c.json(ctx, ep, http.MethodPost, agentv1.PathPause, req, &res)
}

func (c *Client) ResumeSaves(ctx context.Context, ep Endpoint, id string) (agentv1.ResumeResponse, error) {
	var res agentv1.ResumeResponse
	return res, c.json(ctx, ep, http.MethodPost, agentv1.PathResume, agentv1.ResumeRequest{ID: id}, &res)
}
