# Import an existing world

Import into a new server, so the original stays untouched. To replace the world of an existing server, use [restore](restore.md). A [server pack](software.md#server-zip-imports) installs software and mods, not a world.

Stop writes to the source and keep a verified independent copy. Use the source's game version, loader, plugins and other content. Avoid downgrades, and never mix native and Java formats. Allow space for both the archive and the extracted files.

The examples accept the [Minecraft EULA](https://aka.ms/MinecraftEULA) and assume that the [class](classes.md) `local` supports Paper 26.3.

## Start from an archive

Use a trusted ZIP, tar.gz or tar.zst (zstd window at most 32 MiB). Put the **contents** of the server data directory at the root, for example `world/level.dat` alongside the other server files. Inspect plugins and remove secrets.

Compare the output of `shasum -a 256 world.zip` with a trusted digest and write it in lowercase after `sha256:`. The game Pod downloads the archive over HTTPS, so its network policy has to allow the source. Anyone who can read the server can see the URL, so leave credentials and sensitive query strings out of it.

Save as `import.yaml`, replacing the URL and example checksum.

```yaml
apiVersion: qumine.io/v1alpha1
kind: MinecraftServer
metadata: {name: imported, namespace: default}
spec:
  className: local
  software: {type: Paper, version: "26.3"}
  eula: {accepted: true}
  storage: {size: 20Gi}
  bootstrap:
    archive:
      url: https://worlds.example.org/world.zip
      checksum: sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
```

Run `kubectl create -f import.yaml` once. The game Pod verifies the archive before extraction.

## Start from a backup

You can also start from a completed [backup](restore.md#take-a-manual-backup) in the same namespace. This creates a separate world on a fresh claim. Check the backup's `status.runtime`, `status.contentSHA256`, size and expiry first, and keep the backup and its location accessible. Snapshots need compatible storage.

```sh
kubectl -n default get minecraftbackup survival-before-update -o yaml
```

```sh
backup_uid=$(kubectl -n default get minecraftbackup survival-before-update -o jsonpath='{.metadata.uid}')
kubectl -n default create -f - <<YAML
apiVersion: qumine.io/v1alpha1
kind: MinecraftServer
metadata: {name: imported, namespace: default}
spec:
  className: local
  software: {type: Paper, version: "26.3"}
  eula: {accepted: true}
  storage: {size: 20Gi}
  bootstrap:
    backup:
      name: survival-before-update
      uid: "${backup_uid:?Missing backup UID}"
YAML
```

## Verify or retry

Watch `kubectl -n default get minecraftserver imported -w`. Check `DataInitialized=True`, `Ready=True` and join via `kubectl -n default port-forward service/imported 25566:25565` at `localhost:25566`. Verify dimensions, player data and access before moving traffic.

If `DataInitialized=False` with `BootstrapFailed`, describe the server. You can correct the source until `status.dataInitializedTime` is set.

- **Archive:** read the Pod logs, fix the digest or reachability and [retry startup](lifecycle.md#control-a-world).
- **Backup:** inspect `minecraftrestore/imported-bootstrap`. Confirm that it belongs to this server, then delete only that failed restore. Operator creates it again.

Do not remove `bootstrap` after a failure, because the server can then start with an empty world. You can add it only at creation. After initialization, remove it or leave it unchanged.
