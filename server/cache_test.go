package server

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
	runtimev1 "github.com/qumine/operator/api/runtime/v1"

	"github.com/qumine/operator/job"
	"github.com/qumine/operator/kube"
	"github.com/qumine/operator/optest"
	"github.com/qumine/operator/sandbox"
	"github.com/qumine/operator/workload"
)

const cacheURL = "http://downloads.cache.svc:8090"

// The address, the label and the network rule go together: whoever gets the
// cache's address may reach it, and nobody else.
func TestDownloadCachePods(t *testing.T) {
	opts := sandbox.NetworkOptions{EgressDenyCIDRs: sandbox.DefaultEgressDenyCIDRs}
	for _, name := range []string{"cache", "name.ns.svc", "user@host.cluster"} {
		if opts.SetCache(name) == nil {
			t.Errorf("accepted service %q", name)
		}
	}
	if err := opts.SetCache("downloads.cache"); err != nil || opts.CacheURL() != cacheURL {
		t.Fatal(opts.CacheURL(), err)
	}
	srv := optest.Server()
	srv.Spec.Bedrock = &v1alpha1.Bedrock{}
	policy := CacheNetworkPolicy(srv, opts)
	selector, err := metav1.LabelSelectorAsSelector(&policy.Spec.PodSelector)
	if err != nil {
		t.Fatal(err)
	}
	if e := policy.Spec.Egress; len(e) != 1 || len(e[0].To) != 1 || len(e[0].Ports) != 1 || e[0].Ports[0].Port.IntVal != 8090 ||
		e[0].To[0].NamespaceSelector.MatchLabels[corev1.LabelMetadataName] != "cache" || e[0].To[0].PodSelector.MatchLabels["app.kubernetes.io/name"] != "qumine-cache" ||
		e[0].To[0].PodSelector.MatchLabels["app.kubernetes.io/instance"] != "downloads" || !slices.Equal(policy.Spec.PolicyTypes, []networkingv1.PolicyType{networkingv1.PolicyTypeEgress}) {
		t.Errorf("the rule opens more than the cache: %+v", policy.Spec)
	}
	geyser := []corev1.EnvVar{{Name: "GEYSER_BEDROCK_PORT", Value: "19132"}}
	check := job.Input{Name: "check", Namespace: srv.Namespace, Owner: srv, ServerUID: string(srv.UID), Server: srv.Name, Operation: "check-1", CheckConfig: "config"}
	for _, address := range []string{"", cacheURL} {
		a := optest.Applied()
		a.Pod.DownloadCache, a.Pod.BlueMap = address, true
		check.DownloadCache = address
		game := StatefulSet(srv, StatefulSetInput{Applied: a, Hash: "h", BedrockEnv: geyser}).Spec.Template
		checks := job.Agent(check).Spec.Template
		for name, pod := range map[string]corev1.PodTemplateSpec{"the game": game, "a check": checks} {
			if got := selector.Matches(labelSet(pod.Labels)); got != (address != "") {
				t.Errorf("%s with the address %q may reach the cache: %v", name, address, got)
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
		if slices.ContainsFunc(templateBedrockEnv(StatefulSet(srv, StatefulSetInput{Applied: a, Hash: "h", BedrockEnv: geyser})), func(e corev1.EnvVar) bool { return e.Name == runtimev1.EnvDownloadCache }) {
			t.Error("the address counts as a setting of Geyser")
		}
	}
	other := job.Agent(job.Input{Name: "restore", Namespace: srv.Namespace, Owner: srv, ServerUID: string(srv.UID), Server: srv.Name, Operation: "restore"})
	if selector.Matches(labelSet(other.Spec.Template.Labels)) || selector.Matches(labelSet(workload.Selector(srv))) {
		t.Error("a restore, or a server from before, may reach the cache")
	}
}

type labelSet map[string]string

func (l labelSet) Has(k string) bool              { _, ok := l[k]; return ok }
func (l labelSet) Get(k string) string            { return l[k] }
func (l labelSet) Lookup(k string) (string, bool) { v, ok := l[k]; return v, ok }

// A running server keeps its Pod when its class turns the cache on or off, and
// takes the change at its next start. The rule comes and goes at once.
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
	srv := c.Server("cached")
	before := c.StatefulSet("cached").Spec.Template
	rule := func() bool {
		t.Helper()
		found, err := kube.Get(t.Context(), c, client.ObjectKey{Namespace: "games", Name: PolicyName(srv, "cache")}, &networkingv1.NetworkPolicy{})
		if err != nil {
			t.Fatal(err)
		}
		return found
	}
	if rule() || before.Labels[kube.LabelDownloads] != "" {
		t.Fatal("a class without the setting uses the cache")
	}
	c.StartPod("cached")
	passes()
	set := func(p v1alpha1.DownloadCachePolicy) {
		t.Helper()
		class := &v1alpha1.MinecraftServerClass{}
		if err := c.Get(t.Context(), client.ObjectKey{Name: "cached"}, class); err != nil {
			t.Fatal(err)
		}
		optest.Edit(c, class, func(s *v1alpha1.MinecraftServerClass) { s.Spec.Downloads = &v1alpha1.ClassDownloads{Cache: p} })
		passes()
	}
	for _, p := range []v1alpha1.DownloadCachePolicy{v1alpha1.DownloadCachePrefer, v1alpha1.DownloadCacheDisabled} {
		set(p)
		now := c.StatefulSet("cached").Spec.Template
		if now.Annotations[AnnotationConfigHash] != before.Annotations[AnnotationConfigHash] || now.Labels[kube.LabelDownloads] != "" {
			t.Errorf("%s changed the Pod of a running server", p)
		}
		if rule() != (p == v1alpha1.DownloadCachePrefer) {
			t.Errorf("%s: the rule is there: %v", p, rule())
		}
	}
}

// refusesCache refuses the cache's NetworkPolicy, as an admission policy might.
type refusesCache struct{ client.Client }

func (r refusesCache) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if strings.Contains(obj.GetName(), ".cache.") {
		return errors.New("refused")
	}
	return r.Client.Create(ctx, obj, opts...)
}

