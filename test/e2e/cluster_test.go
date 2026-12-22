//go:build e2e

package e2e

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	agentv1 "github.com/qumine/operator/api/agent/v1"
	gatewayv1alpha1 "github.com/qumine/operator/api/gateway/v1alpha1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
	runtimev1 "github.com/qumine/operator/api/runtime/v1"
)

const (
	systemNS = "qumine-system"
	storeNS  = "e2e-store"
	gamesNS  = "games"
	bucket   = "worlds"
)

type cluster struct {
	client.Client
	t *testing.T
}

func connect(t *testing.T) *cluster {
	t.Helper()
	// hack/e2e.sh names its own file. Never fall back to a default context.
	path := os.Getenv("KUBECONFIG")
	if path == "" {
		t.Fatal("run this suite with hack/e2e.sh")
	}
	raw, err := clientcmd.LoadFromFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(raw.CurrentContext, "kind-") {
		t.Fatalf("context %q is not a kind cluster", raw.CurrentContext)
	}
	cfg, err := clientcmd.BuildConfigFromFlags("", path)
	if err != nil {
		t.Fatal(err)
	}
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, gwapiv1.Install, v1alpha1.AddToScheme, gatewayv1alpha1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	return &cluster{Client: c, t: t}
}

// with reports failures to a subtest.
func (c *cluster) with(t *testing.T) *cluster { return &cluster{Client: c.Client, t: t} }

func (c *cluster) get(name string, obj client.Object, ns string) {
	c.t.Helper()
	if err := c.Get(c.t.Context(), client.ObjectKey{Namespace: ns, Name: name}, obj); err != nil {
		c.t.Fatal(err)
	}
}

func (c *cluster) create(objs ...client.Object) {
	c.t.Helper()
	for _, o := range objs {
		if err := c.Create(c.t.Context(), o); err != nil {
			c.t.Fatal(err)
		}
	}
}

// waitFor polls until ok succeeds and fails with its last answer.
func (c *cluster) waitFor(limit time.Duration, what string, ok func() (bool, string)) {
	c.t.Helper()
	start := time.Now()
	for {
		done, state := ok()
		if done {
			c.t.Logf("%s after %s", what, time.Since(start).Round(time.Second))
			return
		}
		if time.Since(start) > limit {
			c.t.Fatalf("no %s within %s: %s", what, limit, state)
		}
		time.Sleep(2 * time.Second)
	}
}

// never fails as soon as bad reports something during the period.
func (c *cluster) never(period time.Duration, bad func() string) {
	c.t.Helper()
	for end := time.Now().Add(period); time.Now().Before(end); time.Sleep(5 * time.Second) {
		if state := bad(); state != "" {
			c.t.Fatal(state)
		}
	}
}

func (c *cluster) waitCondition(obj client.Object, conditions func() []metav1.Condition, kind string) {
	c.t.Helper()
	c.waitFor(3*time.Minute, fmt.Sprintf("%s %s", obj.GetName(), kind), func() (bool, string) {
		if err := c.Get(c.t.Context(), client.ObjectKeyFromObject(obj), obj); err != nil {
			return false, err.Error()
		}
		got := meta.FindStatusCondition(conditions(), kind)
		return got != nil && got.Status == metav1.ConditionTrue, fmt.Sprintf("%+v", got)
	})
}

func (c *cluster) server(name string) *v1alpha1.MinecraftServer {
	c.t.Helper()
	srv := &v1alpha1.MinecraftServer{}
	c.get(name, srv, gamesNS)
	return srv
}

func (c *cluster) setRunStrategy(strategy v1alpha1.RunStrategy) {
	c.t.Helper()
	srv := c.server(world)
	patch := client.MergeFrom(srv.DeepCopy())
	srv.Spec.RunStrategy = strategy
	if err := c.Patch(c.t.Context(), srv, patch); err != nil {
		c.t.Fatal(err)
	}
}

func (c *cluster) waitPhase(name string, want v1alpha1.ServerPhase, limit time.Duration) {
	c.t.Helper()
	c.waitFor(limit, fmt.Sprintf("%s %s", name, want), func() (bool, string) {
		s := c.server(name).Status
		return s.Phase == want, fmt.Sprintf("phase %s, %+v", s.Phase, s.Conditions)
	})
}

// applied is the configuration the Pod template starts from.
func (c *cluster) applied(name string) runtimev1.Config {
	c.t.Helper()
	var sts appsv1.StatefulSet
	c.get(name, &sts, gamesNS)
	for _, v := range sts.Spec.Template.Spec.Volumes {
		if v.Name != "config" {
			continue
		}
		var cm corev1.ConfigMap
		c.get(v.ConfigMap.Name, &cm, gamesNS)
		var cfg runtimev1.Config
		if err := json.Unmarshal([]byte(cm.Data["config.json"]), &cfg); err != nil {
			c.t.Fatal(err)
		}
		return cfg
	}
	c.t.Fatal("the Pod template mounts no configuration")
	return runtimev1.Config{}
}

