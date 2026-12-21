package proxy

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/certwatcher"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/qumine/operator/kube"
)

const (
	// CertSecretName, in the operator's namespace, holds the CA and the
	// serving certificate the operator manages for the proxy.
	CertSecretName = "qumine-operator-proxy-tls"
	// CAConfigMapName, in the operator's namespace, publishes that CA as
	// ca.crt for clients to trust.
	CAConfigMapName = "qumine-operator-proxy-ca"

	caCertKey = "ca.crt"
	caKeyKey  = "ca.key"

	caLifetime   = 10 * 365 * 24 * time.Hour
	certLifetime = 90 * 24 * time.Hour
	renewBefore  = 30 * 24 * time.Hour
	certResync   = time.Hour
)

// CertificateDir serves dir's tls.crt and tls.key, reloaded when they
// change.
func CertificateDir(dir string) (*certwatcher.CertWatcher, error) {
	return certwatcher.New(filepath.Join(dir, corev1.TLSCertKey), filepath.Join(dir, corev1.TLSPrivateKeyKey))
}

// ManagedCertificate is the proxy's certificate from CertSecretName: every
// replica serves it, and any of them renews it.
type ManagedCertificate struct {
	client    client.Client
	namespace string
	names     []string
	cert      atomic.Pointer[tls.Certificate]
}

// LoadOrCreateCertificate reads CertSecretName, creating or renewing its
// certificate for the service's DNS names, and publishes its CA. It needs
// an uncached client.
func LoadOrCreateCertificate(ctx context.Context, c client.Client, namespace, service string) (*ManagedCertificate, error) {
	m := &ManagedCertificate{client: c, namespace: namespace,
		names: []string{service + "." + namespace + ".svc", service + "." + namespace + ".svc.cluster.local"}}
	if err := m.sync(ctx); err != nil {
		return nil, err
	}
	return m, nil
}

func (m *ManagedCertificate) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	return m.cert.Load(), nil
}

// Start reads the Secret again every certResync until ctx ends, renewing
// the certificate when it comes due and serving another replica's renewal.
func (m *ManagedCertificate) Start(ctx context.Context) error {
	t := time.NewTicker(certResync)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			if err := m.sync(ctx); err != nil {
				logf.FromContext(ctx).Error(err, "checking the proxy's certificate")
			}
		}
	}
}

// NeedLeaderElection is false: every replica serves the proxy.
func (m *ManagedCertificate) NeedLeaderElection() bool { return false }

func (m *ManagedCertificate) sync(ctx context.Context) error {
	key := types.NamespacedName{Namespace: m.namespace, Name: CertSecretName}
	var data map[string][]byte
	// A replica that loses a race to write the Secret reads the winner's.
	err := retry.OnError(retry.DefaultRetry, lostRace, func() error {
		s := &corev1.Secret{}
		found, err := kube.Get(ctx, m.client, key, s)
		if err != nil {
			return err
		}
		var changed bool
		if data, changed, err = renew(s.Data, m.names, time.Now()); err != nil || !changed {
			return err
		}
		if !found {
			return m.client.Create(ctx, &corev1.Secret{
				Namespace: m.namespace, Name: CertSecretName, Type: corev1.SecretTypeTLS, Data: data,
			})
		}
		s.Data = data
		return m.client.Update(ctx, s)
	})
	if err != nil {
		return fmt.Errorf("syncing the proxy's certificate with Secret %s: %w", key, err)
	}
	cert, err := tls.X509KeyPair(data[corev1.TLSCertKey], data[corev1.TLSPrivateKeyKey])
	if err != nil {
		return err
	}
	if err := m.publishCA(ctx, data[caCertKey]); err != nil {
		return err
	}
	m.cert.Store(&cert)
	return nil
}

func (m *ManagedCertificate) publishCA(ctx context.Context, caPEM []byte) error {
	err := retry.OnError(retry.DefaultRetry, lostRace, func() error {
		cm := &corev1.ConfigMap{Namespace: m.namespace, Name: CAConfigMapName}
		_, err := controllerutil.CreateOrUpdate(ctx, m.client, cm, func() error {
			if cm.Data == nil {
				cm.Data = map[string]string{}
			}
			cm.Data[caCertKey] = string(caPEM)
			return nil
		})
		return err
	})
	if err != nil {
		return fmt.Errorf("publishing the proxy's CA in ConfigMap %s/%s: %w", m.namespace, CAConfigMapName, err)
	}
	return nil
}

func lostRace(err error) bool { return apierrors.IsAlreadyExists(err) || apierrors.IsConflict(err) }

// renew returns data unchanged while its serving certificate chains to its
// CA for every name with renewBefore left. Otherwise it returns a new
// serving certificate, with a new CA when data has none or its CA would
// expire before that certificate.
func renew(data map[string][]byte, names []string, now time.Time) (map[string][]byte, bool, error) {
	ca, err := tls.X509KeyPair(data[caCertKey], data[caKeyKey])
	newCA := err != nil || !ca.Leaf.IsCA || ca.Leaf.NotAfter.Before(now.Add(certLifetime))
	if !newCA && servable(data, ca.Leaf, names, now) {
		return data, false, nil
	}
	// Backdated, so a client whose clock is behind accepts them.
	notBefore := now.Add(-time.Hour)
	next := map[string][]byte{caCertKey: data[caCertKey], caKeyKey: data[caKeyKey]}
	if newCA {
		next[caCertKey], next[caKeyKey], err = issue(&x509.Certificate{
			Subject:   pkix.Name{CommonName: CAConfigMapName},
			NotBefore: notBefore, NotAfter: now.Add(caLifetime),
			IsCA: true, BasicConstraintsValid: true, MaxPathLenZero: true,
			KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		}, nil)
		if err != nil {
			return nil, false, err
		}
		if ca, err = tls.X509KeyPair(next[caCertKey], next[caKeyKey]); err != nil {
			return nil, false, err
		}
	}
	next[corev1.TLSCertKey], next[corev1.TLSPrivateKeyKey], err = issue(&x509.Certificate{
		Subject:   pkix.Name{CommonName: names[0]},
		DNSNames:  names,
		NotBefore: notBefore, NotAfter: now.Add(certLifetime),
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}, &ca)
	if err != nil {
		return nil, false, err
	}
	return next, true, nil
}

// servable reports whether data's serving certificate chains to ca for
// every name, with renewBefore left.
func servable(data map[string][]byte, ca *x509.Certificate, names []string, now time.Time) bool {
	cert, err := tls.X509KeyPair(data[corev1.TLSCertKey], data[corev1.TLSPrivateKeyKey])
	if err != nil || cert.Leaf.NotAfter.Before(now.Add(renewBefore)) {
		return false
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	for _, name := range names {
		if _, err := cert.Leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: name, CurrentTime: now}); err != nil {
			return false
		}
	}
	return true
}

// issue returns a certificate from template for a new key, in PEM, signed
// by parent or else by itself.
func issue(template *x509.Certificate, parent *tls.Certificate) (certPEM, keyPEM []byte, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	issuer, signer := template, any(key)
	if parent != nil {
		issuer, signer = parent.Leaf, parent.PrivateKey
	}
	der, err := x509.CreateCertificate(rand.Reader, template, issuer, &key.PublicKey, signer)
	if err != nil {
		return nil, nil, err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), nil
}
