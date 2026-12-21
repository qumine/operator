package server

import (
	"slices"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/qumine/operator/optest"
	"github.com/qumine/operator/queue"
	"github.com/qumine/operator/serverclass"
)

var indexes = slices.Concat(serverclass.Indexes, queue.Indexes, Indexes)

func fakeClient(objs ...client.Object) client.Client {
	return fakeClientWith(interceptor.Funcs{}, objs...)
}

func fakeClientWith(funcs interceptor.Funcs, objs ...client.Object) client.Client {
	return fakeBuilder(objs...).WithInterceptorFuncs(funcs).Build()
}

func fakeBuilder(objs ...client.Object) *fake.ClientBuilder {
	return optest.Builder(indexes, objs...)
}

func failingReads(t *testing.T, failing client.Object, objs ...client.Object) client.Client {
	t.Helper()
	return optest.FailingReads(t, fakeBuilder(objs...), failing)
}
