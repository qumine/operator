# Back up and restore a world

Start with a server class whose `spec.backups.locationName` points to a ready `MinecraftBackupLocation`. The private class in the quickstart has no backup location by default. Ask your cluster administrator to configure [backup storage](backups.md) before continuing.

## Take a manual backup

Use the same namespace as the server. This example pins the server UID so a replacement server with the same name cannot be captured by mistake.

```sh
server_uid=$(kubectl -n default get minecraftserver survival -o jsonpath='{.metadata.uid}')
kubectl -n default create -f - <<YAML
apiVersion: qumine.io/v1alpha1
kind: MinecraftBackup
metadata:
  name: survival-before-update
spec:
  serverName: survival
  serverUID: "${server_uid:?Missing server UID}"
YAML
kubectl -n default wait --for=condition=Succeeded --timeout=30m minecraftbackup/survival-before-update
```

Use a new name for each backup. If the wait expires, run `kubectl -n default describe minecraftbackup survival-before-update` to check progress. Wait for success before changing the world.

## Restore the same world

**Restoring interrupts play and replaces the active world.** Confirm the backup belongs to the intended server and that the game version and content are compatible. For a downgrade, follow [versioned recovery](lifecycle.md#versioned-recovery) instead.

The example requests a safety backup and uses the original server UID from the previous step. The restore needs room for a new volume.

```sh
backup_uid=$(kubectl -n default get minecraftbackup survival-before-update -o jsonpath='{.metadata.uid}')
kubectl -n default create -f - <<YAML
apiVersion: qumine.io/v1alpha1
kind: MinecraftRestore
metadata:
  name: survival-restore
spec:
  serverName: survival
  serverUID: "${server_uid:?Missing original server UID}"
  safetyBackup: true
  source:
    backup:
      name: survival-before-update
      uid: "${backup_uid:?Missing backup UID}"
YAML
kubectl -n default wait --for=condition=Succeeded --timeout=30m minecraftrestore/survival-restore
kubectl -n default get minecraftserver survival
```

A successful restore means the controller switched volumes. For a running server, wait for `Running` and check the world in Minecraft. A stopped server stays stopped. If the restore fails, inspect `kubectl -n default describe minecraftrestore survival-restore` before retrying. Keep both the original volume and the backup until you have verified the result.
