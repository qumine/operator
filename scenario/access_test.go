package scenario

import (
	"context"
	"encoding/json"
	"errors"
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

// Exercise the real API at the list limits. The server package checks
// report retention across stops and invalidation after an access change.
func TestAccessDriftAtAPILimits(t *testing.T) {
	needEnvtest(t)
	t.Parallel()
	name, cls := unique("drift"), unique("drift")
	fixtures(t, cls, false)
	srv := optest.NewServer(name, cls)
	access := &v1alpha1.Access{Allowlist: &v1alpha1.Allowlist{Enabled: true}}
	rep := &agentv1.AccessReport{AllowlistEnabled: new(false)}
	for i := range 64 {
		access.Operators = append(access.Operators, v1alpha1.ServerOperator{UUID: playerUUID(1, i), Name: v1alpha1.PlayerName(fmt.Sprintf("Op%d", i)), Level: 4})
		rep.OperatorsRemoved = append(rep.OperatorsRemoved, agentv1.AccessPlayer{UUID: playerUUID(1, i), Name: fmt.Sprintf("Op%d", i)})
	}
	for i := range 256 {
		access.Allowlist.Players = append(access.Allowlist.Players, v1alpha1.Player{UUID: playerUUID(2, i), Name: v1alpha1.PlayerName(fmt.Sprintf("Pl%d", i))})
		rep.PlayersRemoved = append(rep.PlayersRemoved, agentv1.AccessPlayer{UUID: playerUUID(2, i), Name: fmt.Sprintf("Pl%d", i)})
	}
	for i := range 33 {
		rep.OperatorsAdded = append(rep.OperatorsAdded, agentv1.AccessOperator{UUID: playerUUID(3, i), Name: fmt.Sprintf("New%d", i), Level: 2})
		rep.PlayersAdded = append(rep.PlayersAdded, agentv1.AccessPlayer{UUID: playerUUID(4, i), Name: fmt.Sprintf("Guest%d", i)})
	}
	rep.OperatorsAdded = append(rep.OperatorsAdded, agentv1.AccessOperator{UUID: playerUUID(3, 99), Name: "Level9", Level: 9})
	srv.Spec.Access = access
	startWithAccessReport(t, srv, rep)
	eventually(t, "the drift is published", func() error {
		a := getServer(t, name).Status.Access
		if a == nil {
			return errors.New("no status.access")
		}
		if a.Generation != rep.Generation || len(a.OperatorsAdded) != 32 || len(a.PlayersAdded) != 32 || len(a.OperatorsRemoved) != 64 ||
			len(a.PlayersRemoved) != 256 || a.MoreAdded != 2 || a.Invalid != 1 || a.AllowlistEnabled == nil || *a.AllowlistEnabled {
			return fmt.Errorf("status.access: generation %d, %d/%d operators added/removed, %d/%d players, moreAdded %d, invalid %d",
				a.Generation, len(a.OperatorsAdded), len(a.OperatorsRemoved), len(a.PlayersAdded), len(a.PlayersRemoved), a.MoreAdded, a.Invalid)
		}
		return nil
	})
}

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
