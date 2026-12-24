package kube_test

import (
	"testing"

	"github.com/qumine/operator/kube"
	"github.com/qumine/operator/optest"
)

const finalizer = "qumine.io/server"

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
