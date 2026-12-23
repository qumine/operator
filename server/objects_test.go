package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	gatewayv1alpha1 "github.com/qumine/operator/api/gateway/v1alpha1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
	runtimev1 "github.com/qumine/operator/api/runtime/v1"

	"github.com/qumine/operator/job"
	"github.com/qumine/operator/optest"
	"github.com/qumine/operator/resolve"
	"github.com/qumine/operator/sandbox"
	"github.com/qumine/operator/workload"
)

func TestStatefulSet(t *testing.T) {
	srv := optest.Server()
	sts := StatefulSet(srv, StatefulSetInput{Applied: optest.Applied(), Hash: "abc123", Replicas: 1})
	pod := sts.Spec.Template.Spec
	if sts.Spec.Selector.MatchLabels[v1alpha1.LabelServerUID] != string(srv.UID) {
		t.Error("the selector must pin the server UID")
	}
	if f := pod.Containers[0].StartupProbe.FailureThreshold; f != 61 {
		t.Errorf("startup probe allows %d failures, want 61 (605s rounded up to 10s periods)", f)
	}
	var cfg string
	for _, v := range pod.Volumes {
		if v.Name == "config" {
			cfg = v.ConfigMap.Name
		}
	}
	if cfg != "srv-config-abc123" || sts.Spec.Template.Annotations[AnnotationConfigHash] != "abc123" {
		t.Errorf("the template must reference the hashed config, got %q", cfg)
	}
}

// Every Pod that runs plugin, mod or archive code runs without API
// credentials or privileges.
func TestPodsAreRestricted(t *testing.T) {
	srv := optest.Server()
	srv.Status.Runtime = &v1alpha1.RuntimeStatus{Image: "ghcr.io/qumine/runtime@sha256:abc"}
	b := &v1alpha1.MinecraftBackup{Name: "b", Namespace: "games", UID: "u"}
	files := workload.FilesPod(srv, "srv-data", &corev1.PodSpec{})
	if files.Labels[v1alpha1.LabelServerName] != "" {
		t.Error("the server Service must not select the files Pod")
	}
	server := StatefulSetInput{Applied: optest.Applied(), Hash: "h"}
	withGeyser := server
	withGeyser.BedrockEnv = bedrockPodFor(withBedrock(), optest.Class(), nil).env
	agent := job.Agent(job.Input{Name: "j", Namespace: "games", Owner: b,
		OwnerKind: v1alpha1.SchemeGroupVersion.WithKind("MinecraftBackup")})
	for _, tt := range []struct {
		name       string
		pod        corev1.PodSpec
		wantGeyser bool
	}{
		{"server", StatefulSet(srv, server).Spec.Template.Spec, false},
		{"server with Geyser", StatefulSet(srv, withGeyser).Spec.Template.Spec, true},
		{"job", agent.Spec.Template.Spec, false},
		{"files", files.Spec, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			pod := tt.pod
			if ptr.Deref(pod.AutomountServiceAccountToken, true) {
				t.Error("automountServiceAccountToken must be false")
			}
			if ptr.Deref(pod.EnableServiceLinks, true) {
				t.Error("enableServiceLinks must be false")
			}
			sc := pod.SecurityContext
			if sc == nil || !ptr.Deref(sc.RunAsNonRoot, false) {
				t.Error("runAsNonRoot must be true")
			}
			if sc == nil || sc.SeccompProfile == nil || sc.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
				t.Error("seccompProfile.type must be RuntimeDefault")
			}
			if len(pod.Containers) == 0 {
				t.Fatal("expected at least one container")
			}
			hasGeyser := slices.ContainsFunc(pod.Containers, func(c corev1.Container) bool { return c.Name == "geyser" })
			if hasGeyser != tt.wantGeyser || (hasGeyser && len(pod.Containers) < 2) {
				t.Fatalf("expected Geyser sidecar present=%t, got %d containers with Geyser present=%t", tt.wantGeyser, len(pod.Containers), hasGeyser)
			}
			for _, container := range slices.Concat(pod.InitContainers, pod.Containers) {
				c := container.SecurityContext
				if c == nil {
					t.Errorf("%s has no securityContext", container.Name)
					continue
				}
				if ptr.Deref(c.AllowPrivilegeEscalation, true) {
					t.Errorf("%s must set allowPrivilegeEscalation to false", container.Name)
				}
				if !ptr.Deref(c.ReadOnlyRootFilesystem, false) {
					t.Errorf("%s must set readOnlyRootFilesystem to true", container.Name)
				}
				if c.Capabilities == nil || !slices.Contains(c.Capabilities.Drop, "ALL") || len(c.Capabilities.Add) != 0 {
					t.Errorf("%s must drop all capabilities and add none", container.Name)
				}
			}
		})
	}
}

