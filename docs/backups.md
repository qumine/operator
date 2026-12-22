# Set up backup storage

**Reserve a dedicated bucket or a unique, non-overlapping prefix for each installation.** The daily orphan sweep can delete another cluster’s archives if you share storage. It checks previous prefixes too. Keep independent copies outside all managed prefixes, including during migrations.

Start with the [quickstart](quickstart.md) server. Choose one method below. Both work without Gateway. A cluster administrator sets up the location and class. A server owner can then [take a backup](restore.md#take-a-manual-backup) or [set a schedule](schedules.md).

## S3-compatible storage

Create a bucket and grant a dedicated identity bucket access for listing keys and multipart uploads, reading, writing, copying and deleting objects, reading object tags, listing parts and aborting uploads in the reserved area. Check support for presigned URLs and conditional copy by ETag. Allow trusted HTTPS from the controller, game Pods and Jobs. For private endpoints review [egress and CA settings](flags.md). Credential and CA rotation can take five minutes to reach the store client.

Have your secret manager write the raw access key ID and secret key to protected files outside the checkout without trailing newlines. Substitute those file paths below. Keep values out of shell history, manifests and logs.

```sh
kubectl -n qumine-system create secret generic world-store \
  --from-file=AWS_ACCESS_KEY_ID=/secure/access-key-id \
  --from-file=AWS_SECRET_ACCESS_KEY=/secure/secret-access-key
```

Replace the endpoint, bucket, region and prefix in `location.yaml`. For AWS S3 omit the custom endpoint and path-style option.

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

For fast storage-local recovery, install the snapshot CRDs, snapshot controller and a compatible CSI driver with a VolumeSnapshotClass matching the world’s StorageClass. Check `kubectl get volumesnapshotclass`. Use this alternative `location.yaml` with your class name. Omit `volumeSnapshotClassName` for the driver default. The method is immutable. Use a new location to change methods.

```yaml
apiVersion: qumine.io/v1alpha1
kind: MinecraftBackupLocation
metadata:
  name: worlds
spec:
  method: VolumeSnapshot
  volumeSnapshotClassName: fast-snapshots
```

A live snapshot needs an agent that can pause and resume saves. Wait for snapshot readiness and backup success. Test restore on your driver. Snapshots depend on the storage system, have no proxy download and can disappear with the namespace. Arrange separate off-cluster protection.

## Connect the class and verify

```sh
kubectl create -f location.yaml
kubectl wait --for=condition=Ready minecraftbackuplocation/worlds --timeout=2m
kubectl describe minecraftbackuplocation worlds
```

Check any failure before continuing. The patch below affects **every server using `local`**. Use a dedicated class if others need different storage. Changing a class location redirects new backups. Editing the store on a location also changes where existing backups are read.

```sh
kubectl patch minecraftserverclass local --type=merge \
  -p '{"spec":{"backups":{"locationName":"worlds"}}}'
kubectl wait --for=condition=Ready minecraftserverclass/local --timeout=2m
```

Follow [Take a manual backup](restore.md#take-a-manual-backup) for `default/survival`. Location readiness alone cannot prove upload, verification or restore access. Inspect the result.

```sh
kubectl -n default get minecraftbackup survival-before-update -o yaml
```

Expect `Succeeded=True`, `status.phase: Completed` and `status.locationName: worlds`. Check `status.objectStore.checksum` (verified SHA-256) or `status.volumeSnapshot`. [Test a separate world](import.md#start-from-a-backup) before relying on the copy.

## Keys

Final keys are `<prefix>/<namespace>/<server UID>/<backup UID>`. Preserve full keys when migrating. Changing a prefix only affects new writes.

## Upload

Server namespaces receive short-lived upload URLs. Allow multipart uploads for up to six hours. The archive must fit the volume size. Use snapshots above 500 GiB. Upgrade Operator before Server 0.1.0 so the agent receives its trusted backup origin. A live upload may wait for Secret projection.

With Server v0.3.0 or later, the agent stops a [live backup](https://server.qumine.io/docs/backups/#live-backup) of a running Java world after 30 minutes, including all uploads. The backup then fails. For larger worlds or slow uploads, set a longer limit on the class.

```yaml
# MinecraftServerClass.spec
backups:
  locationName: worlds
  liveBackupTimeout: 2h
```

Choose 1m to 6h. The upload URLs expire after six hours. The limit applies from each server’s next start, and omitting it keeps the agent’s default. **Set it only when every runtime image the class can select comes from Server v0.3.0 or later.** Older agents reject the option and the server fails to start. A longer backup leaves more unsaved play at risk if the game crashes. If six hours is too short, stop the server before the backup or use a [VolumeSnapshot location](#csi-snapshots-instead). The limit does not affect snapshots, stopped servers, Folia, Pumpkin or native Bedrock.

## Verification

A verification Job in the operator namespace hashes the staged object before conditional copy. Restores check the archive checksum again. Inspect the backup conditions and Job events if verification stalls.

## Bucket lifecycle rules (set up by the platform team)

Expire staging objects under `<prefix>/.staging/` and abort incomplete multipart uploads after one day. Exclude final archives from bucket expiry.

## Expiry and the sweep

Deleting a backup normally deletes its archive. During namespace termination the operator instead records when archives expire, falling back to `orphanRetention` (default 30 days). The sweep records an expiry for unreferenced archives without one and deletes expired orphans. Monitor `status.lastSweepTime`, `status.orphanedArchives` and the `Swept` condition. See [retention](schedules.md) and [cleanup](uninstall.md).

### Where expiry is recorded

The operator records an orphaned archive's expiry in a small object under `<prefix>/.expiry/` and removes it with the archive. This works in every S3-compatible store and needs no setting. Exclude `.expiry/` from bucket lifecycle rules.

**Upgrade from 0.7.0 or older before using a store without object tags, such as Backblaze B2.** Those releases wrote object tags. B2 stores such a request as the object itself, so deleting a namespace or sweeping an orphan replaced the archive with a few bytes. Archives of existing backups were not affected.

Before relying on a store, [take and restore a test backup](#connect-the-class-and-verify). Publishing an archive also needs multipart uploads and a conditional copy.

## Resetting terrain in a restored world

On a MinecraftRestore with a UID-pinned Java backup in object storage, set `spec.resetDimension` to `nether` or `end`. Leave `spec.safetyBackup` enabled. This setting is immutable and incompatible with snapshots, new worlds, native servers, URL imports and version recovery.

The operator holds the server, takes the safety backup and asks the restore job to regenerate terrain in the replacement claim. It checks the reported dimension before switching. A failed job or missing acknowledgement leaves the original claim in place. The source archive is unchanged.

Update the CRD and finish rolling out the controller and compatible restore images before submitting requests. Older controllers can ignore the field. Existing clients that omit it keep the ordinary restore behavior.
