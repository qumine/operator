package resolve

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
)

// The fallbacks for unset fields repeat the CRDs' defaults. Unit tests build
// objects without an API server, so they only ever see the fallbacks, and a
// real object only the defaults.
func TestDefaultsMatchTheCRDs(t *testing.T) {
	spec := func(plural string) apiextensionsv1.JSONSchemaProps {
		t.Helper()
		data, err := os.ReadFile(filepath.Join("..", "charts", "operator", "crds", "qumine.io_"+plural+".yaml"))
		if err != nil {
			t.Fatal(err)
		}
		var crd apiextensionsv1.CustomResourceDefinition
		if err := yaml.Unmarshal(data, &crd); err != nil {
			t.Fatal(err)
		}
		return crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"]
	}
	server, class := spec("minecraftservers"), spec("minecraftserverclasses")
	resources, storage, lifecycle := server.Properties["resources"], server.Properties["storage"], class.Properties["lifecycle"]
	for _, tt := range []struct {
		field string
		crd   *apiextensionsv1.JSON
		want  any
	}{
		{"idleTimeout", server.Properties["idleTimeout"].Default, metav1.Duration{Duration: defaultIdleTimeout}},
		{"resources", resources.Default, v1alpha1.ServerResources{Memory: defaultMemory, CPU: defaultCPU, EphemeralStorage: defaultEphemeralStorage}},
		{"resources.memory", resources.Properties["memory"].Default, defaultMemory},
		{"resources.cpu", resources.Properties["cpu"].Default, defaultCPU},
		{"resources.ephemeralStorage", resources.Properties["ephemeralStorage"].Default, defaultEphemeralStorage},
		{"storage.size", storage.Properties["size"].Default, defaultStorageSize},
		{"lifecycle.stopGracePeriod", lifecycle.Properties["stopGracePeriod"].Default, metav1.Duration{Duration: defaultStopGracePeriod}},
		{"lifecycle.startupTimeout", lifecycle.Properties["startupTimeout"].Default, metav1.Duration{Duration: defaultStartupTimeout}},
	} {
		want, err := json.Marshal(tt.want)
		if err != nil {
			t.Fatal(err)
		}
		if tt.crd == nil {
			t.Errorf("the CRD has no default for %s, want %s", tt.field, want)
			continue
		}
		var got, fallback any
		if err := json.Unmarshal(tt.crd.Raw, &got); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(want, &fallback); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, fallback) {
			t.Errorf("%s falls back to %s, the CRD to %s", tt.field, want, tt.crd.Raw)
		}
	}
}
