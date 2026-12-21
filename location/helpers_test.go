package location

import (
	"slices"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/qumine/operator/backup"
	"github.com/qumine/operator/optest"
	"github.com/qumine/operator/serverclass"
)

// indexes are those the location controller reads, with the class
// controller's, which one test runs beside it.
var indexes = slices.Concat(serverclass.Indexes, backup.Indexes, Indexes)

func fakeClient(objs ...client.Object) client.Client {
	return fakeBuilder(objs...).Build()
}

func fakeBuilder(objs ...client.Object) *fake.ClientBuilder {
	return optest.Builder(indexes, objs...)
}

func failingReads(t *testing.T, failing client.Object, objs ...client.Object) client.Client {
	t.Helper()
	return optest.FailingReads(t, fakeBuilder(objs...), failing)
}