// A server starts without the cache if its rule can't be applied.
func TestDownloadCacheNeverStopsAStart(t *testing.T) {
	c := optest.NewCluster(t, indexes)
	c.Fixtures("cached", true)
	class := &v1alpha1.MinecraftServerClass{}
	if err := c.Get(t.Context(), client.ObjectKey{Name: "cached"}, class); err != nil {
		t.Fatal(err)
	}
	optest.Edit(c, class, func(s *v1alpha1.MinecraftServerClass) {
		s.Spec.Downloads = &v1alpha1.ClassDownloads{Cache: v1alpha1.DownloadCachePrefer}
	})
	network := optest.Network
	if err := network.SetCache("downloads.cache"); err != nil {
		t.Fatal(err)
	}
	r := &Reconciler{Client: refusesCache{c}, APIReader: c, OperatorNamespace: optest.OperatorNamespace, Agents: optest.Keyring, Events: &events.FakeRecorder{}, Network: network}
	c.MustCreate(optest.NewServer("cached", "cached"))
	for range 4 {
		if _, err := r.Reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key("cached")}); err != nil {
			t.Fatal(err)
		}
	}
	sts := c.StatefulSet("cached")
	if *sts.Spec.Replicas != 1 || sts.Spec.Template.Labels[kube.LabelDownloads] != kube.DownloadsCache {
		t.Errorf("%d replicas, labels %v", *sts.Spec.Replicas, sts.Spec.Template.Labels)
	}
	if c.Exists(client.ObjectKey{Namespace: "games", Name: PolicyName(c.Server("cached"), "cache")}, &networkingv1.NetworkPolicy{}) {
		t.Error("the rule was applied after all, so this shows nothing")
	}
}

