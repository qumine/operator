package kube_test

import (
	"context"
	"slices"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/qumine/operator/kube"
	"github.com/qumine/operator/optest"
)

const finalizer = "qumine.io/server"

// Reapplying an existing finalizer must preserve other controllers' ordering
// and avoid a write that could conflict with a newer resource version.
func TestSetFinalizerWritesOnlyAChange(t *testing.T) {
	srv := optest.NewServer("finalized", "finalized")
	srv.Finalizers = []string{finalizer, "example.com/other"}
	var patches int
	c := optest.Builder(nil, srv).WithInterceptorFuncs(interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
		patches++
		return c.Patch(ctx, obj, patch, opts...)
	}}).Build()
	if err := c.Get(t.Context(), optest.Key(srv.Name), srv); err != nil {
		t.Fatal(err)
	}
	if err := kube.SetFinalizer(t.Context(), c, srv, finalizer, true); err != nil || patches != 0 ||
		!slices.Equal(srv.Finalizers, []string{finalizer, "example.com/other"}) {
		t.Errorf("setting a set finalizer: %d patches, finalizers %v (%v); want none and the same order", patches, srv.Finalizers, err)
	}
	srv.Finalizers = []string{"example.com/other"}
	if err := kube.SetFinalizer(t.Context(), c, srv, finalizer, true); err != nil || patches != 1 {
		t.Errorf("adding the finalizer: %d patches (%v), want one", patches, err)
	}
}

// A pass working from a stale cache removes its finalizer from an object
// that is already gone: that removal is done, not an error to retry.
func TestRemovingAFinalizerFromAGoneObject(t *testing.T) {
	srv := optest.NewServer("gone", "gone")
	srv.Finalizers = []string{finalizer}
	c := optest.Builder(nil).Build()
	if err := kube.SetFinalizer(t.Context(), c, srv, finalizer, false); err != nil {
		t.Errorf("removing the finalizer of a deleted server: %v", err)
	}
}
