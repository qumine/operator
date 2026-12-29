# Set up backup storage

**Reserve a dedicated bucket or a unique, non-overlapping prefix for each installation.** The daily orphan sweep can delete another cluster's archives if you share storage, including under prefixes the location used before. Keep independent copies outside all managed prefixes, also during migrations.

A cluster administrator sets up one of the two methods below and connects the class. A server owner can then [take a backup](restore.md#take-a-manual-backup) or [set a schedule](schedules.md). The examples use the [quickstart](quickstart.md) server.

## S3-compatible storage

Create a bucket and a dedicated identity with these permissions:

- list the bucket's keys and multipart uploads
- in the reserved area, read, write, copy and delete objects, and read object tags
- in the reserved area, list the parts of an upload and abort it

The store must support multipart uploads, presigned URLs and conditional copy by ETag. The controller, game Pods and Jobs need to reach it over trusted HTTPS. For private endpoints, review the [egress and CA settings](flags.md). Rotated credentials and CAs can take five minutes to reach the store client.

Have your secret manager write the raw access key ID and secret key to protected files outside the checkout, without trailing newlines, and use those paths below. Keep the values out of shell history, manifests and logs.

```sh
kubectl -n qumine-system create secret generic world-store \
  --from-file=AWS_ACCESS_KEY_ID=/secure/access-key-id \
  --from-file=AWS_SECRET_ACCESS_KEY=/secure/secret-access-key
```

Replace the endpoint, bucket, region and prefix in `location.yaml`. For AWS S3, omit `endpoint` and `usePathStyle`.

```yaml
apiVersion: qumine.io/v1alpha1
kind: MinecraftBackupLocation
metadata:
  name: worlds
spec:
  method: ObjectStore
  objectStore:
    endpoint: https://s3.example.org
    bucket: minecraft-worlds
    region: us-east-1
    usePathStyle: true
    prefix: production/cluster-a
    credentialsSecretRef:
      name: world-store
  orphanRetention: 720h
```

## CSI snapshots instead

Snapshots restore quickly but stay on the same storage system, cannot be downloaded through the proxy and can disappear with the namespace. Arrange separate off-cluster protection.

Install the snapshot CRDs, the snapshot controller and a compatible CSI driver with a VolumeSnapshotClass that matches the world's StorageClass. Check `kubectl get volumesnapshotclass` and put its name in this `location.yaml`, or omit `volumeSnapshotClassName` for the driver default. The method is immutable, so changing it later needs a new location.

```yaml
apiVersion: qumine.io/v1alpha1
kind: MinecraftBackupLocation
metadata:
  name: worlds
spec:
  method: VolumeSnapshot
  volumeSnapshotClassName: fast-snapshots
```

A live snapshot needs an agent that can pause and resume saves. Wait for snapshot readiness and backup success, and test a restore on your driver.

## Connect the class and verify

```sh
kubectl create -f location.yaml
kubectl wait --for=condition=Ready minecraftbackuplocation/worlds --timeout=2m
kubectl describe minecraftbackuplocation worlds
```

Fix any failure before you continue. The patch below affects **every server using `local`**. Use a dedicated class if others need different storage. Changing a class's location redirects only new backups. Editing the store on a location also changes where existing backups are read.

```sh
kubectl patch minecraftserverclass local --type=merge \
  -p '{"spec":{"backups":{"locationName":"worlds"}}}'
kubectl wait --for=condition=Ready minecraftserverclass/local --timeout=2m
```

A ready location does not prove that uploads, verification or restores work. [Take a manual backup](restore.md#take-a-manual-backup) of `default/survival` and inspect the result.

```sh
kubectl -n default get minecraftbackup survival-before-update -o yaml
```

Expect `Succeeded=True`, `status.phase: Completed` and `status.locationName: worlds`. `status.objectStore.checksum` holds the verified SHA-256, or `status.volumeSnapshot` the snapshot. [Restore it into a separate world](import.md#start-from-a-backup) before you rely on it.

## Keys

Final keys are `<prefix>/<namespace>/<server UID>/<backup UID>`. Keep the full keys when you migrate. Changing a prefix only affects new backups.

## Upload

Game Pods and backup Jobs in server namespaces receive only short-lived upload URLs. The verification Job reads the store's credentials in the operator namespace. Upload URLs expire after six hours, and the archive must fit the volume size. Use snapshots for volumes above 500 GiB.

With Server v0.3.0 or later, the agent stops a [live backup](https://server.qumine.io/docs/backups/#live-backup) of a running Java world after 30 minutes, including all uploads. The backup then fails. For larger worlds or slow uploads, set a longer limit on the class.

```yaml
# MinecraftServerClass.spec
backups:
  locationName: worlds
  liveBackupTimeout: 2h
```

Choose 1m to 6h. The limit applies from each server's next start. Without it the agent's default applies. **Set it only when every runtime image the class can select comes from Server v0.3.0 or later.** Older agents reject the option and the server fails to start.

A longer backup leaves more unsaved play at risk if the game crashes. If six hours is too short, stop the server before the backup or use a [VolumeSnapshot location](#csi-snapshots-instead). The limit does not affect snapshots, stopped servers, Folia, Pumpkin or native Bedrock.

## Verification

A verification Job in the operator namespace reads the uploaded archive to its end and hashes it before the operator copies it to its final key. The number of parts, the size and the checksum must be those that the server or its backup Job sent. A backup that is damaged or incomplete fails and never counts towards [`keep`](schedules.md#retention-and-safeguards), so it can't push out an older one. This doesn't prove that the game opens the world. The Job has six hours. It has to read, unpack and hash an archive of 500 GiB, the largest possible, at 24 MiB/s on average, and one of 50 GiB at 2.4 MiB/s. If your store or your nodes are slower, use snapshots for such volumes. Restores check the checksum again. If verification stalls, inspect the backup conditions and Job events.

## Bucket lifecycle rules (set up by the platform team)

Expire staging objects under `<prefix>/.staging/` and abort incomplete multipart uploads after one day. Exclude final archives from bucket expiry.

## Expiry and the sweep

Deleting a backup normally deletes its archive. When a whole namespace is deleted, the operator instead records when its archives expire, falling back to `orphanRetention` (default 30 days). The daily sweep records an expiry for unreferenced archives that have none and deletes the expired ones. Monitor `status.lastSweepTime`, `status.orphanedArchives` and the `Swept` condition. See [retention](schedules.md#retention-and-safeguards) and [cleanup](uninstall.md).

### Where expiry is recorded

The operator records an orphaned archive's expiry in a small object under `<prefix>/.expiry/`. Exclude `.expiry/` from bucket lifecycle rules.

**Upgrade from 0.7.0 or older before using a store without object tags, such as Backblaze B2.** Those releases wrote object tags. B2 overwrote the archive instead, so deleting a namespace or sweeping an orphan destroyed it. Archives of existing backups were not affected.

## Resetting terrain in a restored world

To regenerate the Nether or the End, set `spec.resetDimension` to `nether` or `end` on a MinecraftRestore. The source must be a UID-pinned Java backup in object storage. Leave `spec.safetyBackup` enabled. The setting is immutable and does not work with snapshots, new worlds, native servers, URL imports or version recovery.

The operator holds the server, takes the safety backup and regenerates the terrain in the new claim. If that fails, the original claim stays in place. The source archive is unchanged.