// A server that doesn't use the cache gets no rule for it, whatever its class
// says, and nobody else's policy is taken over or deleted.
func TestDownloadCachePolicyIsTheServersOwn(t *testing.T) {
	c := optest.NewCluster(t, indexes)
	c.Fixtures("cached", true)
	class := &v1alpha1.MinecraftServerClass{}
	if err := c.Get(t.Context(), client.ObjectKey{Name: "cached"}, class); err != nil {
		t.Fatal(err)
	}
	prefer := func(p v1alpha1.DownloadCachePolicy) {
		optest.Edit(c, class, func(s *v1alpha1.MinecraftServerClass) { s.Spec.Downloads = &v1alpha1.ClassDownloads{Cache: p} })
	}
	prefer(v1alpha1.DownloadCachePrefer)
	network := optest.Network
	if err := network.SetCache("downloads.cache"); err != nil {
		t.Fatal(err)
	}
	r := &Reconciler{Client: c, APIReader: c, OperatorNamespace: optest.OperatorNamespace, Agents: optest.Keyring, Events: &events.FakeRecorder{}, Network: network,
		DownloadProxy: "https://strict.example"}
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
	key := client.ObjectKey{Namespace: "games", Name: PolicyName(c.Server("cached"), "cache")}
	if c.Exists(key, &networkingv1.NetworkPolicy{}) {
		t.Error("a server with a strict proxy has a rule for the cache")
	}
	theirs := &networkingv1.NetworkPolicy{Namespace: key.Namespace, Name: key.Name, Labels: map[string]string{"owner": "somebody"}}
	c.MustCreate(theirs)
	r.DownloadProxy = ""
	passes()
	prefer(v1alpha1.DownloadCacheDisabled)
	passes()
	got := &networkingv1.NetworkPolicy{}
	if err := c.Get(t.Context(), key, got); err != nil || got.UID != theirs.UID || len(got.OwnerReferences) != 0 || len(got.Spec.Egress) != 0 {
		t.Errorf("somebody else's policy is now %+v, %v", got, err)
	}
}

// The Job that checks a recovery is started before converge, and may reach the
// cache all the same.
func TestDownloadCacheDuringRecovery(t *testing.T) {
	c := optest.NewCluster(t, indexes)
	c.Fixtures("cached", true)
	network := optest.Network
	if err := network.SetCache("downloads.cache"); err != nil {
		t.Fatal(err)
	}
	r := &Reconciler{Client: c, APIReader: c, OperatorNamespace: optest.OperatorNamespace, Agents: optest.Keyring, Events: &events.FakeRecorder{}, Network: network}
	c.MustCreate(optest.NewServer("cached", "cached"))
	pass := func() {
		t.Helper()
		if _, err := r.Reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key("cached")}); err != nil {
			t.Fatal(err)
		}
	}
	for range 4 {
		pass()
	}
	class := &v1alpha1.MinecraftServerClass{}
	if err := c.Get(t.Context(), client.ObjectKey{Name: "cached"}, class); err != nil {
		t.Fatal(err)
	}
	optest.Edit(c, class, func(s *v1alpha1.MinecraftServerClass) {
		s.Spec.Downloads = &v1alpha1.ClassDownloads{Cache: v1alpha1.DownloadCachePrefer}
	})
	optest.Edit(c, c.Server("cached"), func(s *v1alpha1.MinecraftServer) {
		s.Spec.RunStrategy = v1alpha1.RunStopped
		s.Spec.Recovery = &v1alpha1.RecoveryRequest{Name: "again", NewWorld: true}
		s.Spec.Addons = []v1alpha1.Addon{{Kind: v1alpha1.AddonPlugin, Name: "example", URL: "https://example.org/a.jar", Checksum: v1alpha1.Checksum("sha256:" + strings.Repeat("ab", 32))}}
	})
	pass()
	var jobs batchv1.JobList
	if err := c.List(t.Context(), &jobs, client.InNamespace("games")); err != nil {
		t.Fatal(err)
	}
	checks := 0
	for _, j := range jobs.Items {
		if j.Spec.Template.Labels[kube.LabelDownloads] == kube.DownloadsCache {
			checks++
		}
	}
	if checks != 1 {
		t.Fatalf("%d checks use the cache", checks)
	}
	if !c.Exists(client.ObjectKey{Namespace: "games", Name: PolicyName(c.Server("cached"), "cache")}, &networkingv1.NetworkPolicy{}) {
		t.Error("the check has the cache's address without the rule")
	}
}

