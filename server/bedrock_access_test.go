package server

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	agentv1 "github.com/qumine/operator/api/agent/v1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
)

// One entry the API refuses would fail the whole status write.
func TestBedrockAccessReportFiltered(t *testing.T) {
	now := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	rep := &agentv1.BedrockAccessReport{Generation: 7, More: 1,
		Operators: []agentv1.BedrockPlayer{{XUID: "2535400000000001"}, {Name: "No XUID"}, {XUID: "0x1", Name: "Bad"}},
		Allowlist: []agentv1.BedrockPlayer{{XUID: "2535400000000001", Name: "Good Player"}, {Name: "Ærø#1234"}, {XUID: "2535400000000002"}, {Name: "bad\nname"}, {Name: strings.Repeat("a", 33)}}}
	for i := range 256 {
		rep.Allowlist = append(rep.Allowlist, agentv1.BedrockPlayer{Name: fmt.Sprintf("P %d", i)})
	}
	a := bedrockAccessStatus(rep, now)
	if len(a.Operators) != 1 || len(a.Allowlist) != 256 || a.Allowlist[1].Name != "Ærø#1234" || a.More != 1+2+3+2 || a.Generation != 7 {
		t.Fatalf("operators %v, %d players, more %d", a.Operators, len(a.Allowlist), a.More)
	}
	rep.Error = "allowlist.json: unexpected end of JSON input"
	if bedrockAccessStatus(rep, now) != nil || bedrockAccessStatus(nil, now) != nil {
		t.Error("published a report without the files")
	}
}

func TestNextBedrockAccess(t *testing.T) {
	status := func(generation, observed int64, applied bool, names ...string) *v1alpha1.BedrockAccessStatus {
		a := &v1alpha1.BedrockAccessStatus{Generation: generation, Applied: applied}
		a.ObservedTime.Time = time.Unix(observed, 0)
		for _, n := range names {
			a.Allowlist = append(a.Allowlist, v1alpha1.BedrockAccount{Name: v1alpha1.Gamertag(n)})
		}
		return a
	}
	for name, c := range map[string]struct {
		prev, rep *v1alpha1.BedrockAccessStatus
		managed   bool
		want      *v1alpha1.BedrockAccessStatus
	}{
		"nothing reported":         {},
		"never managed":            {rep: status(0, 2, false, "Sam"), want: status(0, 2, true, "Sam")},
		"applied":                  {prev: status(4, 1, true), rep: status(5, 2, false, "Sam"), managed: true, want: status(5, 2, true, "Sam")},
		"not applied yet":          {prev: status(4, 1, true, "Sam"), rep: status(4, 2, false, "Sam"), managed: true, want: status(4, 2, false, "Sam")},
		"changed while asleep":     {prev: status(4, 1, true, "Sam"), managed: true, want: status(4, 1, false, "Sam")},
		"same content, later read": {prev: status(5, 1, true, "Sam"), rep: status(5, 2, false, "Sam"), managed: true, want: status(5, 1, true, "Sam")},
	} {
		got := nextBedrockAccess(c.prev, c.rep, 5, c.managed)
		if !sameBedrockAccess(got, c.want) || got != nil && !got.ObservedTime.Equal(&c.want.ObservedTime) {
			t.Errorf("%s: %+v, want %+v", name, got, c.want)
		}
	}
}

// Only a Bedrock server publishes the lists, and one that became a Java
// server drops them.
func TestPublishBedrockAccess(t *testing.T) {
	p := newPoller(nil, nil)
	srv := &v1alpha1.MinecraftServer{Namespace: "games", Name: "bedrock"}
	srv.Spec.Software.Type = v1alpha1.SoftwareBedrock
	srv.Spec.BedrockAccess = &v1alpha1.BedrockAccess{}
	p.latest[client.ObjectKeyFromObject(srv)] = agentReading{}.withBedrockAccess(&agentv1.BedrockAccessReport{Generation: 5,
		Allowlist: []agentv1.BedrockPlayer{{Name: "Sam"}}}, time.Now())
	st := &statusBuilder{obs: &observed{accessGeneration: 5}}
	publish := func() *v1alpha1.BedrockAccessStatus {
		if err := (&Reconciler{poller: p}).publishAccess(t.Context(), srv, st); err != nil {
			t.Fatal(err)
		}
		return st.next.BedrockAccess
	}
	if a := publish(); a == nil || !a.Applied || len(a.Allowlist) != 1 {
		t.Fatalf("published %+v", a)
	}
	srv.Spec.Software.Type, srv.Spec.BedrockAccess = v1alpha1.SoftwarePaper, nil
	if a := publish(); a != nil {
		t.Errorf("a Java server has %+v", a)
	}
}
