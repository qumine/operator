package standalone_test

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metrics "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/qumine/operator/agent"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
	"github.com/qumine/operator/optest"
	"github.com/qumine/operator/queue"
	"github.com/qumine/operator/server"
	"github.com/qumine/operator/serverclass"
)

// The operator chart installs only its own CRDs. A route watch here would
// keep the controller cache from syncing even for Service-only classes.
func TestStandaloneOperator(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("make test sets KUBEBUILDER_ASSETS")
	}
	env := envtest.Environment{CRDDirectoryPaths: []string{"../../charts/operator/crds"}, ErrorIfCRDPathMissing: true}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := env.Stop(); err != nil {
			t.Error(err)
		}
	}()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	k8s, err := client.New(cfg, client.Options{Scheme: optest.Scheme})
	if err != nil {
		t.Fatal(err)
	}
	operatorCfg, err := optest.InstallOperator(ctx, cfg, "../../config")
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := ctrl.NewManager(operatorCfg, ctrl.Options{Scheme: optest.Scheme, Metrics: metrics.Options{BindAddress: "0"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, i := range slices.Concat(serverclass.Indexes, server.Indexes, queue.Indexes) {
		if err := mgr.GetFieldIndexer().IndexField(ctx, i.Object, i.Field, i.Extract); err != nil {
			t.Fatal(err)
		}
	}
	const mirror = "https://games.example.com/cache"
	r := &server.Reconciler{DownloadProxy: mirror, Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), OperatorNamespace: optest.OperatorNamespace,
		Agents: optest.Keyring, AgentClient: agent.NewClient(), Events: mgr.GetEventRecorder("qumine-operator"), Network: optest.Network}
	if err := r.SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	class := optest.Class()
	class.Spec.CatalogName = "local"
	class.Spec.Exposure = &v1alpha1.Exposure{Service: &v1alpha1.ExposureService{Type: corev1.ServiceTypeNodePort}}
	const nativeImage = "registry.example.org/qumine/server@sha256:813abca1be368a8cf134bace53cf1e6cea655322efcf75cb98a4d270a7a1b67a"
	catalog := &v1alpha1.MinecraftRuntimeCatalog{Name: "local", Spec: v1alpha1.MinecraftRuntimeCatalogSpec{Images: []v1alpha1.RuntimeImage{
		{Type: v1alpha1.SoftwarePaper, Version: "1.21.1", Image: optest.OlderPaper, DataVersion: 3955},
		{Type: v1alpha1.SoftwarePaper, Version: "26.4", Image: optest.PaperImage, DataVersion: 5136},
		{Type: v1alpha1.SoftwareBedrock, Version: "1.26.71.1", Image: nativeImage},
		{Type: v1alpha1.SoftwarePumpkin, Version: "26.4", Image: nativeImage},
	}}}
	srv := optest.NewServer("direct", class.Name)
	srv.Spec.Hostnames = nil
	srv.Spec.Software.Version = "26.4"
	direct := class.DeepCopy()
	direct.Name = "loadbalancer"
	direct.Spec.Exposure.Service.Type = corev1.ServiceTypeLoadBalancer
	bedrock := optest.NewServer("bedrock", direct.Name)
	bedrock.Spec.Hostnames = nil
	bedrock.Spec.BedrockPacks = []v1alpha1.BedrockPack{{URL: "https://packs.example.org/fixture.mcpack", Checksum: v1alpha1.Checksum("sha256:" + strings.Repeat("a", 64))}}
	bedrock.Spec.Software = v1alpha1.Software{Type: v1alpha1.SoftwareBedrock, Version: "1.26.71.1"}
	pumpkin := optest.NewServer("pumpkin", class.Name)
	pumpkin.Spec.Hostnames = nil
	pumpkin.Spec.Software = v1alpha1.Software{Type: v1alpha1.SoftwarePumpkin, Version: "26.4"}
	for _, obj := range []client.Object{&corev1.Namespace{Name: srv.Namespace}, catalog, class, srv, direct, bedrock, pumpkin} {
		if err := k8s.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	for _, game := range []*v1alpha1.MinecraftServer{srv, bedrock, pumpkin} {
		key := client.ObjectKeyFromObject(game)
		err = wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, 20*time.Second, true, func(ctx context.Context) (bool, error) {
			var svc corev1.Service
			if err := k8s.Get(ctx, key, &svc); err != nil {
				return false, client.IgnoreNotFound(err)
			}
			var sts appsv1.StatefulSet
			if err := k8s.Get(ctx, key, &sts); err != nil {
				return false, client.IgnoreNotFound(err)
			}
			pod := sts.Spec.Template.Spec
			c := pod.Containers[0]
			if !slices.ContainsFunc(c.Env, func(e corev1.EnvVar) bool { return e.Name == "QUMINE_DOWNLOAD_PROXY" && e.Value == mirror }) {
				t.Fatal("missing server download proxy")
			}
			if game == bedrock && len(svc.Status.LoadBalancer.Ingress) == 0 {
				if sts.Spec.Replicas == nil || *sts.Spec.Replicas != 0 {
					t.Fatal("started a Bedrock server before receiving its advertised address")
				}
				// envtest has no cloud controller. Assign the address through
				// the Service status subresource and wait for reconciliation.
				svc.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: "192.0.2.18"}}
				return false, k8s.Status().Update(ctx, &svc)
			}
			if sts.Spec.Replicas == nil || *sts.Spec.Replicas != 1 {
				return false, nil
			}
			if game != srv && c.Image != nativeImage {
				t.Fatalf("wrong native image for %s: %s", game.Name, c.Image)
			}
			if game == pumpkin {
				if pod.NodeSelector[corev1.LabelArchStable] != "" || len(svc.Spec.Ports) != 1 || svc.Spec.Ports[0].Port != 25565 {
					t.Fatalf("Pumpkin placement or Java Service is wrong: %v, %v", pod.NodeSelector, svc.Spec.Ports)
				}
				return true, nil
			}
			if game == bedrock {
				if !slices.ContainsFunc(c.Env, func(e corev1.EnvVar) bool { return e.Name == "QUMINE_BEDROCK_PUBLIC_IP" && e.Value == "192.0.2.18" }) {
					t.Fatal("missing Bedrock load balancer address")
				}
				cmKey := client.ObjectKey{Namespace: key.Namespace, Name: server.ConfigName(game, sts.Spec.Template.Annotations[server.AnnotationConfigHash])}
				var cm corev1.ConfigMap
				if err := k8s.Get(ctx, cmKey, &cm); err != nil {
					return false, err
				}
				if !strings.Contains(cm.Data["config.json"], string(bedrock.Spec.BedrockPacks[0].URL)) {
					t.Fatal("lost Bedrock pack pin")
				}
				if pod.NodeSelector[corev1.LabelArchStable] != "amd64" || svc.Spec.Type != corev1.ServiceTypeLoadBalancer || len(svc.Spec.Ports) != 2 {
					t.Fatalf("dedicated Bedrock placement or Service is wrong: %s, %v, %v", c.Image, pod.NodeSelector, svc.Spec.Ports)
				}
				return true, nil
			}
			if c.Image != optest.PaperImage {
				t.Fatalf("Paper selected %s, want %s", c.Image, optest.PaperImage)
			}
			return svc.Spec.Type == corev1.ServiceTypeNodePort, nil
		})
		if err != nil {
			t.Fatalf("waiting for %s Service and StatefulSet: %v", game.Name, err)
		}
	}
}
