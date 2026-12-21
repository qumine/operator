package restore

import (
	"context"
	"slices"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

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

func fakeClient(objs ...client.Object) client.Client {
	return fakeClientWith(interceptor.Funcs{}, objs...)
}

func fakeClientWith(funcs interceptor.Funcs, objs ...client.Object) client.Client {
	return fakeBuilder(objs...).WithInterceptorFuncs(funcs).Build()
}

// snapshotClient is a fake API with the CSI snapshot API installed.
func snapshotClient(objs ...client.Object) client.Client {
	return fakeBuilder(objs...).WithRESTMapper(optest.SnapshotMapper()).Build()
}

func fakeBuilder(objs ...client.Object) *fake.ClientBuilder {
	return optest.Builder(indexes, objs...)
}

func backupReconciler(c client.Client, mem *optest.MemoryStore, fa *optest.Agents) *backup.Reconciler {
	return &backup.Reconciler{Client: c, APIReader: c, Agents: optest.Keyring, AgentClient: fa, OperatorNamespace: optest.OperatorNamespace, OperatorImage: "qumine/operator:test",
		Stores: func(context.Context, *v1alpha1.MinecraftBackupLocation) (backup.Bucket, error) { return mem, nil }}
}
