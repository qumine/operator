package backup

import (
	"context"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/objectstore"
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
	objs = append(objs, server.AgentTokenSecret(srv, optest.Keyring.Token(srv)), server.JobNetworkPolicy(srv, optest.Network))
	b.Finalizers = []string{Finalizer}
	return b, objs
}

func backupReconciler(c client.Client, mem *optest.MemoryStore, fa *optest.Agents) *Reconciler {
	return &Reconciler{Client: c, APIReader: c, Agents: optest.Keyring, AgentClient: fa, OperatorNamespace: optest.OperatorNamespace, OperatorImage: "qumine/operator:test",
		Stores: func(context.Context, *v1alpha1.MinecraftBackupLocation) (Bucket, error) { return mem, nil }}
}

// withoutPod drops the server's Pod: a stopped server.
func withoutPod(objs []client.Object) []client.Object {
	return slices.DeleteFunc(slices.Clone(objs), func(o client.Object) bool { _, pod := o.(*corev1.Pod); return pod })
}

// runObjectStore makes b a running object-store backup captured by by.
func runObjectStore(b *v1alpha1.MinecraftBackup, by v1alpha1.BackupCapturer) {
	b.Annotations = map[string]string{annClass: "publishing"}
	b.Status = v1alpha1.MinecraftBackupStatus{Phase: v1alpha1.OperationRunning, LocationName: "publishing", Method: v1alpha1.BackupObjectStore,
		CapturedBy: by, ObjectStore: &v1alpha1.BackupObjectStatus{Key: objectstore.OwnKey(b)}}
}

func runPass(t *testing.T, r *Reconciler, b *v1alpha1.MinecraftBackup) {
	t.Helper()
	if _, err := r.reconcile(t.Context(), reconcile.Request{NamespacedName: optest.Key(b.Name)}); err != nil {
		t.Fatal(err)
	}
}
