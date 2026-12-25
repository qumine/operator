package optest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// InstallOperator installs the operator's namespace, ServiceAccount, roles and
// bindings from the shipped manifests in configDir. It returns cfg acting as
// that ServiceAccount, so a manager under test has only the shipped
// permissions.
func InstallOperator(ctx context.Context, cfg *rest.Config, configDir string) (*rest.Config, error) {
	admin, err := client.New(cfg, client.Options{})
	if err != nil {
		return nil, err
	}
	for _, file := range []string{"manager/manager.yaml", "rbac/role.yaml"} {
		if err := InstallManifest(ctx, admin, filepath.Join(configDir, file)); err != nil {
			return nil, err
		}
	}
	operator := rest.CopyConfig(cfg)
	operator.Impersonate.UserName = "system:serviceaccount:" + OperatorNamespace + ":qumine-operator"
	return operator, nil
}

// InstallManifest creates every object in a YAML file.
func InstallManifest(ctx context.Context, c client.Client, file string) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	dec := utilyaml.NewYAMLOrJSONDecoder(f, 4096)
	for {
		u := &unstructured.Unstructured{}
		if err := dec.Decode(&u.Object); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return fmt.Errorf("decoding %s: %w", file, err)
		}
		if len(u.Object) == 0 {
			continue
		}
		if err := c.Create(ctx, u); err != nil {
			return fmt.Errorf("%s: creating %s %s: %w", file, u.GetKind(), u.GetName(), err)
		}
	}
}
