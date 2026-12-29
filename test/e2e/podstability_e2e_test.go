//go:build e2e

package e2e

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
)

// operatorImage is the image the operator Deployment runs, so the pod-stability
// check can confirm the operator was actually swapped between its phases.
func (c *cluster) operatorImage() string {
	c.t.Helper()
	var dep appsv1.Deployment
	c.get("qumine-operator", &dep, systemNS)
	return dep.Spec.Template.Spec.Containers[0].Image
}

// TestPodStability proves that switching the Operator image (v0.12.0 -> v0.12.1)
// does not re-roll a running server's workload. It runs in two phases against
// the same cluster, driving the operator image swap in between:
//
//	PHASE=create  go test -tags e2e -run TestPodStability   # under v0.12.0
//	# ...swap the operator Deployment image to v0.12.1, wait for rollout...
//	PHASE=verify  go test -tags e2e -run TestPodStability   # under v0.12.1
//
// It is opt-in through PHASE so it never runs in the default suite. create
// records the game Pod/StatefulSet fingerprint and the operator image; verify
// re-reads them and fails if the Pod was replaced, restarted, re-imaged or the
// StatefulSet re-rolled — or if the operator image did not change, which would
// mean the swap under test never happened.
func TestPodStability(t *testing.T) {
	phase := os.Getenv("PHASE")
	if phase == "" {
		t.Skip("set PHASE=create then PHASE=verify (with an operator image swap between) to run the pod-stability check")
	}
	if os.Getenv("ACCEPT_MINECRAFT_EULA") != "true" {
		t.Skip("set ACCEPT_MINECRAFT_EULA=true")
	}
	const name, host = "stable", "stable.example.com"
	statePath := os.Getenv("STABILITY_STATE")
	if statePath == "" {
		statePath = "/tmp/pod-stability.txt"
	}
	c := connect(t).with(t)
	install(c)

	fingerprint := func() string {
		var pod corev1.Pod
		c.get(name+"-0", &pod, gamesNS)
		var sts appsv1.StatefulSet
		c.get(name, &sts, gamesNS)
		restarts := int32(0)
		if len(pod.Status.ContainerStatuses) > 0 {
			restarts = pod.Status.ContainerStatuses[0].RestartCount
		}
		return fmt.Sprintf("podUID=%s stsUID=%s stsGen=%d image=%s restarts=%d",
			pod.UID, sts.UID, sts.Generation, pod.Spec.Containers[0].Image, restarts)
	}

	switch phase {
	case "verify":
		raw, err := os.ReadFile(statePath)
		if err != nil {
			t.Fatalf("read %s (run PHASE=create first): %v", statePath, err)
		}
		before, beforeOperator, ok := strings.Cut(string(raw), "\n")
		if !ok {
			t.Fatalf("state %q has no recorded operator image", raw)
		}
		// Give the new operator time to reconcile; it must NOT change anything.
		time.Sleep(30 * time.Second)
		c.waitPhase(name, v1alpha1.ServerRunning, 5*time.Minute)
		if got := fingerprint(); got != before {
			t.Fatalf("workload changed across the operator switch:\n before: %s\n after:  %s", before, got)
		}
		if after := c.operatorImage(); after == beforeOperator {
			t.Fatalf("the operator image did not change (%s), so the swap under test did not happen", after)
		}
		t.Logf("workload unchanged across the operator switch %s -> %s", beforeOperator, c.operatorImage())
	default: // create
		s := newServer(name, host, true)
		s.Spec.RunStrategy = v1alpha1.RunAlways
		s.Spec.IdleTimeout = nil
		c.create(s)
		c.waitPhase(name, v1alpha1.ServerRunning, startLimit)
		state := fingerprint() + "\n" + c.operatorImage()
		if err := os.WriteFile(statePath, []byte(state), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("recorded under current operator: %s", state)
	}
}
