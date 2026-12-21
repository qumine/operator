package scenario

import (
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/kube"
	"github.com/qumine/operator/optest"
)

// The operator's finalizer and annotation patches carry those fields alone,
// under the resourceVersion it read: one from a read older than a user's
// spec edit conflicts, and none writes back the spec it read. A catalog is
// written by no reconciler, so only the test races the edit.
func TestPatchesNeverWriteBackASpec(t *testing.T) {
	needEnvtest(t)
	const mark = "test.qumine.io/patched"
	catalog := &v1alpha1.MinecraftRuntimeCatalog{Name: unique("patched"),
		Spec: v1alpha1.MinecraftRuntimeCatalogSpec{Images: []v1alpha1.RuntimeImage{
			{Type: v1alpha1.SoftwarePaper, Version: "1.21.4", Image: optest.PaperImage, DataVersion: 4189}}}}
	mustCreate(t, catalog)
	stale := catalog.DeepCopy()
	update(t, catalog, func(c *v1alpha1.MinecraftRuntimeCatalog) {
		c.Spec.Images = append(c.Spec.Images, v1alpha1.RuntimeImage{Type: v1alpha1.SoftwarePaper, Version: "1.21.1", Image: optest.OlderPaper, DataVersion: 3955})
	})
	patches := []struct {
		name  string
		patch func(client.Object) error
	}{
		{"a finalizer", func(o client.Object) error { return kube.SetFinalizer(ctx, k8s, o, mark, true) }},
		{"an annotation", func(o client.Object) error {
			return kube.PatchAnnotations(ctx, k8s, o, func(a map[string]string) { a[mark] = "true" })
		}},
	}
	for _, p := range patches {
		if err := p.patch(stale.DeepCopy()); !apierrors.IsConflict(err) {
			t.Errorf("%s patch from a read before the edit: %v, want a conflict", p.name, err)
		}
		fresh := &v1alpha1.MinecraftRuntimeCatalog{}
		if err := k8s.Get(ctx, client.ObjectKeyFromObject(catalog), fresh); err != nil {
			t.Fatal(err)
		}
		fresh.Spec = stale.Spec // what a patch that wrote back a spec would send
		if err := p.patch(fresh); err != nil {
			t.Fatalf("%s patch: %v", p.name, err)
		}
	}
	if err := k8s.Get(ctx, client.ObjectKeyFromObject(catalog), catalog); err != nil {
		t.Fatal(err)
	}
	if len(catalog.Spec.Images) != 2 || !controllerutil.ContainsFinalizer(catalog, mark) || catalog.Annotations[mark] != "true" {
		t.Errorf("images %d, finalizers %v, annotations %v; want the user's 2 images with the patched fields", len(catalog.Spec.Images),
			catalog.Finalizers, catalog.Annotations)
	}
	if err := kube.SetFinalizer(ctx, k8s, catalog, mark, false); err != nil {
		t.Fatal(err)
	}
	if err := k8s.Delete(ctx, catalog); err != nil {
		t.Fatal(err)
	}
}
