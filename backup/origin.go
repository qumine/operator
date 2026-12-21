package backup

import (
	"context"
	"errors"
	"net/url"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
	"github.com/qumine/operator/workload"
)

const originKey = "backup-origin"

// Derive the exact authority from the trusted store's output. The SDK may
// add a bucket subdomain or select a regional endpoint. Never copy a signed
// path or query into the long-lived agent Secret.
func uploadOrigin(parts []string) (string, error) {
	var origin string
	for _, part := range parts {
		u, err := url.Parse(part)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
			return "", errors.New("expected a signed HTTPS upload URL")
		}
		current := u.Scheme + "://" + u.Host
		if origin != "" && origin != current {
			return "", errors.New("object store returned mixed upload origins")
		}
		origin = current
	}
	if origin == "" {
		return "", errors.New("object store returned no upload URLs")
	}
	return origin, nil
}

// The server controller owns the token. Patch only our key with a distinct
// field manager, so a token rotation and a backup can coexist.
func (r *Reconciler) pinUploadOrigin(ctx context.Context, srv *v1alpha1.MinecraftServer, backupUID, origin string) error {
	var secret corev1.Secret
	key := client.ObjectKey{Namespace: srv.Namespace, Name: workload.AgentTokenName(srv)}
	if err := r.APIReader.Get(ctx, key, &secret); err != nil {
		return err
	}
	if !metav1.IsControlledBy(&secret, srv) || len(secret.Data["token"]) == 0 {
		return errors.New("expected the server's agent token Secret")
	}
	value := backupUID + "\n" + origin
	if string(secret.Data[originKey]) == value {
		return nil
	}
	patch := client.MergeFromWithOptions(secret.DeepCopy(), client.MergeFromWithOptimisticLock{})
	secret.Data[originKey] = []byte(value)
	return r.Patch(ctx, &secret, patch, client.FieldOwner("qumine-backup-origin"))
}