// Who reaches the game and agent ports, and where server, Job and files
// Pods may connect.
func TestNetworkPolicies(t *testing.T) {
	opts := sandbox.NetworkOptions{OperatorNamespace: "qumine-system", OperatorPodLabels: map[string]string{"app.kubernetes.io/name": "qumine-operator"},
		DNSNamespace: "kube-system", DNSPodLabels: map[string]string{"k8s-app": "kube-dns"},
		EgressDenyCIDRs: sandbox.DefaultEgressDenyCIDRs, EgressAllowCIDRs: []string{"10.1.2.3/32"}}
	gateway, service, none, unrestricted := optest.Class(), optest.Class(), optest.Class(), optest.Class()
	service.Spec.Exposure = &v1alpha1.Exposure{Service: &v1alpha1.ExposureService{Type: corev1.ServiceTypeLoadBalancer}}
	none.Spec.Exposure = nil
	unrestricted.Spec.Network = &v1alpha1.ClassNetwork{Egress: v1alpha1.EgressUnrestricted}
	namespace := func(ns string) *metav1.LabelSelector {
		return &metav1.LabelSelector{MatchLabels: map[string]string{corev1.LabelMetadataName: ns}}
	}
	operator := []networkingv1.NetworkPolicyPeer{{NamespaceSelector: namespace("qumine-system"),
		PodSelector: &metav1.LabelSelector{MatchLabels: opts.OperatorPodLabels}}}
	gatewayPods := []networkingv1.NetworkPolicyPeer{{NamespaceSelector: namespace("qumine-system"),
		PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{gatewayNameLabel: "minecraft"}}}}
	tests := []struct {
		name     string
		policy   *networkingv1.NetworkPolicy
		gameFrom []networkingv1.NetworkPolicyPeer // nil: from anywhere
		agent    bool                             // the operator reaches the agent port
		egress   string
	}{
		{"gateway exposure", NetworkPolicy(optest.Server(), gateway, opts), gatewayPods, true, "public"},
		{"Service exposure", NetworkPolicy(optest.Server(), service, opts), nil, true, "public"},
		{"no exposure", NetworkPolicy(optest.Server(), none, opts), []networkingv1.NetworkPolicyPeer{{NamespaceSelector: namespace("games"),
			PodSelector: &metav1.LabelSelector{}}}, true, "public"},
		{"Unrestricted egress", NetworkPolicy(optest.Server(), unrestricted, opts), gatewayPods, true, "all"},
		{"Jobs", JobNetworkPolicy(optest.Server(), opts), nil, false, "public"},
		{"the files Pod", FilesNetworkPolicy(optest.Server(), opts), nil, true, "dns"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			np := tt.policy
			ingress := np.Spec.Ingress
			if tt.agent {
				if last := ingress[len(ingress)-1]; !reflect.DeepEqual(last.From, operator) || last.Ports[0].Port.IntVal != runtimev1.AgentPort {
					t.Errorf("only the operator may reach the agent port: %+v", last)
				}
				ingress = ingress[:len(ingress)-1]
			}
			switch {
			case tt.name == "Jobs" || tt.name == "the files Pod":
				if len(ingress) != 0 {
					t.Errorf("no other ingress: %+v", ingress)
				}
			case len(ingress) != 1 || !reflect.DeepEqual(ingress[0].From, tt.gameFrom):
				t.Errorf("game port ingress = %+v, want from %+v", ingress, tt.gameFrom)
			}
			egress := np.Spec.Egress
			switch tt.egress {
			case "all":
				if len(egress) != 1 || len(egress[0].To) != 0 {
					t.Errorf("Unrestricted egress allows everything: %+v", egress)
				}
			case "dns":
				if len(egress) != 1 || egress[0].Ports[0].Port.IntVal != 53 {
					t.Errorf("egress must be DNS only: %+v", egress)
				}
				moved := opts
				moved.DNSPort = 1053
				for _, p := range FilesNetworkPolicy(optest.Server(), moved).Spec.Egress[0].Ports {
					if p.Port.IntVal != 1053 {
						t.Errorf("DNS egress must follow the DNS Pods' port: %+v", p)
					}
				}
			case "public":
				public := egress[1].To
				v4, v6 := public[0].IPBlock, public[1].IPBlock
				if v4.CIDR != "0.0.0.0/0" || !slices.Contains(v4.Except, "10.0.0.0/8") || slices.Contains(v4.Except, "fc00::/7") ||
					v6.CIDR != "::/0" || !slices.Contains(v6.Except, "fc00::/7") {
					t.Errorf("egress must be public-only, each family with its own exceptions: %+v %+v", v4, v6)
				}
				if allow := public[2].IPBlock; allow.CIDR != "10.1.2.3/32" || len(allow.Except) != 0 {
					t.Errorf("an allowed CIDR is its own peer without exceptions: %+v", allow)
				}
			}
		})
	}
}

