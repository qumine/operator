// Package optest holds the fakes and fixtures the operator's tests share.
package optest

import (
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	gatewayv1alpha1 "github.com/qumine/operator/api/gateway/v1alpha1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/kube"
)

// Scheme registers only the API groups these fixtures use. The fake
// client rebuilds a REST mapper from the scheme on each managed write.
var Scheme = scheme()

func scheme() *runtime.Scheme {
	s := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		corev1.AddToScheme, appsv1.AddToScheme, batchv1.AddToScheme,
		coordinationv1.AddToScheme, networkingv1.AddToScheme,
		v1alpha1.AddToScheme, gatewayv1alpha1.AddToScheme, gwapiv1.Install,
	} {
		if err := add(s); err != nil {
			panic(err)
		}
	}
	// Fake clients would otherwise add the snapshot kinds to the shared
	// scheme while the manager reads it.
	s.AddKnownTypeWithName(kube.VolumeSnapshotGVK, &unstructured.Unstructured{})
	s.AddKnownTypeWithName(kube.VolumeSnapshotGVK.GroupVersion().WithKind("VolumeSnapshotList"), &unstructured.UnstructuredList{})
	return s
}

// Fake builds fake APIs with these indexes. A test package binds its methods
// to its controllers' indexes.
type Fake []kube.Index

func (f Fake) Builder(objs ...client.Object) *fake.ClientBuilder { return Builder(f, objs...) }

func (f Fake) Client(objs ...client.Object) client.Client { return f.Builder(objs...).Build() }

func (f Fake) ClientWith(funcs interceptor.Funcs, objs ...client.Object) client.Client {
	return f.Builder(objs...).WithInterceptorFuncs(funcs).Build()
}

// SnapshotClient is a fake API with the CSI snapshot API installed.
func (f Fake) SnapshotClient(objs ...client.Object) client.Client {
	return f.Builder(objs...).WithRESTMapper(SnapshotMapper()).Build()
}

// Builder is a fake API with indexes, for passes that must be driven one at
// a time or need a write to fail.
func Builder(indexes []kube.Index, objs ...client.Object) *fake.ClientBuilder {
	b := fake.NewClientBuilder().WithScheme(Scheme).WithReturnManagedFields().WithObjects(objs...).
		WithStatusSubresource(&v1alpha1.MinecraftServer{}, &v1alpha1.MinecraftRestore{}, &v1alpha1.MinecraftBackup{},
			&v1alpha1.MinecraftServerClass{}, &v1alpha1.MinecraftBackupLocation{})
	for _, i := range indexes {
		b = b.WithIndex(i.Object, i.Field, i.Extract)
	}
	return b
}
