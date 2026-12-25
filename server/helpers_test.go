package server

import (
	"slices"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/optest"
	"github.com/qumine/operator/queue"
	"github.com/qumine/operator/serverclass"
)

var indexes = slices.Concat(serverclass.Indexes, queue.Indexes, Indexes)

var (
	fakes          = optest.Fake(indexes)
	fakeClient     = fakes.Client
	fakeClientWith = fakes.ClientWith
	failingReads   = fakes.FailingReads
)

// identifiedServer is a server on the class of the same name, with the UID the
// API server would have given it.
func identifiedServer(name string) *v1alpha1.MinecraftServer {
	srv := optest.NewServer(name, name)
	srv.UID = "8f2b9a1e-4c3d-4e5f-9a6b-7c8d9e0f1a2b"
	return srv
}