func TestRouteMessages(t *testing.T) {
	srv, class := optest.Server(), optest.Class()
	if r := Route(srv, class, []string{"a.example.com"}, gatewayv1alpha1.ProxyProtocolNone, RouteOptions{State: RouteStarting, HoldTimeout: time.Minute}); r.Spec.Unavailable.HoldTimeout == nil {
		t.Error("players who join a starting server are held")
	}
	class.Spec.Messages = &v1alpha1.ClassMessages{Stopped: &v1alpha1.StateMessage{MOTD: "Down for the night"}}
	r := Route(srv, class, []string{"a.example.com"}, gatewayv1alpha1.ProxyProtocolNone, RouteOptions{State: RouteStopped, Drain: true, HoldTimeout: time.Minute})
	if r.Spec.Unavailable.HoldTimeout != nil {
		t.Error("players are never held for a stopped server")
	}
	if r.Spec.Unavailable.MOTD != "Down for the night" || r.Spec.Unavailable.DisconnectMessage != gatewayv1alpha1.Message(defaultStopped.DisconnectMessage) {
		t.Errorf("stopped route uses the class message with the default as fallback: %+v", r.Spec.Unavailable)
	}

	srv.Spec.StoppedMessage = &v1alpha1.StateMessage{MOTD: "Maintenance", DisconnectMessage: "Back on Sunday."}
	r = Route(srv, class, []string{"a.example.com"}, gatewayv1alpha1.ProxyProtocolNone, RouteOptions{State: RouteStopped, Drain: true})
	if r.Spec.Unavailable.MOTD != "Maintenance" || r.Spec.Unavailable.DisconnectMessage != "Back on Sunday." {
		t.Errorf("the server's stopped message wins: %+v", r.Spec.Unavailable)
	}
}

