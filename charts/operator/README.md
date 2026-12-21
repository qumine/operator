# QuMine Operator Helm chart

Manage Minecraft servers, persistent worlds, backups and restores on Kubernetes.

Install the latest stable chart with its matching controller image.

```sh
helm install manager oci://ghcr.io/qumine/charts/qumine-operator \
  -n qumine-system --create-namespace --wait
```

The image defaults to `appVersion` and `IfNotPresent`. For an explicit `ghcr.io/qumine/operator:latest` override use `image.tag=latest` with `image.pullPolicy=Always`. The tag resolves at container startup. Registry updates alone do not restart Pods.

- [Install the operator](https://operator.qumine.io/docs/helm/)
- [Create a server](https://operator.qumine.io/docs/)
- [Pair with QuMine Gateway](https://operator.qumine.io/docs/gateway/)
- [Browse chart defaults](values.yaml)
- [Plan an upgrade](https://operator.qumine.io/docs/helm/#upgrade-precautions)
