package job

import (
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/optest"
	"github.com/qumine/operator/workload"
)

// Jobs on a volume without a StatefulSet (a bootstrap restore, or a final
// backup after a foreground cascade) still run in the class's sandbox, on
// its nodes (a bootstrap restore's Job provisions the first volume), and
// can pull a private image.
func TestJobPodSettingsWithoutStatefulSet(t *testing.T) {
	tolerations := []corev1.Toleration{{Key: "games", Operator: corev1.TolerationOpExists}}
	class := &v1alpha1.MinecraftServerClass{Name: "sandboxed",
		Spec: v1alpha1.MinecraftServerClassSpec{CatalogName: "private",
			Placement: &v1alpha1.Placement{RuntimeClassName: new(v1alpha1.ObjectName("gvisor")),
				NodeSelector: map[string]string{corev1.LabelTopologyZone: "zone-a"}, Tolerations: tolerations}}}
	catalog := &v1alpha1.MinecraftRuntimeCatalog{Name: "private",
		Spec: v1alpha1.MinecraftRuntimeCatalogSpec{ImagePullSecretRef: &v1alpha1.OperatorSecretReference{Name: "registry"}}}
	c := fake.NewClientBuilder().WithScheme(optest.Scheme).WithObjects(catalog).Build()
	s, err := PodSettingsFor(t.Context(), c, optest.Server(), class, workload.Volume{})
	if err != nil || s.PullSecret != "qumine-pull-private" || s.RuntimeClassName != "gvisor" ||
		s.NodeSelector[corev1.LabelTopologyZone] != "zone-a" || !reflect.DeepEqual(s.Tolerations, tolerations) {
		t.Errorf("PodSettingsFor = %+v, %v", s, err)
	}
}
