package server

import (
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
	runtimev1 "github.com/qumine/operator/api/runtime/v1"

	"github.com/qumine/operator/job"
	"github.com/qumine/operator/kube"
	"github.com/qumine/operator/optest"
	"github.com/qumine/operator/sandbox"
)

const cacheURL = "http://downloads.cache.svc:8090"

// The policies a server has anyway open the way to the cache's Pods, and to
// nothing else. A policy of its own could be refused, left behind or taken for
// somebody else's.
func TestDownloadCacheIsolation(t *testing.T) {
	without := sandbox.NetworkOptions{EgressDenyCIDRs: sandbox.DefaultEgressDenyCIDRs}
	opts := without
	for _, name := range []string{"cache", "name.ns.svc", "user@host.cluster"} {
		if opts.SetCache(name) == nil {
			t.Errorf("accepted service %q", name)
		}
	}
	if err := opts.SetCache("downloads.cache"); err != nil || opts.CacheURL() != cacheURL {
		t.Fatal(opts.CacheURL(), err)
	}
	srv, class := optest.Server(), optest.Class()
	for name, p := range map[string][2]*networkingv1.NetworkPolicy{
		"server": {NetworkPolicy(srv, class, without), NetworkPolicy(srv, class, opts)},
		"job":    {JobNetworkPolicy(srv, without), JobNetworkPolicy(srv, opts)},
	} {
		before, rules := p[0].Spec.Egress, p[1].Spec.Egress
		if len(rules) != len(before)+1 {
			t.Fatalf("%s: %d rules, %d without the cache", name, len(rules), len(before))
		}
		rule := rules[len(rules)-1]
		if len(rule.To) != 1 || len(rule.Ports) != 1 || rule.Ports[0].Port.IntVal != 8090 || *rule.Ports[0].Protocol != corev1.ProtocolTCP ||
			rule.To[0].NamespaceSelector.MatchLabels[corev1.LabelMetadataName] != "cache" ||
			rule.To[0].PodSelector.MatchLabels["app.kubernetes.io/name"] != "qumine-cache" ||
			rule.To[0].PodSelector.MatchLabels["app.kubernetes.io/instance"] != "downloads" {
			t.Errorf("%s: the rule opens more than the cache: %+v", name, rule)
		}
	}
	if len(FilesNetworkPolicy(srv, opts).Spec.Egress) != 1 {
		t.Error("the file manager can reach the cache")
	}
}

// Whoever gets the cache's address has the label that its own policy admits, and
// nobody else has.
func TestDownloadCachePods(t *testing.T) {
	srv := optest.Server()
	srv.Spec.Bedrock = &v1alpha1.Bedrock{}
	geyser := []corev1.EnvVar{{Name: "GEYSER_BEDROCK_PORT", Value: "19132"}}
	check := job.Input{Name: "check", Namespace: srv.Namespace, Owner: srv, ServerUID: string(srv.UID), Server: srv.Name, Operation: "check-1", CheckConfig: "config"}
	for _, address := range []string{"", cacheURL} {
		a := optest.Applied()
		a.Pod.DownloadCache, a.Pod.BlueMap = address, true
		check.DownloadCache = address
		sts := StatefulSet(srv, StatefulSetInput{Applied: a, Hash: "h", BedrockEnv: geyser})
		game := sts.Spec.Template
		for name, pod := range map[string]corev1.PodTemplateSpec{"the game": game, "a check": job.Agent(check).Spec.Template} {
			if got := pod.Labels[kube.LabelDownloads] == kube.DownloadsCache; got != (address != "") {
				t.Errorf("%s with the address %q has the label: %v", name, address, got)
			}
			for _, c := range pod.Spec.Containers {
				if got := envOf(c.Env)[runtimev1.EnvDownloadCache]; got != address {
					t.Errorf("%s: container %s has the address %q, want %q", name, c.Name, got, address)
				}
			}
		}
		if len(game.Spec.Containers) != 3 {
			t.Errorf("%d containers, want the game, Geyser and the map", len(game.Spec.Containers))
		}
		// Geyser's own settings apply at once. The cache's address must not be
		// taken for one, or it would restart running servers.
		if slices.ContainsFunc(templateBedrockEnv(sts), func(e corev1.EnvVar) bool { return e.Name == runtimev1.EnvDownloadCache }) {
			t.Error("the address counts as a setting of Geyser")
		}
	}
	other := job.Agent(job.Input{Name: "restore", Namespace: srv.Namespace, Owner: srv, ServerUID: string(srv.UID), Server: srv.Name, Operation: "restore"})
	if _, ok := other.Spec.Template.Labels[kube.LabelDownloads]; ok {
		t.Error("a restore has the label")
	}
}

// A running server keeps its Pod and its policies when its class turns the cache
// on or off, and takes the change at its next start.
func TestDownloadCacheWaitsForTheNextStart(t *testing.T) {
	c := optest.NewCluster(t, indexes)
	c.Fixtures("cached", true)
	network := optest.Network
	if err := network.SetCache("downloads.cache"); err != nil {
		t.Fatal(err)
	}
	r := &Reconciler{Client: c, APIReader: c, OperatorNamespace: optest.OperatorNamespace, Agents: optest.Keyring, Events: &events.FakeRecorder{}, Network: network}
	passes := func() {
		t.Helper()
		for range 4 {
			if _, err := r.Reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key("cached")}); err != nil {
				t.Fatal(err)
			}
		}
	}
	c.MustCreate(optest.NewServer("cached", "cached"))
	passes()
	c.StartPod("cached")
	passes()
	state := func() (string, []string) {
		t.Helper()
		var l networkingv1.NetworkPolicyList
		if err := c.List(t.Context(), &l, client.InNamespace("games")); err != nil {
			t.Fatal(err)
		}
		var policies []string
		for _, p := range l.Items {
			policies = append(policies, p.Name+" "+p.ResourceVersion)
		}
		pod := c.StatefulSet("cached").Spec.Template
		return pod.Annotations[AnnotationConfigHash] + pod.Labels[kube.LabelDownloads], policies
	}
	pod, policies := state()
	if len(policies) != 3 {
		t.Errorf("%d policies, want the three of every server", len(policies))
	}
	for _, p := range []v1alpha1.DownloadCachePolicy{v1alpha1.DownloadCachePrefer, v1alpha1.DownloadCacheDisabled} {
		class := &v1alpha1.MinecraftServerClass{}
		if err := c.Get(t.Context(), client.ObjectKey{Name: "cached"}, class); err != nil {
			t.Fatal(err)
		}
		optest.Edit(c, class, func(s *v1alpha1.MinecraftServerClass) { s.Spec.Downloads = &v1alpha1.ClassDownloads{Cache: p} })
		passes()
		if nowPod, now := state(); nowPod != pod || !slices.Equal(now, policies) {
			t.Errorf("%s changed the running server or its policies", p)
		}
	}
}

// Without the setting, the applied configuration is what it was, so that the
// upgrade of the operator changes no server.
func TestDownloadCacheKeepsTheHash(t *testing.T) {
	a := optest.Applied()
	hash := a.Hash()
	a.Pod.DownloadCache = ""
	if a.Hash() != hash {
		t.Error("an empty address changes the configuration")
	}
	a.Pod.DownloadCache = cacheURL
	if a.Hash() == hash {
		t.Error("the address doesn't count as configuration")
	}
}
