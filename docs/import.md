# Import an existing world

Create a new server to test an import without touching the original. For an existing initialized server use [restore](restore.md). A [server pack](software.md#server-zip-imports) installs software and mods separately.

Stop writes to the source and keep a verified independent copy. Check the [class and catalog](classes.md), [EULA](https://aka.ms/MinecraftEULA), loader, plugins and world data version. The examples assume you accept the EULA and `local` supports Paper 26.3. Use the source selection and managed content, avoid downgrades and never mix native and Java formats. Allow space for both archive and extracted files.

## Start from an archive

Use a trusted ZIP, tar.gz or tar.zst (zstd window at most 32 MiB). Put the **contents** of the server data directory at the root, for example `world/level.dat` alongside the other server files. Inspect plugins and remove secrets. Check the exact archive against a trusted digest with `shasum -a 256 world.zip`. Supply the lowercase digest after `sha256:`. Use an HTTPS source reachable from the game Pod under its network policy. Anyone who can read the server can see the URL. Avoid credentials and sensitive query strings.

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

Alternatively, use a completed [backup](restore.md#take-a-manual-backup) in the same namespace. Check `status.runtime`, `status.contentSHA256`, size and expiry first. Keep the original backup and location accessible. Use compatible storage for snapshots. This creates a separate world on a fresh claim.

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

If `DataInitialized=False` with `BootstrapFailed`, describe the server. Check Pod logs for archive errors or inspect `minecraftrestore/imported-bootstrap` for backup errors. Correct the source before `status.dataInitializedTime` is set. For a failed internal restore, confirm it belongs to this server and remove only that failed restore to let Operator recreate it. For an archive, fix the digest or reachability and [retry startup](lifecycle.md#control-a-world). Removing bootstrap after failure can start an empty world. Bootstrap can only be added at creation. After initialization, remove the field or leave it unchanged.
