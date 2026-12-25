package restore

import (
	"context"
	"slices"

	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/backup"
	"github.com/qumine/operator/optest"
	"github.com/qumine/operator/queue"
	"github.com/qumine/operator/server"
	"github.com/qumine/operator/serverclass"
)

// indexes are those the restore controller reads, with those of the server
// and backup controllers some tests run beside it.
var indexes = slices.Concat(serverclass.Indexes, queue.Indexes, server.Indexes, backup.Indexes, Indexes)

var (
	fakes          = optest.Fake(indexes)
	fakeClient     = fakes.Client
	fakeClientWith = fakes.ClientWith
	snapshotClient = fakes.SnapshotClient
)

func backupReconciler(c client.Client, mem *optest.MemoryStore, fa *optest.Agents) *backup.Reconciler {
	return &backup.Reconciler{Client: c, APIReader: c, Agents: optest.Keyring, AgentClient: fa, OperatorNamespace: optest.OperatorNamespace, OperatorImage: "qumine/operator:test",
		Stores: func(context.Context, *v1alpha1.MinecraftBackupLocation) (backup.Bucket, error) { return mem, nil }}
}