func (c *cluster) scale(name string, replicas int32) {
	c.t.Helper()
	d := &appsv1.Deployment{}
	c.get(name, d, systemNS)
	patch := client.MergeFrom(d.DeepCopy())
	d.Spec.Replicas = &replicas
	if err := c.Patch(c.t.Context(), d, patch); err != nil {
		c.t.Fatal(err)
	}
	c.waitFor(3*time.Minute, fmt.Sprintf("%s at %d replicas", name, replicas), func() (bool, string) {
		c.get(name, d, systemNS)
		return d.Status.Replicas == replicas && d.Status.ReadyReplicas == replicas, fmt.Sprintf("%+v", d.Status)
	})
}

var forwarding = regexp.MustCompile(`^Forwarding from 127\.0\.0\.1:(\d+)`)

// forward opens a local port to target and returns its address. The caller
// closes it. A forward does not survive the Pod behind it.
func (c *cluster) forward(ns, target, port string) (addr string, stop func()) {
	c.t.Helper()
	ctx, cancel := context.WithCancel(c.t.Context())
	cmd := exec.CommandContext(ctx, "kubectl", "-n", ns, "port-forward", "--address", "127.0.0.1", target, ":"+port)
	var errs bytes.Buffer
	cmd.Stderr = &errs
	out, err := cmd.StdoutPipe()
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		cancel()
		c.t.Fatal(err)
	}
	stop = func() { cancel(); _ = cmd.Wait() }
	lines := bufio.NewScanner(out)
	for lines.Scan() {
		if m := forwarding.FindStringSubmatch(lines.Text()); m != nil {
			go func() { _, _ = io.Copy(io.Discard, out) }()
			return "127.0.0.1:" + m[1], stop
		}
	}
	stop()
	c.t.Fatalf("no port-forward to %s: %s", target, errs.String())
	return "", nil
}

// console runs a game command through the server's agent.
func (c *cluster) console(name, command string) {
	c.t.Helper()
	var token corev1.Secret
	c.get(name+"-agent", &token, gamesNS)
	addr, stop := c.forward(gamesNS, "pod/"+name+"-0", "agent")
	defer stop()
	body, _ := json.Marshal(agentv1.ConsoleRequest{Command: command})
	req, err := http.NewRequestWithContext(c.t.Context(), http.MethodPost, "http://"+addr+agentv1.PathConsole, bytes.NewReader(body))
	if err != nil {
		c.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+string(token.Data["token"]))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		answer, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<10))
		c.t.Fatalf("console %q: %s %s", command, resp.Status, answer)
	}
}

func (c *cluster) logs(name string, args ...string) string {
	out, _ := exec.CommandContext(c.t.Context(), "kubectl", append([]string{"-n", gamesNS, "logs", name + "-0", "-c", "server"}, args...)...).CombinedOutput()
	return string(out)
}

// exec runs a shell command in the running game container.
func (c *cluster) exec(name, command string) (string, error) {
	out, err := exec.CommandContext(c.t.Context(), "kubectl", "-n", gamesNS, "exec", name+"-0", "-c", "server", "--", "sh", "-c", command).Output()
	return string(out), err
}

// Command storage is saved with the world, so a marker shows which copy of
// the world is loaded.
func (c *cluster) mark(name, marker string) {
	c.t.Helper()
	c.console(name, fmt.Sprintf("data modify storage qumine:e2e marker set value %q", marker))
	c.expectMark(name, marker)
}

func (c *cluster) expectMark(name, marker string) {
	c.t.Helper()
	since := time.Now().Add(-time.Second).UTC().Format(time.RFC3339)
	c.console(name, "data get storage qumine:e2e marker")
	want := fmt.Sprintf("qumine:e2e has the following contents: %q", marker)
	c.waitFor(30*time.Second, "marker "+marker, func() (bool, string) {
		out := c.logs(name, "--since-time="+since)
		return strings.Contains(out, want), out
	})
}

// createBucket prepares the store the way an administrator would.
func (c *cluster) createBucket() {
	c.t.Helper()
	var keys corev1.Secret
	c.get("e2e-store", &keys, systemNS)
	pem, err := os.ReadFile(os.Getenv("E2E_CA"))
	if err != nil {
		c.t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		c.t.Fatal("no CA certificate")
	}
	addr, stop := c.forward(storeNS, "service/store", "https")
	defer stop()
	s3, err := minio.New(strings.Replace(addr, "127.0.0.1", "localhost", 1), &minio.Options{Secure: true, Region: "us-east-1",
		Creds:     credentials.NewStaticV4(string(keys.Data["AWS_ACCESS_KEY_ID"]), string(keys.Data["AWS_SECRET_ACCESS_KEY"]), ""),
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}})
	if err != nil {
		c.t.Fatal(err)
	}
	if ok, err := s3.BucketExists(c.t.Context(), bucket); err != nil {
		c.t.Fatal(err)
	} else if !ok {
		if err := s3.MakeBucket(c.t.Context(), bucket, minio.MakeBucketOptions{}); err != nil {
			c.t.Fatal(err)
		}
	}
}

func (c *cluster) remove(objs ...client.Object) {
	c.t.Helper()
	for _, o := range objs {
		if err := c.Delete(c.t.Context(), o); err != nil && !apierrors.IsNotFound(err) {
			c.t.Fatal(err)
		}
		c.waitFor(5*time.Minute, o.GetName()+" gone", func() (bool, string) {
			err := c.Get(c.t.Context(), client.ObjectKeyFromObject(o), o)
			return apierrors.IsNotFound(err), fmt.Sprint(err)
		})
	}
}
