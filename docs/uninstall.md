# Retire a world or uninstall Operator

**To keep playing later, [stop the server](lifecycle.md#control-a-world) instead.** Stopping keeps its claim. Deleting a MinecraftServer also deletes its PVCs. The quickstart `local` class has no backup storage unless you added it, so its worlds can be lost without a final backup. Deleting a namespace can skip the final backup even on a protected class. Uninstalling the operator first leaves workloads unmanaged and can leave finalizers stuck.

## Inventory and preserve data

```sh
kubectl config current-context
kubectl get minecraftservers,minecraftbackups,minecraftrestores,pvc -A
kubectl get minecraftserverclasses,minecraftruntimecatalogs,minecraftbackuplocations
kubectl -n default describe minecraftserver survival
```

Pause automation that might recreate resources and let active operations finish. Save the manifests, catalog digests, packs and access settings securely.

[Set up storage](backups.md), [back up each world](restore.md#take-a-manual-backup) and verify an independent copy by restoring it separately. For object storage, use the [download endpoint](proxy.md#endpoint-reference) and compare SHA-256. For snapshots, arrange a provider export. Keep the controller, credentials, operator key, class, catalog, namespace and storage available throughout cleanup.

## Delete only a retired world

Run this only after you have checked the copy and accept that the PVC is deleted.

```sh
kubectl -n default delete minecraftserver survival --wait=false
kubectl -n default get minecraftserver,minecraftbackup,pvc
```

With class storage and `finalBackup: true`, deleting an initialized world normally waits for its Final backup from the stopped volume. A missing class, failed backup or conflicting backup can block deletion. Read the events and the backup, fix class or storage access and let the controller finish. Before you remove a failed operation to retry, confirm that it belongs to this server. Never strip finalizers to speed up deletion. Afterwards, check that the PVC is gone. The underlying volume follows its reclaim policy.

## Remove an installation

1. Repeat the inventory across **all** namespaces. If you need managed backups for later restores, keep Operator and their locations running. Deleting a MinecraftBackup normally deletes the archive or snapshot. Deleting a server [limits how long its backups are kept](schedules.md#retention-and-safeguards), and deleting a namespace can leave its archives to the orphan sweep.
2. Once your copies are safe, delete only restores and backups you no longer need, or let retention expire. Wait for finalizers. Then delete unused classes, locations and catalogs by name after checking what refers to them. A location stays protected while backups use it. Confirm that no worlds, operations, data claims or clients still need the installation.
3. For the quickstart Helm release, check `helm status manager -n qumine-system`, then run `helm uninstall manager -n qumine-system --wait`. For a manifest install, use the original verified bundle as an inventory. Remove the controller Deployment and proxy Service by name, then its admission binding, policy, role bindings, roles and ServiceAccount after checking that they belong to it. Review generated Secrets and ConfigMaps separately.
4. **Never delete the full install bundle or CRD bundle as cleanup.** Deleting the CRDs erases stored resources across the cluster. Helm keeps the six CRDs, and a reinstall needs them. Leave shared namespaces, storage infrastructure, Gateway, its CRDs and unrelated grants alone. If you removed the operator too early, reinstall a compatible controller with its original settings and credentials before you continue.