// A sleeping server that joining doesn't wake never says that it does, and
// never keeps a player waiting for it.
func TestSleepingRouteWithoutWakeOnJoin(t *testing.T) {
	srv, class := withBedrock(), bedrockClass()
	class.Spec.Exposure.Gateway.BedrockWakePolicy = "OnJoin"
	opts := RouteOptions{State: RouteSleeping, Drain: true, HoldTimeout: time.Minute}
	u := unavailable(srv, class, opts, true)
	if u.WakeOnJoin || u.HoldTimeout != nil || u.BedrockWakePolicy != "" || u.MOTD != gatewayv1alpha1.MOTD(defaultAsleep.MOTD) ||
		u.DisconnectMessage != gatewayv1alpha1.Message(defaultAsleep.DisconnectMessage) {
		t.Errorf("asleep until requested: %+v", u)
	}
	srv.Spec.Messages = &v1alpha1.ClassMessages{Sleeping: &v1alpha1.StateMessage{DisconnectMessage: "Ask in chat."}}
	if u = unavailable(srv, class, opts, true); u.DisconnectMessage != "Ask in chat." || u.MOTD != gatewayv1alpha1.MOTD(defaultAsleep.MOTD) {
		t.Errorf("the server's own message: %+v", u)
	}
	opts.WakeOnJoin = true
	if u = unavailable(srv, class, opts, true); !u.WakeOnJoin || u.HoldTimeout == nil || u.BedrockWakePolicy != "OnJoin" || u.MOTD != gatewayv1alpha1.MOTD(defaultSleeping.MOTD) {
		t.Errorf("asleep until someone joins: %+v", u)
	}
}

func TestWorldMessageInheritsClassRetry(t *testing.T) {
	srv, class := optest.Server(), optest.Class()
	class.Spec.Messages = &v1alpha1.ClassMessages{Updating: &v1alpha1.StateMessage{MOTD: "Updating", DisconnectMessage: "Retry after lunch."}}
	srv.Spec.Messages = &v1alpha1.ClassMessages{Updating: &v1alpha1.StateMessage{MOTD: "Updating survival"}}
	u := unavailable(srv, class, RouteOptions{State: RouteUpdating, HoldTimeout: time.Minute}, false)
	if u.MOTD != "Updating survival" || u.DisconnectMessage != "Retry after lunch." || u.HoldTimeout == nil {
		t.Fatalf("update response = %+v", u)
	}
}

func TestCABundleIsTrustedAlongsideSystemRoots(t *testing.T) {
	a := optest.Applied()
	a.Pod.CABundle = sandbox.CABundleName
	c := StatefulSet(optest.Server(), StatefulSetInput{Applied: a, Hash: "h", Replicas: 1}).Spec.Template.Spec.Containers[0]
	found := false
	for _, e := range c.Env {
		if e.Name == "SSL_CERT_DIR" && e.Value == sandbox.CADir+":/etc/ssl/certs" {
			found = true
		}
	}
	if !found {
		t.Errorf("SSL_CERT_DIR must list the bundle and the system directory: %+v", c.Env)
	}
}

