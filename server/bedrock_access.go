package server

import (
	"slices"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	agentv1 "github.com/qumine/operator/api/agent/v1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
	runtimev1 "github.com/qumine/operator/api/runtime/v1"
)

// Limits of status.bedrockAccess from the API.
const (
	maxBedrockOperators = 64
	maxBedrockPlayers   = 256
)

// withBedrockAccess is withAccess for the lists of Bedrock Dedicated Server.
func (r agentReading) withBedrockAccess(rep *agentv1.BedrockAccessReport, now time.Time) agentReading {
	a := bedrockAccessStatus(rep, now)
	if !sameBedrockAccess(r.bedrockAccess, a) {
		r.bedrockAccess = a
	}
	return r
}

// bedrockAccessStatus is rep, read at now, as status.bedrockAccess carries
// it, except for applied. The agent is untrusted: entries the API would
// refuse are left out and counted, as in accessStatus.
func bedrockAccessStatus(rep *agentv1.BedrockAccessReport, now time.Time) *v1alpha1.BedrockAccessStatus {
	if rep == nil || rep.Error != "" || rep.Generation < 0 {
		return nil
	}
	a := &v1alpha1.BedrockAccessStatus{Generation: rep.Generation, More: max(rep.More, 0), ObservedTime: metav1.Time{Time: now.UTC().Truncate(time.Second)}}
	accounts := func(ps []agentv1.BedrockPlayer, limit int, needs func(agentv1.BedrockPlayer) bool) (out []v1alpha1.BedrockAccount) {
		for _, p := range ps {
			valid := needs(p) && (p.XUID == "" || runtimev1.ValidXUID(p.XUID)) && (p.Name == "" || runtimev1.ValidGamertag(p.Name))
			if !valid || len(out) == limit {
				a.More = addCount(a.More, 1)
				continue
			}
			out = append(out, v1alpha1.BedrockAccount{XUID: v1alpha1.XUID(p.XUID), Name: v1alpha1.Gamertag(p.Name)})
		}
		return out
	}
	a.Operators = accounts(rep.Operators, maxBedrockOperators, func(p agentv1.BedrockPlayer) bool { return p.XUID != "" })
	a.Allowlist = accounts(rep.Allowlist, maxBedrockPlayers, func(p agentv1.BedrockPlayer) bool { return p.Name != "" })
	return a
}

// sameBedrockAccess ignores the report time.
func sameBedrockAccess(a, b *v1alpha1.BedrockAccessStatus) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Applied == b.Applied && a.Generation == b.Generation && a.More == b.More &&
		slices.Equal(a.Operators, b.Operators) && slices.Equal(a.Allowlist, b.Allowlist)
}

// nextBedrockAccess is status.bedrockAccess after prev, given the agent's
// report rep (nil without one) and the access generation the operator stamps.
// Unlike status.access it stays when the generation changed: it shows what
// the server has, and applied says whether that is what the spec asks for.
func nextBedrockAccess(prev, rep *v1alpha1.BedrockAccessStatus, generation int64, managed bool) *v1alpha1.BedrockAccessStatus {
	next := rep
	if next == nil {
		next = prev
	}
	if next == nil {
		return nil
	}
	next = next.DeepCopy()
	next.Applied = !managed || next.Generation == generation
	if sameBedrockAccess(prev, next) {
		return prev
	}
	return next
}
