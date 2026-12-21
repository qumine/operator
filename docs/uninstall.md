# Retire a world or uninstall Operator

**To keep playing later, [stop the server](lifecycle.md#control-a-world).** Stopping keeps its claim. Deleting a MinecraftServer asks the controller to delete its PVCs. The quickstart `local` class has no backup storage and can lose the world without a final backup. Namespace deletion can bypass final capture even on a protected class. Uninstalling removes management and can strand workloads and finalizers.

## Inventory and preserve data

```sh
kubectl config current-context
kubectl get minecraftservers,minecraftbackups,minecraftrestores,pvc -A
kubectl get minecraftserverclasses,minecraftruntimecatalogs,minecraftbackuplocations
kubectl -n default describe minecraftserver survival
```

Pause automation that might recreate resources. Let active operations finish. Save the desired manifests, catalog digests, packs and access settings securely. [Set up storage](backups.md), [capture each world](restore.md) and verify an independent copy by restoring it separately. For object storage use the [download endpoint](proxy.md#endpoint-reference) and compare SHA-256. For snapshots arrange a provider export. Keep the controller, credentials, operator key, class, catalog, namespace and storage available throughout cleanup.

## Delete only a retired world

Only after confirming the copy and accepting PVC deletion, run this for the intended world.

```sh
kubectl -n default delete minecraftserver survival --wait=false
kubectl -n default get minecraftserver,minecraftbackup,pvc
```

An initialized world with class storage and `finalBackup: true` normally waits for its own completed Final backup from the stopped volume. Disabling it waives that protection. A missing class, failed capture or conflicting backup can block deletion. Inspect events and the backup, fix class or storage access and let the controller finish. Confirm ownership before removing a failed operation for retry. Never strip finalizers to speed up deletion. Check PVC disappearance and the underlying volume’s reclaim policy separately.

## Remove an installation

1. Repeat the inventory across **all** namespaces. If you need managed backups for later restores, keep Operator and their locations running. Deleting a MinecraftBackup normally deletes the archive or snapshot. Server deletion also [limits retention](schedules.md). Namespace deletion can leave archives subject to the orphan sweep.
2. Once copies are safe, let retention expire or explicitly delete only retired restores and backups. Wait for finalizers. Retire unused classes, locations and catalogs by name after checking references. Locations can stay protected while backups exist. Confirm no worlds, operations, data claims or dependent clients still need the installation.
3. For the quickstart Helm release, check `helm status manager -n qumine-system`, then run `helm uninstall manager -n qumine-system --wait`. Helm retains CRDs. For manifest installs, use the original verified bundle as an inventory. Remove the controller Deployment and proxy Service by name, then only its dedicated admission binding, policy, role bindings, roles and ServiceAccount after checking ownership. Review generated Secrets and ConfigMaps separately.
4. **Never delete the full install bundle or CRD bundle as cleanup.** CRD deletion erases stored resources cluster-wide. Leave shared namespaces, storage infrastructure, Gateway, its CRDs and unrelated grants alone. Retain the six definitions for reinstalls. If management was removed prematurely, reinstall a compatible controller with its original settings and credentials before resuming.
