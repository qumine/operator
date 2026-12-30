// Package scenario runs the operator's reconcilers together against an API
// server (envtest), for what a fake API does not show: server-side apply by
// two field owners, the optimistic lock, CRD defaults, the cache's field
// indexes and status writes, the watches that wake a reconciler, and the
// permissions of the shipped role, which the manager runs under. Other
// scenarios run pass by pass on optest.Cluster, beside the code they test.
package scenario

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	agentv1 "github.com/qumine/operator/api/agent/v1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/backup"
	"github.com/qumine/operator/location"
	"github.com/qumine/operator/optest"
	"github.com/qumine/operator/queue"
	"github.com/qumine/operator/restore"
	"github.com/qumine/operator/server"
	"github.com/qumine/operator/serverclass"
)

var (
	// ctx and k8s reach the envtest API server, k8s as an administrator.
	ctx context.Context
	k8s client.Client
	// store is the backup bucket and agents the server agents of all tests.
	store  = optest.NewMemoryStore()
	agents = &scenarioAgents{Agents: optest.NewAgents(store), access: map[string]*agentv1.AccessReport{}, capturing: map[string]bool{}}
)

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		fmt.Println("KUBEBUILDER_ASSETS is not set; skipping envtest (make test sets it)")
		return 0
	}
	h := slog.DiscardHandler
	if os.Getenv("TEST_LOG") != "" {
		h = slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug})
	}
	ctrl.SetLogger(logr.FromSlogHandler(h))
	klog.SetSlogLogger(slog.New(h))
	gatewayAPI, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "sigs.k8s.io/gateway-api").Output()
	if err != nil {
		fmt.Fprintf(os.Stderr, "locating the Gateway API module: %v\n", err)
		return 1
	}
	// Gateway is the only upstream Gateway API resource the operator needs.
	env := &envtest.Environment{
		CRDDirectoryPaths: []string{
			filepath.Join("..", "charts", "operator", "crds"),
			filepath.Join("..", "api", "testdata"),
			filepath.Join(strings.TrimSpace(string(gatewayAPI)), "config", "crd", "standard", "gateway.networking.k8s.io_gateways.yaml"),
		},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	if err != nil {
		fmt.Fprintf(os.Stderr, "starting envtest: %v\n", err)
		return 1
	}
	defer func() { _ = env.Stop() }()

	k8s, err = client.New(cfg, client.Options{Scheme: optest.Scheme})
	if err != nil {
		panic(err)
	}
	var cancel context.CancelFunc
	ctx, cancel = context.WithCancel(context.Background())
	var manager sync.WaitGroup
	defer manager.Wait() // before env.Stop, after cancel
	defer cancel()

	operatorCfg, err := optest.InstallOperator(ctx, cfg, filepath.Join("..", "config"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "installing the operator's role: %v\n", err)
		return 1
	}
	mgr, err := ctrl.NewManager(operatorCfg, ctrl.Options{Scheme: optest.Scheme, Metrics: metricsserver.Options{BindAddress: "0"}})
	if err != nil {
		panic(err)
	}
	for _, i := range slices.Concat(serverclass.Indexes, server.Indexes, queue.Indexes, backup.Indexes, restore.Indexes, location.Indexes) {
		if err := mgr.GetFieldIndexer().IndexField(ctx, i.Object, i.Field, i.Extract); err != nil {
			panic(err)
		}
	}
	buckets := func(context.Context, *v1alpha1.MinecraftBackupLocation) (backup.Bucket, error) { return store, nil }
	presigners := func(context.Context, *v1alpha1.MinecraftBackupLocation) (restore.Presigner, error) { return store, nil }
	locations := func(_ context.Context, loc *v1alpha1.MinecraftBackupLocation) (location.Bucket, error) {
		if loc.Spec.ObjectStore.Bucket == unreachableName {
			return unreachable, nil
		}
		return store, nil
	}
	for _, c := range []interface{ SetupWithManager(ctrl.Manager) error }{
		&server.Reconciler{
			Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), OperatorNamespace: optest.OperatorNamespace,
			Agents: optest.Keyring, AgentClient: agents, Events: mgr.GetEventRecorder("qumine-operator"), Network: optest.Network,
		},
		&backup.Reconciler{Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), Agents: optest.Keyring, AgentClient: agents,
			Stores: buckets, OperatorNamespace: optest.OperatorNamespace, OperatorImage: "qumine/operator:test"},
		&restore.Reconciler{Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), Stores: presigners},
		&location.Reconciler{Client: mgr.GetClient(), Stores: locations},
		&serverclass.Reconciler{Client: mgr.GetClient()},
	} {
		if err := c.SetupWithManager(mgr); err != nil {
			panic(err)
		}
	}
	manager.Go(func() {
		if err := mgr.Start(ctx); err != nil {
			panic(err)
		}
	})

	if err := k8s.Create(ctx, &corev1.Namespace{Name: "games"}); err != nil {
		panic(err)
	}
	// The backup location the test classes use.
	if err := k8s.Create(ctx, &v1alpha1.MinecraftBackupLocation{
		Name: "default",
		Spec: v1alpha1.MinecraftBackupLocationSpec{Method: v1alpha1.BackupObjectStore, ObjectStore: &v1alpha1.ObjectStoreLocation{
			Bucket: "backups", CredentialsSecretRef: v1alpha1.OperatorSecretReference{Name: "backup-credentials"}}},
	}); err != nil {
		panic(err)
	}
	return m.Run()
}

var runID atomic.Int64

// unique returns name with a suffix that differs between test runs, so
// `go test -count=N` can reuse one API server.
func unique(name string) string { return fmt.Sprintf("%s-%d", name, runID.Add(1)) }

// eventually waits for the manager, a separate process from the test's
// point of view, to reach a state.
func eventually(t *testing.T, what string, check func() error) {
	t.Helper()
	var err error
	// Most writes arrive on the next watch event. Back off for slow Jobs.
	delay := 25 * time.Millisecond
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); {
		if err = check(); err == nil {
			return
		}
		time.Sleep(delay)
		delay = min(delay*2, 100*time.Millisecond)
	}
	t.Fatalf("%s: %v", what, err)
}

func mustCreate(t *testing.T, obj client.Object) {
	t.Helper()
	if err := k8s.Create(ctx, obj); err != nil {
		t.Fatalf("creating %T %s: %v", obj, obj.GetName(), err)
	}
}

// update re-reads obj, applies f and writes it back, retrying conflicts with
// the operator's writes.
func update[T client.Object](t *testing.T, obj T, f func(T)) {
	t.Helper()
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := k8s.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
			return err
		}
		f(obj)
		return k8s.Update(ctx, obj)
	})
	if err != nil {
		t.Fatalf("updating %s: %v", obj.GetName(), err)
	}
}
