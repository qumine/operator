// Package test installs the generated CRDs into a real kube-apiserver
// (envtest) and checks that the schemas, defaults and CEL rules behave as
// documented. Run it with `make test`, or with -count=1 by hand: Go's test
// cache notices neither a changed CRD nor another Kubernetes version.
package test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
)

const namespace = "qumine-test"

var (
	scheme     = runtime.NewScheme()
	restConfig *rest.Config
	k8s        client.Client
	// operatorClient makes requests as the operator's service account.
	operatorClient client.Client
)

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		fmt.Println("KUBEBUILDER_ASSETS is not set; skipping envtest (make test sets it)")
		return 0
	}
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "charts", "operator", "crds")},
		ErrorIfCRDPathMissing: true,
	}
	// A CEL rule that does not compile or exceeds the cost budget makes CRD
	// installation fail here.
	cfg, err := env.Start()
	if err != nil {
		fmt.Fprintf(os.Stderr, "starting envtest: %v\n", err)
		return 1
	}
	defer func() { _ = env.Stop() }()
	restConfig = cfg
	if err := setup(context.Background(), cfg); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return m.Run()
}

func setup(ctx context.Context, cfg *rest.Config) error {
	for _, add := range []func(*runtime.Scheme) error{
		clientgoscheme.AddToScheme, apiextensionsv1.AddToScheme, v1alpha1.AddToScheme,
	} {
		if err := add(scheme); err != nil {
			return fmt.Errorf("building the scheme: %w", err)
		}
	}
	var err error
	if k8s, err = client.New(cfg, client.Options{Scheme: scheme}); err != nil {
		return fmt.Errorf("creating the client: %w", err)
	}
	if err := k8s.Create(ctx, &corev1.Namespace{Name: namespace}); err != nil {
		return fmt.Errorf("creating namespace %s: %w", namespace, err)
	}
	if err := k8s.Create(ctx, &rbacv1.ClusterRoleBinding{
		Name:     "qumine-operator-test",
		RoleRef:  rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: "cluster-admin"},
		Subjects: []rbacv1.Subject{{Kind: "ServiceAccount", Name: "qumine-operator", Namespace: "qumine-system"}},
	}); err != nil {
		return fmt.Errorf("binding the operator's service account: %w", err)
	}
	// The backup trigger policy's parameter: the operator's ServiceAccount.
	if err := k8s.Create(ctx, &corev1.Namespace{Name: "qumine-system"}); err != nil {
		return fmt.Errorf("creating namespace qumine-system: %w", err)
	}
	if err := k8s.Create(ctx, &corev1.ServiceAccount{Name: "qumine-operator", Namespace: "qumine-system"}); err != nil {
		return fmt.Errorf("creating the operator's service account: %w", err)
	}
	operatorCfg := rest.CopyConfig(cfg)
	operatorCfg.Impersonate = rest.ImpersonationConfig{UserName: "system:serviceaccount:qumine-system:qumine-operator"}
	if operatorClient, err = client.New(operatorCfg, client.Options{Scheme: scheme}); err != nil {
		return fmt.Errorf("creating the operator client: %w", err)
	}
	if err := installPolicies(ctx, filepath.Join("..", "..", "config", "policy")); err != nil {
		return fmt.Errorf("installing admission policies: %w", err)
	}
	return waitForTriggerPolicy(ctx)
}

// installPolicies creates every object in the manifests in dir (the shipped
// admission policies).
func installPolicies(ctx context.Context, dir string) error {
	files, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return fmt.Errorf("no manifests in %s", dir)
	}
	for _, file := range files {
		if err := installManifest(ctx, file); err != nil {
			return fmt.Errorf("%s: %w", file, err)
		}
	}
	return nil
}

func installManifest(ctx context.Context, file string) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	dec := utilyaml.NewYAMLOrJSONDecoder(f, 4096)
	for {
		u := &unstructured.Unstructured{}
		if err := dec.Decode(&u.Object); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return fmt.Errorf("decoding: %w", err)
		}
		if len(u.Object) == 0 {
			continue
		}
		if err := k8s.Create(ctx, u); err != nil {
			return fmt.Errorf("creating %s %s: %w", u.GetKind(), u.GetName(), err)
		}
	}
}

// waitForTriggerPolicy waits until the backup trigger policy denies a
// Scheduled backup from a regular user. A ValidatingAdmissionPolicy becomes
// active asynchronously and reports no readiness, so this bounded poll is
// the only way to know; dry-run creates still run admission.
func waitForTriggerPolicy(ctx context.Context) error {
	err := wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, 15*time.Second, true, func(ctx context.Context) (bool, error) {
		probe := &v1alpha1.MinecraftBackup{
			Name: "policy-probe", Namespace: namespace,
			Spec: v1alpha1.MinecraftBackupSpec{ServerName: "srv-valid", Trigger: v1alpha1.BackupScheduled},
		}
		switch err := k8s.Create(ctx, probe, client.DryRunAll); {
		case err == nil:
			return false, nil
		case apierrors.IsForbidden(err):
			return true, nil
		case apierrors.IsInvalid(err) && strings.Contains(err.Error(), "failed to configure binding"):
			// Its parameter, the operator's ServiceAccount, is still loading.
			return false, nil
		default:
			return false, err
		}
	})
	if err != nil {
		return fmt.Errorf("waiting for the backup trigger policy: %w", err)
	}
	return nil
}