// policyQuota refuses NetworkPolicies past max, as a ResourceQuota does.
type policyQuota struct {
	client.Client
	c   *optest.Cluster
	max *int
}

func (q policyQuota) full(ctx context.Context, name string) error {
	var l networkingv1.NetworkPolicyList
	if err := q.c.List(ctx, &l, client.InNamespace("games")); err != nil {
		return err
	}
	exists := slices.ContainsFunc(l.Items, func(p networkingv1.NetworkPolicy) bool { return p.Name == name })
	if exists || len(l.Items) < *q.max {
		return nil
	}
	return apierrors.NewForbidden(networkingv1.Resource("networkpolicies"), name, errors.New("exceeded quota"))
}

func (q policyQuota) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if _, ok := obj.(*networkingv1.NetworkPolicy); ok {
		if err := q.full(ctx, obj.GetName()); err != nil {
			return err
		}
	}
	return q.Client.Create(ctx, obj, opts...)
}

func (q policyQuota) Apply(ctx context.Context, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
	if o, ok := obj.(interface {
		GetKind() string
		GetName() string
	}); ok && o.GetKind() == "NetworkPolicy" {
		if err := q.full(ctx, o.GetName()); err != nil {
			return err
		}
	}
	return q.Client.Apply(ctx, obj, opts...)
}

// The way to the cache never takes the place of a policy the server needs, not
// at its first start and not when one of them is missing later.
func TestDownloadCacheLeavesTheQuota(t *testing.T) {
	c := optest.NewCluster(t, indexes)
	c.Fixtures("cached", true)
	class := &v1alpha1.MinecraftServerClass{}
	if err := c.Get(t.Context(), client.ObjectKey{Name: "cached"}, class); err != nil {
		t.Fatal(err)
	}
	optest.Edit(c, class, func(s *v1alpha1.MinecraftServerClass) {
		s.Spec.Downloads = &v1alpha1.ClassDownloads{Cache: v1alpha1.DownloadCachePrefer}
	})
	network := optest.Network
	if err := network.SetCache("downloads.cache"); err != nil {
		t.Fatal(err)
	}
	places := 3
	r := &Reconciler{Client: policyQuota{c, c, &places}, APIReader: c, OperatorNamespace: optest.OperatorNamespace, Agents: optest.Keyring, Events: &events.FakeRecorder{}, Network: network}
	c.MustCreate(optest.NewServer("cached", "cached"))
	has := func(component string) bool {
		return c.Exists(client.ObjectKey{Namespace: "games", Name: PolicyName(c.Server("cached"), component)}, &networkingv1.NetworkPolicy{})
	}
	passes := func(n int) (err error) {
		for range n {
			_, err = r.Reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key("cached")})
		}
		return err
	}
	// Not even one pass may fail for the cache.
	for range 4 {
		if err := passes(1); err != nil {
			t.Fatal(err)
		}
	}
	if got := *c.StatefulSet("cached").Spec.Replicas; got != 1 || has("cache") || !has("server") || !has("job") || !has("files") {
		t.Errorf("%d replicas, cache %v, server %v, job %v, files %v", got, has("cache"), has("server"), has("job"), has("files"))
	}
	places = 4
	if err := passes(1); err != nil || !has("cache") {
		t.Errorf("with room for it, the way is open: %v, %v", has("cache"), err)
	}
	// The quota shrinks, and somebody deletes a policy the server needs.
	places = 3
	c.MustDelete(&networkingv1.NetworkPolicy{Namespace: "games", Name: PolicyName(c.Server("cached"), "files")})
	if err := passes(3); err != nil || !has("files") || has("cache") {
		t.Errorf("files %v, cache %v, %v", has("files"), has("cache"), err)
	}
}

