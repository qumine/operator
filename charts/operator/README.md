# QuMine Operator Helm chart

Manage Minecraft servers, persistent worlds, backups and restores on Kubernetes.

Install the latest stable chart with its matching controller image.

```sh
helm install manager oci://ghcr.io/qumine/charts/qumine-operator \
  -n qumine-system --create-namespace --wait
```

The chart runs the image of its own release. To follow `ghcr.io/qumine/operator:latest` instead, set `image.tag=latest` and `image.pullPolicy=Always`. Kubernetes resolves the tag when a container starts, so a new image alone does not restart Pods.

- [Install the operator](https://operator.qumine.io/docs/helm/)
- [Create a server](https://operator.qumine.io/docs/)
- [Pair with QuMine Gateway](https://operator.qumine.io/docs/gateway/)
- [Browse chart defaults](values.yaml)
- [Plan an upgrade](https://operator.qumine.io/docs/helm/#upgrade-precautions)