// object parses a YAML manifest.
func object(t *testing.T, manifest string) *unstructured.Unstructured {
	t.Helper()
	u := &unstructured.Unstructured{}
	if err := yaml.Unmarshal([]byte(manifest), &u.Object); err != nil {
		t.Fatalf("parsing manifest: %v", err)
	}
	return u
}

// variant parses manifest, renames the object and applies f to it.
func variant(t *testing.T, manifest, name string, f func(obj map[string]any)) *unstructured.Unstructured {
	t.Helper()
	u := object(t, manifest)
	u.SetName(name)
	if f != nil {
		f(u.Object)
	}
	return u
}

// mustCreate creates u, fails the test if the API server rejects it, and
// deletes it when the test ends.
func mustCreate(t *testing.T, u *unstructured.Unstructured) *unstructured.Unstructured {
	t.Helper()
	if err := k8s.Create(t.Context(), u); err != nil {
		t.Fatalf("expected %s to be accepted, got: %v", u.GetName(), err)
	}
	deleteWhenDone(t, u)
	return u
}

// deleteWhenDone deletes obj when the test ends. t.Context() is canceled
// before cleanups run, so the delete gets its own bounded context.
func deleteWhenDone(t *testing.T, obj client.Object) {
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = k8s.Delete(ctx, obj)
	})
}

// expectRejected asserts that creating u fails as Invalid with a message
// containing each of wants.
func expectRejected(t *testing.T, u *unstructured.Unstructured, wants ...string) {
	t.Helper()
	err := k8s.Create(t.Context(), u)
	if err == nil {
		_ = k8s.Delete(t.Context(), u)
	}
	for _, want := range wants {
		expectInvalid(t, err, want)
	}
}

// expectInvalid asserts that err is an Invalid error whose message contains want.
func expectInvalid(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected the API server to reject the object with %q, but it was accepted", want)
	}
	if !apierrors.IsInvalid(err) {
		t.Fatalf("expected an Invalid error containing %q, got: %v", want, err)
	}
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("expected error to contain %q, got: %v", want, err)
	}
}

func refetch(t *testing.T, u *unstructured.Unstructured) *unstructured.Unstructured {
	t.Helper()
	fresh := &unstructured.Unstructured{}
	fresh.SetGroupVersionKind(u.GroupVersionKind())
	if err := k8s.Get(t.Context(), client.ObjectKeyFromObject(u), fresh); err != nil {
		t.Fatalf("reading %s: %v", u.GetName(), err)
	}
	return fresh
}

// mutate applies f to the stored version of u and updates it.
func mutate(t *testing.T, u *unstructured.Unstructured, f func(obj map[string]any)) error {
	t.Helper()
	fresh := refetch(t, u)
	f(fresh.Object)
	return k8s.Update(t.Context(), fresh)
}

// mutateStatus applies f to the stored version of u and updates its status
// subresource.
func mutateStatus(t *testing.T, u *unstructured.Unstructured, f func(obj map[string]any)) error {
	t.Helper()
	fresh := refetch(t, u)
	f(fresh.Object)
	return k8s.Status().Update(t.Context(), fresh)
}

// set sets a nested field, creating intermediate maps.
func set(obj map[string]any, value any, path ...string) {
	if err := unstructured.SetNestedField(obj, value, path...); err != nil {
		panic(err)
	}
}

func remove(obj map[string]any, path ...string) {
	unstructured.RemoveNestedField(obj, path...)
}

// get reads an object into a typed struct, which also checks that the Go
// types round-trip what the API server stored.
func get(t *testing.T, u *unstructured.Unstructured, into client.Object) {
	t.Helper()
	if err := k8s.Get(t.Context(), client.ObjectKeyFromObject(u), into); err != nil {
		t.Fatalf("reading typed object: %v", err)
	}
}

// expectStableRoundTrip checks that writing an object back through its Go
// type changes nothing, so controllers and tools that update typed objects
// never bump the generation (for example by reformatting a defaulted
// duration).
func expectStableRoundTrip(t *testing.T, obj client.Object) {
	t.Helper()
	gen := obj.GetGeneration()
	if err := k8s.Update(t.Context(), obj); err != nil {
		t.Fatalf("updating %s unchanged: %v", obj.GetName(), err)
	}
	if obj.GetGeneration() != gen {
		t.Errorf("writing %s back unchanged bumped its generation from %d to %d", obj.GetName(), gen, obj.GetGeneration())
	}
}
