// Package agent talks to the agent in server Pods (api/agent/v1).
package agent

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
)

// KeySecretName holds the key agent tokens are derived from.
const KeySecretName = "qumine-operator-key"

const keyField = "agent-token-key"

// Keyring derives each server's agent token from one key, so the operator
// writes tokens into server namespaces without reading Secrets there.
// Rotating the key Secret and restarting the operator rotates every token.
type Keyring struct {
	key []byte
}

func NewKeyring(key []byte) *Keyring { return &Keyring{key: key} }

// Token is bound to the server's UID, so a recreated server with the same
// name gets a different token.
func (k *Keyring) Token(srv *v1alpha1.MinecraftServer) string {
	mac := hmac.New(sha256.New, k.key)
	fmt.Fprintf(mac, "%s/%s/%s", srv.Namespace, srv.Name, srv.UID)
	return hex.EncodeToString(mac.Sum(nil))
}

// LoadOrCreateKey needs an uncached client.
func LoadOrCreateKey(ctx context.Context, c client.Client, namespace string) ([]byte, error) {
	var s corev1.Secret
	err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: KeySecretName}, &s)
	if err == nil {
		if key := s.Data[keyField]; len(key) >= 32 {
			return key, nil
		}
		return nil, fmt.Errorf("secret %s/%s has no %q of at least 32 bytes", namespace, KeySecretName, keyField)
	}
	if !apierrors.IsNotFound(err) {
		return nil, err
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	s = corev1.Secret{
		Namespace: namespace, Name: KeySecretName,
		Data: map[string][]byte{keyField: key},
	}
	if err := c.Create(ctx, &s); apierrors.IsAlreadyExists(err) {
		// Another replica won the race.
		return LoadOrCreateKey(ctx, c, namespace)
	} else if err != nil {
		return nil, err
	}
	return key, nil
}
