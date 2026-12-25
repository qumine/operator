package backup

import (
	"context"
	"slices"

	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/optest"
	"github.com/qumine/operator/queue"
	"github.com/qumine/operator/server"
	"github.com/qumine/operator/serverclass"
)

var indexes = slices.Concat(serverclass.Indexes, queue.Indexes, server.Indexes, Indexes)

var (
	fakes          = optest.Fake(indexes)
	fakeClient     = fakes.Client
	fakeClientWith = fakes.ClientWith
	fakeBuilder    = fakes.Builder
	snapshotClient = fakes.SnapshotClient
)

func newFakeAgents() *optest.Agents { return optest.NewAgents(optest.NewMemoryStore()) }

// backupObjects are a running server whose class backs up to an object
// store, and a manual backup of it.
func backupObjects() (*v1alpha1.MinecraftBackup, []client.Object) {
	b, objs := optest.BackupObjects()
	srv := objs[0].(*v1alpha1.MinecraftServer)
	objs = append(objs, server.AgentTokenSecret(srv, optest.Keyring.Token(srv)))
	b.Finalizers = []string{Finalizer}
	return b, objs
}

func backupReconciler(c client.Client, mem *optest.MemoryStore, fa *optest.Agents) *Reconciler {
	return &Reconciler{Client: c, APIReader: c, Agents: optest.Keyring, AgentClient: fa, OperatorNamespace: optest.OperatorNamespace, OperatorImage: "qumine/operator:test",
		Stores: func(context.Context, *v1alpha1.MinecraftBackupLocation) (Bucket, error) { return mem, nil }}
}
