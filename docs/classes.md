# Choose a class and catalog

A cluster administrator installs a [digest-pinned catalog and class](quickstart.md#2-choose-the-server-images). A server owner selects the class with `spec.className`. Check what the class offers before creating a world.

```sh
kubectl get minecraftserverclasses
kubectl describe minecraftserverclass local
kubectl get minecraftruntimecatalog default -o yaml
```

Check `Ready` on the class and separately on its backup location. Inspect `spec.images` for an active matching software type, exact version and loader. For other Java builds see [flexible catalogs](software.md#flexible-java-catalogs). To build a closed catalog, see [Server image selection](https://server.qumine.io/docs/images/#catalog). This example reproduces one Paper entry. Review the digest against the [published catalog](https://github.com/qumine/server/releases/latest/download/catalog.yaml) before adoption.

```yaml
apiVersion: qumine.io/v1alpha1
kind: MinecraftRuntimeCatalog
metadata: {name: paper-only}
spec:
  images:
    - type: Paper
      version: "26.3"
      build: "277"
      dataVersion: 5023
      image: ghcr.io/qumine/server@sha256:e72fe7ec7bf89aea94462501e33841206834b6a01780e2e0a9be53c24762a549
```

To use this catalog, create it first and set `spec.catalogName: paper-only` on a new class. Choose the StorageClass before provisioning. Omission uses the cluster default. A class change affects every server using it and does not migrate existing claims. Keep old image digests and content available for recovery.

| Goal | Class configuration |
| --- | --- |
| Private server or namespace proxy | Omit `exposure` as in the quickstart |
| One public Service per world | [NodePort or LoadBalancer](helm.md#choose-how-servers-connect) |
| Shared hostnames and idle sleep | [Gateway exposure](gateway.md) |
| Scheduled and deletion protection | [Backup location](backups.md) independent of exposure |

Omit `className` only when exactly one class has the annotation `qumine.io/is-default-class: "true"`. Zero or multiple defaults prevent resolution. Moving that annotation can move every implicit selection. Inspect `status.appliedClass` on the server.
