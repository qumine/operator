package v1

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"
)

// TestReservedNamesMatchCRD checks that the predicates' lists hold exactly
// the literals of the CEL rules that reject the same names at admission.
func TestReservedNamesMatchCRD(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "charts", "operator", "crds", "qumine.io_minecraftservers.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var crd apiextensionsv1.CustomResourceDefinition
	if err := yaml.Unmarshal(data, &crd); err != nil {
		t.Fatalf("parsing the MinecraftServer CRD: %v", err)
	}
	spec := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"]
	literals := func(items apiextensionsv1.JSONSchemaProps, re string) []string {
		var out []string
		for _, r := range items.Items.Schema.XValidations {
			for _, m := range regexp.MustCompile(re).FindAllStringSubmatch(r.Rule, -1) {
				for _, l := range regexp.MustCompile(`'([^']*)'`).FindAllStringSubmatch(strings.Join(m[1:], " "), -1) {
					out = append(out, l[1])
				}
			}
		}
		return slices.Sorted(slices.Values(out))
	}
	pumpkin := func(re string) []string {
		var rules apiextensionsv1.ValidationRules
		for _, r := range spec.XValidations {
			if strings.Contains(r.Rule, "self.properties.all(p, ") {
				rules = append(rules, r)
			}
		}
		return literals(apiextensionsv1.JSONSchemaProps{Items: &apiextensionsv1.JSONSchemaPropsOrArray{Schema: &apiextensionsv1.JSONSchemaProps{XValidations: rules}}}, re)
	}
	props, sysProps := spec.Properties["properties"], spec.Properties["jvm"].Properties["systemProperties"]
	for _, tc := range []struct {
		name        string
		inCEL, inGo []string
	}{
		{"reservedProperties", literals(props, `self\.name in (\[[^\]]*\])|self\.name != ('[^']*')`), reservedProperties},
		{"reservedPropertyPrefixes", literals(props, `self\.name\.startsWith\(('[^']*')\)`), reservedPropertyPrefixes},
		{"reservedPumpkinProperties", pumpkin(`p\.name in (\[[^\]]*\])`), reservedPumpkinProperties},
		{"reservedPumpkinPropertyPrefixes", pumpkin(`p\.name\.startsWith\(('[^']*')\)`), reservedPumpkinPropertyPrefixes},
		{"reservedSystemPropertyPrefixes", literals(sysProps, `(\[[^\]]*\])\.exists\(p, self\.name\.lowerAscii\(\)\.startsWith\(p\)\)`), reservedSystemPropertyPrefixes},
		{"reservedSystemPropertySubstrings", literals(sysProps, `self\.name\.lowerAscii\(\)\.contains\(('[^']*')\)`), reservedSystemPropertySubstrings},
	} {
		if want := slices.Sorted(slices.Values(tc.inGo)); len(tc.inCEL) == 0 || !slices.Equal(tc.inCEL, want) {
			t.Errorf("%s = %q, but the CEL rules list %q", tc.name, want, tc.inCEL)
		}
	}
}
