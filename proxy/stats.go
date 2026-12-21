package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	agentv1 "github.com/qumine/operator/api/agent/v1"

	"github.com/qumine/operator/agent"
	"github.com/qumine/operator/workload"
)

// statsTimeout bounds the agent's answer to a stats request.
const statsTimeout = 5 * time.Second

// notRunning is the body of the 409 for stats of a server whose process
// does not run. Error is a fixed code for clients; Message is the proxy's
// usual error field.
type notRunning struct {
	Error   string `json:"error"`
	Message string `json:"message"`
}

// stats serves the agent's status of a running server: state, players,
// data size, start time and the container's CPU and memory. Like
// everything the agent reports it is for display only. Only the server's
// own Pod is asked; a files Pod's agent would report the files Pod's
// numbers.
func (s *Server) stats(w http.ResponseWriter, r *http.Request) {
	srv, err := s.authorizedServer(r, "get", "stats")
	if err != nil {
		fail(w, r, err)
		return
	}
	pod, err := workload.ServerPod(r.Context(), s.APIReader, srv)
	if err != nil {
		fail(w, r, err)
		return
	}
	if !workload.Started(pod) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(notRunning{Error: "not_running", Message: "the server is not running"})
		return
	}
	ep, err := agent.EndpointFor(pod, s.Agents.Token(srv))
	if err != nil {
		fail(w, r, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), statsTimeout)
	defer cancel()
	st, err := s.AgentClient.Status(ctx, ep)
	if err != nil {
		fail(w, r, fmt.Errorf("reading the agent's status: %w", err))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(displayStatus(st))
}

// displayStatus keeps the fields a stats reader is meant to see. The access
// report is the operator's input to status.access, and a field the agent
// gains later passes only once it is added here.
func displayStatus(st agentv1.Status) agentv1.Status {
	return agentv1.Status{
		State:         st.State,
		Players:       st.Players,
		Voice:         st.Voice,
		Ticks:         st.Ticks,
		Roster:        st.Roster,
		DataUsedBytes: st.DataUsedBytes,
		StartedAt:     st.StartedAt,
		Resources:     st.Resources,
		Installation:  st.Installation,
	}
}
