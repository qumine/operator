# Install with Kubernetes manifests

Choose this method if you manage resources with kubectl or Kustomize. For chart values and opt-in Gateway support, use the [Helm guide](helm.md) instead. Install one controller per cluster.

## Choose a bundle

[Download and verify the release](releases.md). Both files come from the same tag.

| File | Contents |
| --- | --- |
| `qumine-crds.yaml` | Six cluster-wide resource definitions. Use this file to install schemas separately or update them before a controller rollout. |
| `qumine-install.yaml` | The CRDs plus the namespace, permissions, admission policy, controller Deployment and management proxy Service. |

## Install and check readiness

Check the target context first. Wait for the API to recognize the CRDs before starting the controller.

```sh
kubectl config current-context
kubectl apply --server-side -f qumine-crds.yaml
kubectl wait --for=condition=Established --timeout=90s -f qumine-crds.yaml
kubectl apply --server-side -f qumine-install.yaml
kubectl -n qumine-system rollout status deployment/qumine-operator
```

Continue with [the runtime catalog and server class](quickstart.md#2-choose-the-server-images). The controller image manages worlds. The catalog supplies the separate game images.

## Manage changes

The manifest deployment detects the MinecraftRoute CRD at startup. Set `--gateway-integration=false` in your overlay to disable that integration. Review [controller flags](flags.md) and [upgrade precautions](upgrades.md) before changing a running installation.

Keep the CRDs and stored worlds when replacing the controller. Deleting the whole install bundle also deletes the CRDs and their custom resources. Follow [safe removal](uninstall.md).
