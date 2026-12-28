# Back up and restore a world

The server's class needs a ready `MinecraftBackupLocation` in `spec.backups.locationName`. The quickstart class has none, so ask your cluster administrator to [set up backup storage](backups.md) first.

**There is no automatic rollback after a successful restore.** The operator stops the game and fills a new claim. If it fails before the switch, the original world is preserved. Once the switch is confirmed, the operator normally deletes the old PVC, before you can test the game.

Keep an independent, verified copy outside managed retention. The safety backup below captures the current world first and needs working backup storage. Its name is in `status.safetyBackup` on the restore. Check when it expires. To undo a restore, submit a new one from that backup with compatible software.

## Take a manual backup

For Folia, Bedrock or Pumpkin, [stop the server](lifecycle.md#control-a-world) first. Use the server's namespace. The example pins the server UID, so a new server with the same name cannot be captured by mistake.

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

Use a new name for each backup and wait for success before you change the world. If the wait expires, check progress with `kubectl -n default describe minecraftbackup survival-before-update`.

## Restore the same world

**Restoring interrupts play and replaces the active world.** Confirm that the backup belongs to the intended server and that the game version and content are compatible. For a downgrade, follow [versioned recovery](recovery.md) instead.

The example uses `server_uid` from the manual backup in the same shell. If you come back later, read `spec.serverUID` on that backup and compare it with the current server UID first.

The restore fills a new volume, so check that there is room. An archive must fit twice in the target capacity, once as the download and once extracted. A snapshot must fit at its restore size.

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

Success means the controller switched volumes. For a running server, wait for `Running` and check the world in Minecraft. A stopped server stays stopped. If the restore fails, read `kubectl -n default describe minecraftrestore survival-restore` before you retry, and check which claim is active. Keep your independent copy until you have checked the result.
