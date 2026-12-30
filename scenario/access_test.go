package scenario

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	agentv1 "github.com/qumine/operator/api/agent/v1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
	runtimev1 "github.com/qumine/operator/api/runtime/v1"

	"github.com/qumine/operator/agent"
	"github.com/qumine/operator/optest"
)

// scenarioAgents are optest's agents that also report access drift, per
// agent token.
type scenarioAgents struct {
	*optest.Agents
	mu     sync.Mutex
	access map[string]*agentv1.AccessReport
	// capturing are the agents whose captures do not end.
	capturing map[string]bool
}

func (a *scenarioAgents) Status(ctx context.Context, ep agent.Endpoint) (agentv1.Status, error) {
	s, err := a.Agents.Status(ctx, ep)
	a.mu.Lock()
	defer a.mu.Unlock()
	s.Access = a.access[ep.Token]
	return s, err
}

// reportAccess makes srv's agent report rep.
func (a *scenarioAgents) reportAccess(srv *v1alpha1.MinecraftServer, rep *agentv1.AccessReport) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.access[optest.Keyring.Token(srv)] = rep
}

func playerUUID(list, i int) string { return fmt.Sprintf("%08x-0000-4000-8000-%012x", i, list) }

// Start the Pod with an agent report for the generation the controller
// actually wrote to the access ConfigMap.
func startWithAccessReport(t *testing.T, srv *v1alpha1.MinecraftServer, rep *agentv1.AccessReport) {
	t.Helper()
	name := srv.Name
	mustCreate(t, srv)
	eventually(t, "the StatefulSet exists", func() error { return k8s.Get(ctx, optest.Key(name), &appsv1.StatefulSet{}) })
	var gen int64
	eventually(t, "the access ConfigMap exists", func() error {
		var cm corev1.ConfigMap
		if err := k8s.Get(ctx, optest.Key(name+"-access"), &cm); err != nil {
			return err
		}
		var a runtimev1.Access
		if err := json.Unmarshal([]byte(cm.Data["access.json"]), &a); err != nil {
			return err
		}
		gen = a.Generation
		return nil
	})
	rep.Generation = gen
	agents.reportAccess(srv, rep)
	startPod(t, name)
}