// somebodyFirst creates a policy of the same name just before the operator does.
type somebodyFirst struct {
	client.Client
	c *optest.Cluster
}

func (s somebodyFirst) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if _, ok := obj.(*networkingv1.NetworkPolicy); ok && !s.c.Exists(client.ObjectKeyFromObject(obj), &networkingv1.NetworkPolicy{}) {
		s.c.MustCreate(&networkingv1.NetworkPolicy{Namespace: obj.GetNamespace(), Name: obj.GetName(), Labels: map[string]string{"owner": "somebody"}})
	}
	return s.Client.Create(ctx, obj, opts...)
}

// Nobody's policy is taken over in the moment between looking and writing.
func TestDownloadCachePolicyRace(t *testing.T) {
	c := optest.NewCluster(t, indexes)
	network := optest.Network
	if err := network.SetCache("downloads.cache"); err != nil {
		t.Fatal(err)
	}
	r := &Reconciler{Client: somebodyFirst{c, c}, APIReader: c, Network: network}
	c.Fixtures("cached", true)
	srv := optest.NewServer("cached", "cached")
	c.MustCreate(srv)
	for range 2 {
		if err := r.applyCachePolicy(t.Context(), srv); err == nil {
			t.Error("the policy was taken over")
		}
	}
	got := &networkingv1.NetworkPolicy{}
	if err := c.Get(t.Context(), client.ObjectKey{Namespace: "games", Name: PolicyName(srv, "cache")}, got); err != nil || len(got.OwnerReferences) != 0 || len(got.Spec.Egress) != 0 {
		t.Errorf("somebody's policy is now %+v, %v", got, err)
	}
}

// Turning the cache off closes the way also while a recovery holds the server.
func TestDownloadCacheClosesDuringRecovery(t *testing.T) {
	c := optest.NewCluster(t, indexes)
	c.Fixtures("cached", true)
	network := optest.Network
	if err := network.SetCache("downloads.cache"); err != nil {
		t.Fatal(err)
	}
	r := &Reconciler{Client: c, APIReader: c, OperatorNamespace: optest.OperatorNamespace, Agents: optest.Keyring, Events: &events.FakeRecorder{}, Network: network}
	pass := func() {
		t.Helper()
		for range 4 {
			if _, err := r.Reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key("cached")}); err != nil {
				t.Fatal(err)
			}
		}
	}
	class := &v1alpha1.MinecraftServerClass{}
	if err := c.Get(t.Context(), client.ObjectKey{Name: "cached"}, class); err != nil {
		t.Fatal(err)
	}
	prefer := func(p v1alpha1.DownloadCachePolicy) {
		optest.Edit(c, class, func(s *v1alpha1.MinecraftServerClass) { s.Spec.Downloads = &v1alpha1.ClassDownloads{Cache: p} })
	}
	prefer(v1alpha1.DownloadCachePrefer)
	c.MustCreate(optest.NewServer("cached", "cached"))
	pass()
	key := client.ObjectKey{Namespace: "games", Name: PolicyName(c.Server("cached"), "cache")}
	if !c.Exists(key, &networkingv1.NetworkPolicy{}) {
		t.Fatal("no way to the cache")
	}
	// It can't be done, so the server stays held.
	optest.Edit(c, c.Server("cached"), func(s *v1alpha1.MinecraftServer) {
		s.Spec.Recovery = &v1alpha1.RecoveryRequest{Name: "again", Backup: &v1alpha1.LocalBackupReference{Name: "none", UID: "none"}}
	})
	pass()
	prefer(v1alpha1.DownloadCacheDisabled)
	pass()
	if c.Exists(key, &networkingv1.NetworkPolicy{}) {
		t.Error("the way to the cache stays open during a recovery")
	}
}

