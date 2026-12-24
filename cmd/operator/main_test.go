package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// The chart passes downloadProxy straight to the flag, so a value the
// operator refuses must say why in the log of the Pod that exits.
func TestInvalidDownloadProxyIsReported(t *testing.T) {
	out, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	stderr := os.Stderr
	os.Stderr = out
	defer func() { os.Stderr = stderr }()
	code := run([]string{"operator", "--download-proxy=ftp://cache.example.com"}, func(string) string { return "" })
	printed, err := os.ReadFile(out.Name())
	if err != nil {
		t.Fatal(err)
	}
	if code != 2 || !strings.Contains(string(printed), "-download-proxy: "+errMirror.Error()) {
		t.Errorf("exit code %d, printed %q; want 2 and the reason", code, printed)
	}
}

// Verification Jobs receive a location's bucket credentials, so they run
// the image from the operator's own Pod spec, which an overlay sets, by the
// digest the Pod runs when its status has one.
func TestOwnImage(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	pod := func(containers ...string) *corev1.Pod {
		p := &corev1.Pod{Name: "qumine-operator-7d9f", Namespace: "qumine-system"}
		for _, name := range containers {
			p.Spec.Containers = append(p.Spec.Containers, corev1.Container{Name: name, Image: "registry.example.com/" + name + ":v1"})
		}
		return p
	}
	digest := "sha256:" + strings.Repeat("a", 64)
	running := corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
	pulled := pod("istio-proxy", "operator")
	pulled.Spec.Containers[1].Image = "registry.example.com:5000/operator:v1"
	pulled.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "istio-proxy", ImageID: "docker.io/istio/proxyv2@sha256:" + strings.Repeat("b", 64)},
		{Name: "operator", ImageID: "registry.example.com:5000/operator@" + digest, State: running}}
	loaded := pod("operator")
	loaded.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "operator", ImageID: "sha256:" + strings.Repeat("c", 64), State: running}}
	pinned := pod("operator")
	pinned.Spec.Containers[0].Image = "registry.example.com/operator:v1@" + digest
	pinned.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "operator", ImageID: "registry.example.com/operator@" + digest, State: running}}
	withID := func(id string) *corev1.Pod {
		p := pod("operator")
		p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "operator", ImageID: id, State: running}}
		return p
	}
	restarting := withID("registry.example.com/operator@" + digest)
	restarting.Status.ContainerStatuses[0].State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}}
	library := withID("docker.io/library/operator@" + digest)
	library.Spec.Containers[0].Image = "operator:v1"
	short := withID("docker.io/qumine/operator@" + digest)
	short.Spec.Containers[0].Image = "qumine/operator:dev"
	tests := []struct {
		name string
		pod  *corev1.Pod
		env  string // POD_NAME
		want string // "" for an error
	}{
		{"the digest the operator runs", pulled, "qumine-operator-7d9f", "registry.example.com:5000/operator@" + digest},
		{"an image without a registry digest", loaded, "qumine-operator-7d9f", "registry.example.com/operator:v1"},
		{"an image pinned by digest", pinned, "qumine-operator-7d9f", "registry.example.com/operator:v1@" + digest},
		{"a docker-pullable image ID", withID("docker-pullable://registry.example.com/operator@" + digest), "qumine-operator-7d9f", "registry.example.com/operator@" + digest},
		{"a short name the runtime qualifies", short, "qumine-operator-7d9f", "qumine/operator@" + digest},
		{"the same path on another registry", withID("localhost:5000/registry.example.com/operator@" + digest), "qumine-operator-7d9f", "registry.example.com/operator:v1"},
		{"an official image by its full name", library, "qumine-operator-7d9f", "operator@" + digest},
		{"a restarted container not yet running", restarting, "qumine-operator-7d9f", "registry.example.com/operator:v1"},
		{"a renamed only container", pod("manager"), "qumine-operator-7d9f", "registry.example.com/manager:v1"},
		{"no operator among several", pod("istio-proxy", "manager"), "qumine-operator-7d9f", ""},
		{"outside a Pod", pod("operator"), "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tt.pod).Build()
				got, err := ownImage(t.Context(), c, "qumine-system", tt.env)
				if got != tt.want || (err == nil) != (tt.want != "") {
					t.Errorf("ownImage = %q, %v; want %q", got, err, tt.want)
				}
			})
		})
	}

	// The kubelet posts the image ID after the operator has started.
	synctest.Test(t, func(t *testing.T) {
		reads := 0
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pod("operator")).WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if reads++; reads == 3 {
					p := withID("registry.example.com/operator@" + digest)
					p.ResourceVersion = ""
					if err := c.Status().Update(ctx, p); err != nil {
						return err
					}
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}).Build()
		got, err := ownImage(t.Context(), c, "qumine-system", "qumine-operator-7d9f")
		if want := "registry.example.com/operator@" + digest; got != want || err != nil {
			t.Errorf("ownImage = %q, %v; want %q after the kubelet posted the image ID", got, err, want)
		}
	})
}

// The admission policy reserves backup triggers other than Manual for the
// operator, whose ServiceAccount the binding passes as the parameter. An
// overlay that moves or renames the ServiceAccount must take the binding
// with it, or every backup is refused.
func TestKustomizationPolicyNamesTheServiceAccount(t *testing.T) {
	kubectl, err := exec.LookPath("kubectl")
	if err != nil {
		t.Skip("kubectl is not installed")
	}
	dir := t.TempDir()
	if err := os.CopyFS(filepath.Join(dir, "base"), os.DirFS("../../config")); err != nil {
		t.Fatal(err)
	}
	const customization = `namespace: games-system
namePrefix: games-
nameSuffix: -eu
resources:
- ../base
`
	overlay := filepath.Join(dir, "overlay")
	if err := os.Mkdir(overlay, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(overlay, "kustomization.yaml"), []byte(customization), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.CommandContext(t.Context(), kubectl, "kustomize", overlay).Output()
	if err != nil {
		t.Fatalf("kubectl kustomize: %v", err)
	}
	var sa, policy, binding *unstructured.Unstructured
	dec := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(out), 4096)
	for {
		u := &unstructured.Unstructured{}
		if err := dec.Decode(&u.Object); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		switch u.GetKind() {
		case "ServiceAccount":
			sa = u
		case "ValidatingAdmissionPolicy":
			policy = u
		case "ValidatingAdmissionPolicyBinding":
			binding = u
		}
	}
	if sa == nil || policy == nil || binding == nil || sa.GetNamespace() != "games-system" || sa.GetName() != "games-qumine-operator-eu" {
		t.Fatalf("ServiceAccount %v, policy %v, binding %v", sa, policy, binding)
	}
	kind, _, _ := unstructured.NestedString(policy.Object, "spec", "paramKind", "kind")
	policyName, _, _ := unstructured.NestedString(binding.Object, "spec", "policyName")
	param, _, _ := unstructured.NestedStringMap(binding.Object, "spec", "paramRef")
	if kind != "ServiceAccount" || policyName != policy.GetName() || param["namespace"] != sa.GetNamespace() || param["name"] != sa.GetName() {
		t.Errorf("the binding passes %s %s/%s to policy %s, want ServiceAccount %s/%s to %s",
			kind, param["namespace"], param["name"], policyName, sa.GetNamespace(), sa.GetName(), policy.GetName())
	}
}
