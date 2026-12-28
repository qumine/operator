# Choose a class and catalog

A cluster administrator installs a [digest-pinned catalog and class](quickstart.md#2-choose-the-server-images). A server owner selects the class with `spec.className`. Check what the class offers before creating a world.

```sh
kubectl get minecraftserverclasses
kubectl describe minecraftserverclass local
kubectl get minecraftruntimecatalog default -o yaml
```

Check `Ready` on the class and on its backup location. In the catalog's `spec.images`, look for your software type, exact version and loader in an entry that is not deprecated. For other Java builds, see [flexible catalogs](software.md#flexible-java-catalogs). To build a closed catalog, see [Server image selection](https://server.qumine.io/docs/images/#catalog).

This example catalog offers a single Paper version. Compare the digest with the [published catalog](https://github.com/qumine/server/releases/latest/download/catalog.yaml) before you use it.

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
      image: ghcr.io/qumine/server@sha256:784f6b9c36e0f325406db611e77b4248a41de939017ae997cee913c9ce525b33
```

Create the catalog, then set `spec.catalogName: paper-only` on a new class. Set the StorageClass before you create servers, or the class uses the cluster default. A class change affects every server using it and does not migrate existing claims. Keep old image digests and content available for recovery.

| Goal | Class configuration |
| --- | --- |
| Private server or namespace proxy | Omit `exposure` as in the quickstart |
| One public Service per world | [NodePort or LoadBalancer](helm.md#choose-how-servers-connect) |
| Shared hostnames and idle sleep | [Gateway exposure](gateway.md) |
| Scheduled and deletion protection | [Backup location](backups.md) independent of exposure |

Omit `className` only when exactly one class has the annotation `qumine.io/is-default-class: "true"`. With none or several, the class cannot be resolved. Moving the annotation can move every server that omits `className`. `status.appliedClass` on the server shows the class in effect.
