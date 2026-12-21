// Package kube is how the operator talks to the API server: reads that tell
// an absent object from a failed read, and writes that change only what the
// operator owns.
package kube

import (
	"context"
	"fmt"
	"regexp"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Get reads obj and reports whether it exists. Only NotFound means absent:
// acting on an object a failed read could not see would rewrite or delete
// what is there.
func Get(ctx context.Context, c client.Reader, key types.NamespacedName, obj client.Object) (bool, error) {
	return get(ctx, c, key, obj)
}

// Share the immutable option list so each read avoids a variadic slice allocation.
var readOnlyGet = []client.GetOption{client.UnsafeDisableDeepCopy}

// GetReadOnly avoids a deep copy when reading from the informer cache.
// Neither obj nor any nested fields may be mutated. A live reader still
// reads directly from the API server.
func GetReadOnly(ctx context.Context, c client.Reader, key types.NamespacedName, obj client.Object) (bool, error) {
	return get(ctx, c, key, obj, readOnlyGet...)
}

func get(ctx context.Context, c client.Reader, key types.NamespacedName, obj client.Object, opts ...client.GetOption) (bool, error) {
	err := c.Get(ctx, key, obj, opts...)
	if err == nil {
		return true, nil
	}
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	return false, fmt.Errorf("reading %T %s: %w", obj, key, err)
}

// authorizerDenial is how the API server words a request its authorizer
// denied; admission refusals word their own reason.
var authorizerDenial = regexp.MustCompile(` is forbidden: User ".*" cannot `)

// Refused reports a request that admission refused: a quota, a LimitRange,
// Pod Security or an admission policy. The operator's own missing RBAC is
// Forbidden too, but an error; only the message tells them apart.
func Refused(err error) bool {
	return apierrors.IsForbidden(err) && !authorizerDenial.MatchString(err.Error())
}

// MatchingField builds a single-term selector without an intermediate map.
func MatchingField(field, value string) client.MatchingFieldsSelector {
	return client.MatchingFieldsSelector{Selector: fields.OneTermEqualSelector(field, value)}
}

// Index is a field index of the manager's cache.
type Index struct {
	Object  client.Object
	Field   string
	Extract client.IndexerFunc
}

// NamespaceTerminating reports a namespace being deleted: it deletes what
// it holds, and nothing can be created in it.
func NamespaceTerminating(ctx context.Context, c client.Reader, name string) (bool, error) {
	ns := &corev1.Namespace{}
	found, err := Get(ctx, c, types.NamespacedName{Name: name}, ns)
	return found && !ns.DeletionTimestamp.IsZero(), err
}

// The CSI snapshot API, used unstructured so the operator runs without the
// snapshot CRDs installed.
var (
	VolumeSnapshotGVK      = schema.GroupVersionKind{Group: "snapshot.storage.k8s.io", Version: "v1", Kind: "VolumeSnapshot"}
	VolumeSnapshotClassGVK = schema.GroupVersionKind{Group: "snapshot.storage.k8s.io", Version: "v1", Kind: "VolumeSnapshotClass"}
)
