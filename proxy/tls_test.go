package proxy

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// proxyNames are the stock Service's names in the operator's namespace.
var proxyNames = []string{"qumine-operator-proxy.qumine-system.svc", "qumine-operator-proxy.qumine-system.svc.cluster.local"}

// serveTLS serves HTTPS with cert on a loopback port, as the operator
// serves the proxy, and returns its address.
func serveTLS(t *testing.T, cert func(*tls.ClientHelloInfo) (*tls.Certificate, error)) string {
	t.Helper()
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{GetCertificate: cert})
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }),
		ReadHeaderTimeout: 10 * time.Second}
	var serving sync.WaitGroup
	serving.Go(func() { _ = srv.Serve(ln) })
	t.Cleanup(func() {
		_ = srv.Close()
		serving.Wait()
	})
	return ln.Addr().String()
}

// getTLS makes an HTTPS request to addr for name, trusting only caPEM.
func getTLS(t *testing.T, addr, name string, caPEM []byte) error {
	t.Helper()
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(caPEM) {
		t.Fatalf("no certificate in the CA %q", caPEM)
	}
	tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: name}}
	defer tr.CloseIdleConnections()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+addr+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := (&http.Client{Transport: tr}).Do(req)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

func publishedCA(t *testing.T, c client.Client) []byte {
	t.Helper()
	var cm corev1.ConfigMap
	if err := c.Get(t.Context(), types.NamespacedName{Namespace: "qumine-system", Name: CAConfigMapName}, &cm); err != nil {
		t.Fatal(err)
	}
	return []byte(cm.Data["ca.crt"])
}

func secretCertificate(t *testing.T, c client.Client) []byte {
	t.Helper()
	var s corev1.Secret
	if err := c.Get(t.Context(), types.NamespacedName{Namespace: "qumine-system", Name: CertSecretName}, &s); err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(s.Data[corev1.TLSCertKey])
	if block == nil {
		t.Fatalf("no certificate in the Secret's %s", corev1.TLSCertKey)
	}
	return block.Bytes
}

func served(t *testing.T, cert func(*tls.ClientHelloInfo) (*tls.Certificate, error)) *x509.Certificate {
	t.Helper()
	c, err := cert(nil)
	if err != nil || c == nil {
		t.Fatalf("serving no certificate: %v", err)
	}
	leaf, err := x509.ParseCertificate(c.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	return leaf
}

// Clients in the cluster verify the proxy with the CA the operator
// publishes, under either DNS name of its Service.
func TestManagedCertificateVerifiesAgainstThePublishedCA(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(testScheme()).Build()
	m, err := LoadOrCreateCertificate(t.Context(), c, "qumine-system", "qumine-operator-proxy")
	if err != nil {
		t.Fatal(err)
	}
	addr := serveTLS(t, m.GetCertificate)
	ca := publishedCA(t, c)
	for _, name := range proxyNames {
		if err := getTLS(t, addr, name, ca); err != nil {
			t.Errorf("HTTPS request to %s: %v", name, err)
		}
	}
}

// Both replicas serve one certificate: the one that loses the race to
// create the Secret serves the winner's.
func TestReplicasStartingTogetherShareOneCertificate(t *testing.T) {
	arrived, release := make(chan struct{}, 2), make(chan struct{})
	var creates atomic.Int32
	c := fake.NewClientBuilder().WithScheme(testScheme()).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			// Neither creates the Secret before both found none.
			if _, ok := obj.(*corev1.Secret); ok && creates.Add(1) <= 2 {
				arrived <- struct{}{}
				<-release
			}
			return cl.Create(ctx, obj, opts...)
		},
	}).Build()
	certs := make([][]byte, 2)
	var replicas sync.WaitGroup
	for i := range certs {
		replicas.Go(func() {
			m, err := LoadOrCreateCertificate(t.Context(), c, "qumine-system", "qumine-operator-proxy")
			if err != nil {
				t.Errorf("replica %d: %v", i, err)
				return
			}
			certs[i] = served(t, m.GetCertificate).Raw
		})
	}
	<-arrived
	<-arrived
	close(release)
	replicas.Wait()

	var secrets corev1.SecretList
	if err := c.List(t.Context(), &secrets, client.InNamespace("qumine-system")); err != nil {
		t.Fatal(err)
	}
	if len(secrets.Items) != 1 {
		t.Fatalf("%d Secrets, want 1", len(secrets.Items))
	}
	want := secretCertificate(t, c)
	for i, cert := range certs {
		if !bytes.Equal(cert, want) {
			t.Errorf("replica %d serves a certificate other than the Secret's", i)
		}
	}
}