// It closes too when the class is gone, or the operator no longer has a cache.
func TestDownloadCacheClosesWithoutClass(t *testing.T) {
	c := optest.NewCluster(t, indexes)
	c.Fixtures("cached", true)
	network := optest.Network
	if err := network.SetCache("downloads.cache"); err != nil {
		t.Fatal(err)
	}
	r := &Reconciler{Client: c, APIReader: c, OperatorNamespace: optest.OperatorNamespace, Agents: optest.Keyring, Events: &events.FakeRecorder{}, Network: network}
	class := &v1alpha1.MinecraftServerClass{}
	if err := c.Get(t.Context(), client.ObjectKey{Name: "cached"}, class); err != nil {
		t.Fatal(err)
	}
	optest.Edit(c, class, func(s *v1alpha1.MinecraftServerClass) {
		s.Spec.Downloads = &v1alpha1.ClassDownloads{Cache: v1alpha1.DownloadCachePrefer}
	})
	c.MustCreate(optest.NewServer("cached", "cached"))
	pass := func() {
		t.Helper()
		for range 4 {
			if _, err := r.Reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key("cached")}); err != nil {
				t.Fatal(err)
			}
		}
	}
	pass()
	key := client.ObjectKey{Namespace: "games", Name: PolicyName(c.Server("cached"), "cache")}
	if !c.Exists(key, &networkingv1.NetworkPolicy{}) {
		t.Fatal("no way to the cache")
	}
	c.MustDelete(class)
	pass()
	if c.Exists(key, &networkingv1.NetworkPolicy{}) {
		t.Error("the way to the cache outlives the class")
	}
}

// givesAway takes the server's name off its policy just before the operator
// writes it.
type givesAway struct {
	client.Client
	c *optest.Cluster
	t *testing.T
}

func (g givesAway) Apply(ctx context.Context, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
	if o, ok := obj.(interface{ GetName() string }); ok && strings.Contains(o.GetName(), ".cache.") {
		np := &networkingv1.NetworkPolicy{}
		if err := g.c.Get(ctx, client.ObjectKey{Namespace: "games", Name: o.GetName()}, np); err != nil {
			g.t.Fatal(err)
		}
		if len(np.OwnerReferences) != 0 {
			optest.Edit(g.c, np, func(np *networkingv1.NetworkPolicy) { np.OwnerReferences = nil })
		}
	}
	return g.Client.Apply(ctx, obj, opts...)
}

// A policy that somebody took for themselves isn't taken back.
func TestDownloadCachePolicyGivenAway(t *testing.T) {
	c := optest.NewCluster(t, indexes)
	network := optest.Network
	if err := network.SetCache("downloads.cache"); err != nil {
		t.Fatal(err)
	}
	c.Fixtures("cached", true)
	srv := optest.NewServer("cached", "cached")
	c.MustCreate(srv)
	if err := (&Reconciler{Client: c, APIReader: c, Network: network}).applyCachePolicy(t.Context(), srv); err != nil {
		t.Fatal(err)
	}
	if err := network.SetCache("other.cache"); err != nil {
		t.Fatal(err)
	}
	r := &Reconciler{Client: givesAway{c, c, t}, APIReader: c, Network: network}
	if err := r.applyCachePolicy(t.Context(), srv); err == nil {
		t.Error("the policy was taken back")
	}
	got := &networkingv1.NetworkPolicy{}
	if err := c.Get(t.Context(), client.ObjectKey{Namespace: "games", Name: PolicyName(srv, "cache")}, got); err != nil || len(got.OwnerReferences) != 0 {
		t.Errorf("the policy is now %+v, %v", got.OwnerReferences, err)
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