// The largest server the API admits must render configuration that fits a
// ConfigMap (1 MiB) with headroom, or it can never start. Every list and
// string is at its API limit, in U+2028 where the API admits it (6 bytes in
// JSON even without HTML escaping); names and URLs are ASCII by pattern.
func TestLargestServerFitsAConfigMap(t *testing.T) {
	const costly = "\u2028"
	srv := optest.Server()
	s := &srv.Spec
	s.EULA = &v1alpha1.EULA{Accepted: true}
	s.Software = v1alpha1.Software{Type: v1alpha1.SoftwarePaper, Version: "1.21.4"}
	s.Game = &v1alpha1.GameSettings{MOTD: new(v1alpha1.MOTD(strings.Repeat(costly, 255) + "\n" + strings.Repeat(costly, 256)))}
	for i := range 64 {
		s.Properties = append(s.Properties, v1alpha1.ServerProperty{Name: fmt.Sprintf("custom.key-%053d", i), Value: strings.Repeat(costly, 512)})
	}
	for i := range 128 {
		url := fmt.Sprintf("https://cdn.example.com/%04d/?", i)
		s.Addons = append(s.Addons, v1alpha1.Addon{Name: fmt.Sprintf("addon-%058d", i), Kind: v1alpha1.AddonDatapack,
			URL: v1alpha1.HTTPSURL(url + strings.Repeat("&", 768-len(url))), Checksum: v1alpha1.Checksum("sha512:" + strings.Repeat("b", 128))})
	}
	s.JVM = &v1alpha1.JVM{}
	for i := range 32 {
		s.JVM.SystemProperties = append(s.JVM.SystemProperties, v1alpha1.SystemProperty{Name: fmt.Sprintf("plugin.flag%0117d", i), Value: strings.Repeat(costly, 256)})
	}
	s.Bootstrap = &v1alpha1.DataSource{NewWorld: &v1alpha1.NewWorld{Seed: strings.Repeat(costly, 64), GeneratorSettings: strings.Repeat(costly, 8192)}}
	s.Access = &v1alpha1.Access{Allowlist: &v1alpha1.Allowlist{Enabled: true}}
	for i := range 256 {
		s.Access.Allowlist.Players = append(s.Access.Allowlist.Players, v1alpha1.Player{
			Name: v1alpha1.PlayerName(fmt.Sprintf("player_%09d", i)), UUID: fmt.Sprintf("00000000-0000-4000-8000-%012d", i)})
	}
	for i := range 64 {
		s.Access.Operators = append(s.Access.Operators, v1alpha1.ServerOperator{
			Name: v1alpha1.PlayerName(fmt.Sprintf("operator_%07d", i)), UUID: fmt.Sprintf("00000000-0000-4000-9000-%012d", i)})
	}
	class := optest.Class()
	class.Spec.CatalogName = "default"
	catalog := &v1alpha1.MinecraftRuntimeCatalog{Name: "default", Spec: v1alpha1.MinecraftRuntimeCatalogSpec{
		Images: []v1alpha1.RuntimeImage{{Type: v1alpha1.SoftwarePaper, Version: "1.21.4", Image: "ghcr.io/qumine/runtime@sha256:abc", DataVersion: 4189}}}}
	res := resolve.Compute(resolve.Input{Server: srv, Class: class, Catalog: catalog})
	if res.Blocked != nil {
		t.Fatalf("blocked: %+v", res.Blocked)
	}
	config, err := ConfigMap(srv, res.Desired, res.Desired.Hash())
	if err != nil {
		t.Fatal(err)
	}
	access, _, err := AccessConfigMap(srv, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, cm := range []*corev1.ConfigMap{config, access} {
		size := 0
		for k, v := range cm.Data {
			size += len(k) + len(v)
		}
		if size > 768<<10 {
			t.Errorf("ConfigMap %s holds %d bytes; the limit is %d", cm.Name, size, 1<<20)
		}
	}
}

func accessGeneration(t *testing.T, cm *corev1.ConfigMap) int64 {
	t.Helper()
	var a runtimev1.Access
	if err := json.Unmarshal([]byte(cm.Data[accessFile]), &a); err != nil {
		t.Fatal(err)
	}
	return a.Generation
}

// The reconciler stamps the access ConfigMap from the API server's copy
// unless the cache holds the version its own last apply answered. A stale
// cached copy would keep a generation that a change of the lists since
// replaced: an agent that missed that change (kubelet syncs lazily) would
// not re-assert the lists.
func TestAccessGenerationFromCurrentConfigMap(t *testing.T) {
	srv := optest.NewServer("stamped", "stamped")
	srv.UID = "8f2b9a1e-4c3d-4e5f-9a6b-7c8d9e0f1a2b"
	srv.Generation = 3
	srv.Spec.Access = &v1alpha1.Access{Allowlist: &v1alpha1.Allowlist{Enabled: true}}
	old, _, err := AccessConfigMap(srv, nil)
	if err != nil {
		t.Fatal(err)
	}
	// A broken live file must never preserve an obsolete generation.
	broken := old.DeepCopy()
	broken.Data[accessFile] = "not JSON"
	srv.Generation++
	if cm, _, err := AccessConfigMap(srv, broken); err != nil || accessGeneration(t, cm) != srv.Generation {
		t.Fatalf("unreadable access ConfigMap: %v, want current generation %d", err, srv.Generation)
	}
	removed := srv.DeepCopy()
	removed.Generation = 8
	removed.Spec.Access = nil
	current, _, err := AccessConfigMap(removed, nil)
	if err != nil {
		t.Fatal(err)
	}
	cache, truth := fakeClient(old), fakeClient(current)
	r := &Reconciler{Client: cache, APIReader: truth}
	srv.Generation = 9 // the allowlist is back
	cm, _, err := r.accessConfigMap(t.Context(), srv)
	if err != nil {
		t.Fatal(err)
	}
	if g := accessGeneration(t, cm); g != 9 {
		t.Fatalf("stamped generation %d from the stale cache, want 9", g)
	}

	// Once the cache holds what the operator's last apply answered, it is
	// enough.
	if err := r.ensure(t.Context(), srv, cm); err != nil {
		t.Fatal(err)
	}
	r.APIReader = fakeClientWith(interceptor.Funcs{Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
		return errors.New("an uncached read")
	}})
	srv.Generation = 10
	if cm, _, err = r.accessConfigMap(t.Context(), srv); err != nil {
		t.Fatal(err)
	}
	if g := accessGeneration(t, cm); g != 9 {
		t.Fatalf("stamped generation %d, want the applied one's, 9", g)
	}
}