// A serving certificate near its expiry is renewed from the same CA and
// served without a restart.
func TestManagedCertificateIsRenewedBeforeItExpires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Issued long enough ago to come due within the hour.
		data, _, err := renew(nil, proxyNames, time.Now().Add(renewBefore-certLifetime+30*time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		c := fake.NewClientBuilder().WithScheme(testScheme()).WithObjects(&corev1.Secret{
			Namespace: "qumine-system", Name: CertSecretName, Type: corev1.SecretTypeTLS, Data: data,
		}).Build()
		m, err := LoadOrCreateCertificate(t.Context(), c, "qumine-system", "qumine-operator-proxy")
		if err != nil {
			t.Fatal(err)
		}
		old := served(t, m.GetCertificate)
		if !bytes.Equal(old.Raw, secretCertificate(t, c)) {
			t.Fatal("a certificate valid for more than the renewal window was replaced at start")
		}
		ctx, cancel := context.WithCancel(t.Context())
		var renewer sync.WaitGroup
		renewer.Go(func() { _ = m.Start(ctx) })
		defer renewer.Wait()
		defer cancel()

		time.Sleep(time.Hour)
		synctest.Wait()
		renewed := served(t, m.GetCertificate)
		if !renewed.NotAfter.After(old.NotAfter) {
			t.Fatalf("serving the certificate that expires %v after it came due", old.NotAfter)
		}
		if !bytes.Equal(renewed.Raw, secretCertificate(t, c)) {
			t.Error("the renewed certificate is not in the Secret, for the other replica")
		}
		roots := x509.NewCertPool()
		roots.AppendCertsFromPEM(publishedCA(t, c))
		for _, name := range proxyNames {
			if _, err := renewed.Verify(x509.VerifyOptions{Roots: roots, DNSName: name}); err != nil {
				t.Errorf("the renewed certificate for %s against the published CA: %v", name, err)
			}
		}
		if !bytes.Equal(publishedCA(t, c), data["ca.crt"]) {
			t.Error("renewing the certificate replaced the CA clients trust")
		}
	})
}

// With --proxy-cert-dir, the proxy serves the directory's tls.crt and
// tls.key, and the pair that replaces them without a restart.
func TestCertificateDirIsServedAndReloaded(t *testing.T) {
	dir := t.TempDir()
	// write puts a pair from a new CA into dir and returns the CA.
	write := func() []byte {
		data, _, err := renew(nil, proxyNames, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		for _, k := range []string{corev1.TLSPrivateKeyKey, corev1.TLSCertKey} {
			if err := os.WriteFile(filepath.Join(dir, k), data[k], 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return data["ca.crt"]
	}
	first := write()
	w, err := CertificateDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	var watcher sync.WaitGroup
	watcher.Go(func() {
		if err := w.Start(ctx); err != nil {
			t.Error(err)
		}
	})
	defer watcher.Wait()
	defer cancel()
	addr := serveTLS(t, w.GetCertificate)
	if err := getTLS(t, addr, proxyNames[0], first); err != nil {
		t.Fatalf("HTTPS request with the directory's first pair: %v", err)
	}

	reloaded := make(chan struct{}, 1)
	w.RegisterCallback(func(tls.Certificate) {
		select {
		case reloaded <- struct{}{}:
		default:
		}
	})
	<-reloaded // called back at once with the loaded pair
	second := write()
	<-reloaded
	if err := getTLS(t, addr, proxyNames[0], second); err != nil {
		t.Errorf("HTTPS request after the pair was replaced: %v", err)
	}
}
