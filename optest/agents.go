package optest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/url"
	"slices"
	"sync"

	agentv1 "github.com/qumine/operator/api/agent/v1"

	"github.com/qumine/operator/agent"
)

// Agents plays every server's agent: backups complete immediately by
// writing a part into its store, unless the agent would refuse their part
// size, and save pauses and resumes are recorded per agent token.
type Agents struct {
	// store receives the parts of the backups the agents take.
	store   *MemoryStore
	mu      sync.Mutex
	calls   map[string][]string
	Backups map[string]agentv1.BackupOperation
	// PauseErr fails every pause that reached the agent.
	PauseErr error
	// Stall leaves pauses unanswered until their context ends.
	Stall bool
	// ResumeErr fails every resume before it reaches the agent.
	ResumeErr error
	// Expired answers resumes that the pause's deadline resumed saves.
	Expired bool
}

// AgentArchive is what the fake agent uploads.
var AgentArchive = []byte("world-data!")

// Captured is the report of an agent or a capture Job that uploaded data as
// one part.
func Captured(id string, data []byte) agentv1.BackupOperation {
	sum := sha256.Sum256(data)
	return agentv1.BackupOperation{ID: id, Phase: agentv1.PhaseSucceeded, SizeBytes: int64(len(data)), Parts: 1, SHA256: hex.EncodeToString(sum[:])}
}

func NewAgents(store *MemoryStore) *Agents {
	return &Agents{store: store, Backups: map[string]agentv1.BackupOperation{}, calls: map[string][]string{}}
}

func (f *Agents) Status(context.Context, agent.Endpoint) (agentv1.Status, error) {
	return agentv1.Status{State: agentv1.StateRunning, DataUsedBytes: 4096}, nil
}

func (f *Agents) PauseSaves(ctx context.Context, ep agent.Endpoint, _ agentv1.PauseRequest) (agentv1.PauseResponse, error) {
	f.mu.Lock()
	f.calls[ep.Token] = append(f.calls[ep.Token], "pause")
	stall, err := f.Stall, f.PauseErr
	f.mu.Unlock()
	if stall {
		<-ctx.Done()
		return agentv1.PauseResponse{}, ctx.Err()
	}
	return agentv1.PauseResponse{}, err
}

func (f *Agents) ResumeSaves(_ context.Context, ep agent.Endpoint, _ string) (agentv1.ResumeResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ResumeErr != nil {
		return agentv1.ResumeResponse{}, f.ResumeErr
	}
	f.calls[ep.Token] = append(f.calls[ep.Token], "resume")
	return agentv1.ResumeResponse{Expired: f.Expired}, nil
}

func (f *Agents) StartBackup(_ context.Context, _ agent.Endpoint, req agentv1.BackupRequest) (agentv1.BackupOperation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if op, ok := f.Backups[req.ID]; ok {
		return op, nil
	}
	if size := req.Upload.PartSize; size < agentv1.MinPartSize || size > agentv1.MaxPartSize {
		return agentv1.BackupOperation{}, &agent.StatusError{Code: http.StatusBadRequest, Message: "upload.partSize is out of range"}
	}
	op := Captured(req.ID, AgentArchive)
	u, _ := url.Parse(req.Upload.PartURLs[0])
	if err := f.store.PutPart(u.Query().Get("uploadId"), 1, AgentArchive); err != nil {
		return op, err
	}
	f.Backups[req.ID] = op
	return op, nil
}

func (f *Agents) GetBackup(_ context.Context, _ agent.Endpoint, id string) (agentv1.BackupOperation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	op, ok := f.Backups[id]
	if !ok {
		return op, agent.ErrNotFound
	}
	return op, nil
}

// Sent returns the pauses and resumes an agent received.
func (f *Agents) Sent(token string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls[token])
}