func TestCatalogMirrorIsolation(t *testing.T) {
	opts := sandbox.NetworkOptions{EgressDenyCIDRs: sandbox.DefaultEgressDenyCIDRs}
	for _, name := range []string{"cache", "name.ns.svc", "user@host.cluster", "*.games"} {
		if err := opts.SetMirror(name); err == nil {
			t.Fatalf("accepted service %q", name)
		}
	}
	if err := opts.SetMirror("runtime-mirror.cache"); err != nil {
		t.Fatal(err)
	}
	if opts.MirrorURL() != "http://runtime-mirror.cache.svc:8090" {
		t.Fatal(opts.MirrorURL())
	}
	for _, p := range []*networkingv1.NetworkPolicy{NetworkPolicy(optest.Server(), optest.Class(), opts), JobNetworkPolicy(optest.Server(), opts)} {
		rules := p.Spec.Egress
		if len(rules) != 3 || len(rules[2].To) != 1 || len(rules[2].Ports) != 1 {
			t.Fatalf("unexpected egress: %+v", rules)
		}
		port, peer := rules[2].Ports[0], rules[2].To[0]
		if *port.Protocol != corev1.ProtocolTCP || port.Port.IntVal != 8090 ||
			peer.NamespaceSelector.MatchLabels[corev1.LabelMetadataName] != "cache" ||
			peer.PodSelector.MatchLabels["app.kubernetes.io/instance"] != "runtime-mirror" ||
			peer.PodSelector.MatchLabels["app.kubernetes.io/name"] != "qumine-mirror" {
			t.Fatal("mirror scope widened")
		}
	}
	if len(FilesNetworkPolicy(optest.Server(), opts).Spec.Egress) != 1 {
		t.Fatal("files pod can reach mirror")
	}
}

func TestServerMetricsIsolation(t *testing.T) {
	srv, a := optest.Server(), optest.Applied()
	pod := func() corev1.Container {
		return StatefulSet(srv, StatefulSetInput{Applied: a}).Spec.Template.Spec.Containers[0]
	}
	if len(pod().Args) != 0 {
		t.Fatal("old images need the default command")
	}
	a.Pod.ServerMetrics = true
	c := pod()
	if !slices.Contains(c.Args, "--metrics-bind-address=:9090") || !slices.ContainsFunc(c.Ports, func(p corev1.ContainerPort) bool { return p.Name == "metrics" && p.ContainerPort == 9090 }) {
		t.Fatalf("missing metrics endpoint: %+v", c)
	}
	a.Pod.LiveBackupTimeout = "45m0s"
	if got := pod().Args; !slices.Equal(got, []string{"run", "--live-backup-timeout=45m0s", "--metrics-bind-address=:9090"}) {
		t.Fatalf("args = %q", got)
	}
	for _, p := range Service(srv, optest.Class(), nil, false).Spec.Ports {
		if p.Port == 9090 || p.TargetPort.StrVal == "metrics" {
			t.Fatal("leaked metrics through game service")
		}
	}
	opts := sandbox.NetworkOptions{ServerMetricsNamespace: "qumine-metrics"}
	for _, rule := range NetworkPolicy(srv, optest.Class(), opts).Spec.Ingress {
		for _, port := range rule.Ports {
			if port.Port.IntVal != 9090 {
				continue
			}
			if len(rule.From) != 1 || rule.From[0].PodSelector.MatchLabels["qumine.io/scrape"] != "true" || rule.From[0].NamespaceSelector.MatchLabels[corev1.LabelMetadataName] != "qumine-metrics" {
				t.Fatal("metrics peer too broad")
			}
			return
		}
	}
	t.Fatal("missing collector ingress")
}

func TestAccessStampInvalidation(t *testing.T) {
	c := optest.NewCluster(t, indexes)
	c.Fixtures("standard", false)
	r := &Reconciler{Client: c, APIReader: c, OperatorNamespace: optest.OperatorNamespace,
		Agents: optest.Keyring, AgentClient: optest.NewAgents(optest.NewMemoryStore()), Network: optest.Network}
	c.Run(&v1alpha1.MinecraftServerList{}, r)
	srv := c.RunningServer("access", "standard", func(s *v1alpha1.MinecraftServer) {
		s.Spec.Access = &v1alpha1.Access{Allowlist: &v1alpha1.Allowlist{Enabled: true}}
	})
	c.Settle()
	check := func(s *v1alpha1.MinecraftServer, reuse bool) {
		t.Helper()
		cm, revision, err := r.accessConfigMap(t.Context(), s)
		if err != nil || (cm == nil) != reuse || revision.stamp != s.Generation {
			t.Fatalf("access generation %d, reused=%t, err=%v; want %d, reused=%t", revision.stamp, cm == nil, err, s.Generation, reuse)
		}
	}
	check(srv, true)
	changed := srv.DeepCopy()
	changed.Generation++
	changed.Spec.Access = nil
	check(changed, false)
	live := &corev1.ConfigMap{Namespace: srv.Namespace, Name: accessName(srv)}
	c.Read(live)
	live.Data[accessFile] = "invalid"
	if err := c.Update(t.Context(), live); err != nil {
		t.Fatal(err)
	}
	check(srv, false)
	c.MustDelete(live)
	c.MustCreate(&corev1.ConfigMap{Namespace: srv.Namespace, Name: accessName(srv)})
	check(srv, false)
}

func TestSelectionStampTracksVerifiedConfigRevision(t *testing.T) {
	r := &Reconciler{}
	srv := optest.Server()
	obs := &observed{applied: optest.Applied(), configRevision: configRevision{uid: "config", resourceVersion: "1"}}
	original := r.selectionStamp(srv.UID, obs, obs.applied)
	replacement := optest.Applied()
	replacement.Runtime.Image = optest.OlderPaper
	// A new template can be applied before its ConfigMap is observed.
	want := r.selectionStamp(srv.UID, obs, replacement)
	if want == original {
		t.Fatal("a new template reused the observed template's selection")
	}
	obs.applied = replacement
	obs.configRevision.resourceVersion = "2"
	if r.selectionStamp(srv.UID, obs, obs.applied) != want {
		t.Fatal("a ConfigMap update kept the previous selection")
	}
}

func TestPolicyRevisionInvalidation(t *testing.T) {
	ctx := t.Context()
	c := optest.NewCluster(t, indexes)
	r := &Reconciler{Client: c, Network: optest.Network}
	srv, class := optest.Server(), optest.Class()
	srv.UID, srv.Generation = "server", 1
	class.UID, class.Generation = "class", 1
	check := func() {
		t.Helper()
		if err := r.ensurePolicies(ctx, srv, class); err != nil {
			t.Fatal(err)
		}
		for _, want := range []*networkingv1.NetworkPolicy{
			NetworkPolicy(srv, class, r.Network), JobNetworkPolicy(srv, r.Network), FilesNetworkPolicy(srv, r.Network),
		} {
			live := &networkingv1.NetworkPolicy{}
			if err := c.Get(ctx, client.ObjectKeyFromObject(want), live); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(live.Spec, want.Spec) || len(live.Annotations) != 0 {
				t.Fatalf("%s has stale rules or a restore hold: %+v", live.Name, live)
			}
		}
	}
	check()
	if err := c.Delete(ctx, FilesNetworkPolicy(srv, r.Network)); err != nil {
		t.Fatal(err)
	}
	check()
	if err := r.applyJobPolicy(ctx, srv, "restore"); err != nil {
		t.Fatal(err)
	}
	check()
	class.Spec.Network = &v1alpha1.ClassNetwork{Egress: v1alpha1.EgressUnrestricted}
	class.Generation++
	check()
	class.UID = "replacement"
	class.Spec.Network = nil
	check()
	srv.Spec.VoiceChat = true
	srv.Generation++
	check()
	srv.Status.Runtime = &v1alpha1.RuntimeStatus{Type: v1alpha1.SoftwareBedrock}
	check()
}

func TestRouteChangesWithoutServerGeneration(t *testing.T) {
	c := optest.NewCluster(t, indexes)
	r := &Reconciler{Client: c}
	srv := optest.NewServer("demo", "standard")
	srv.UID, srv.Generation = "demo", 1
	class := optest.Class()
	class.UID, class.Generation = "standard", 1
	obs := &observed{class: class}
	target := optest.Applied()
	hosts := []string{string(srv.Spec.Hostnames[0])}
	opts := RouteOptions{State: RouteStarting, ActivityInterval: &metav1.Duration{Duration: time.Minute}}
	check := func() {
		t.Helper()
		if err := r.applyRoute(t.Context(), srv, obs, hosts, target, opts); err != nil {
			t.Fatal(err)
		}
		obs.route = &gatewayv1alpha1.MinecraftRoute{}
		if err := c.Get(t.Context(), optest.Key(srv.Name), obs.route); err != nil {
			t.Fatal(err)
		}
		want := opts
		want.HoldTimeout = holdTimeout(class)
		expected := Route(srv, class, hosts, gatewayv1alpha1.ProxyProtocol(target.Server.ProxyProtocol), want)
		if !reflect.DeepEqual(obs.route.Spec, expected.Spec) {
			t.Fatalf("route did not follow %+v: %+v", opts, obs.route.Spec)
		}
	}
	check()
	opts.ActivityInterval.Duration = 2 * time.Minute
	check()
	opts = RouteOptions{State: RouteSleeping, WakeOnJoin: true}
	check()
	opts.WakeOnJoin = false
	check()
	opts.Drain = true
	check()
	target.Server.ProxyProtocol = "V2"
	check()
}

func TestRouteServerList(t *testing.T) {
	srv, class := withBedrock(), bedrockClass()
	class.Spec.ServerList = &v1alpha1.ServerList{
		JavaIcon: "class-icon", JavaMaxPlayers: new(int32(20)),
		BedrockVersion: "1.21.0", BedrockProtocol: 685,
	}
	class.Spec.Messages = &v1alpha1.ClassMessages{Sleeping: &v1alpha1.StateMessage{MOTD: "Join to play"}}
	r := Route(srv, class, nil, gatewayv1alpha1.ProxyProtocolNone, RouteOptions{State: RouteSleeping, WakeOnJoin: true})
	u := r.Spec.Unavailable
	if u.JavaMaxPlayers != 20 || u.BedrockVersion != "1.21.0" || u.BedrockProtocol != 685 || !u.WakeOnJoin || u.MOTD != "Join to play" {
		t.Fatalf("sleeping route lost class settings: %+v", u)
	}

	srv.Spec.ServerList = &v1alpha1.ServerList{JavaMaxPlayers: new(int32(0)), BedrockVersion: "1.21.20", BedrockProtocol: 712}
	u = drainedRoute(srv, class, r, RouteStopped).Spec.Unavailable
	if u.JavaIcon != "class-icon" || u.JavaMaxPlayers != 0 || u.BedrockVersion != "1.21.20" || u.BedrockProtocol != 712 || u.WakeOnJoin {
		t.Errorf("stopped route lost overrides or kept wake enabled: %+v", u)
	}
}
