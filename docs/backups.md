# Backup storage mechanics

The API (`MinecraftBackupLocation`, `MinecraftBackup`) states the guarantees. This note describes how the operator meets them on S3-compatible stores. None of it is part of the API contract, so it can change per store.

For the kubectl commands to take a backup and recover a world, follow [Back up and restore](restore.md).

## Keys

| Purpose | Key |
|---|---|
| Staging upload | `<prefix>/.staging/<backup UID>/archive` |
| Final archive | `<prefix>/<namespace>/<server UID>/<backup UID>` |

Namespaces cannot start with `.`, so staging keys never collide with final keys.

## Upload

Upgrade Operator before deploying Server 0.1.0. For a live backup the controller derives the exact HTTPS origin from the storage SDK’s presigned URLs. It writes the backup UID and origin, separated by a newline, to the `backup-origin` key in the server’s existing read-only agent Secret. Signed paths and queries stay out of that Secret. The agent waits for the matching projection before disabling saves and pins the origin for all parts. The controller retries while kubelet refreshes the projection. A location change affects the next backup without restarting the game.

A stopped-server capture Job reads `QUMINE_BACKUP_ORIGIN` from a separate key in its request Secret. Both paths still need egress to the store and a trusted TLS certificate. Existing agent images ignore the extra key.

Pods in server namespaces (the agent of a running server, or the backup Job on a stopped volume) never get credentials, only pre-signed URLs for the parts of one multipart upload to the staging key:

- The operator derives the staging key from the backup's UID and the prefix its final key recorded when it started, and acts only on the uploads the store lists for that key. Namespace editors can write a backup's metadata, so nothing in it names storage.
- The operator starts the multipart upload and pre-signs part URLs for the server's volume size (64 MiB parts, larger when that would take more than 1000 URLs, which must fit the Job request Secret), valid for six hours. Parts never exceed the agent's 512 MiB (`agent/v1` `MaxPartSize`), so a volume over 500 GiB fails its backup before anything is captured; back such servers up to a VolumeSnapshot location.
- The uploader streams the archive into the parts in order (`agent/v1` `Upload`). A single mechanism covers every size; there is no separate single-request path.
- The operator completes the upload itself by listing the parts, after checking that they are numbered from 1 without gaps and add up to no more than the volume size. Over the limit, it aborts the upload and fails the backup. When completing returns an error (a response lost after the store committed it), a staged object within the limit is verified and published like any other.
- Part URLs only allow writing parts of that upload; once it is completed or aborted they are useless. A misbehaving uploader can at most store up to the volume size (parts are not size-checked by S3 individually) in a staging key, which the operator aborts and the lifecycle rule removes.
- Implemented in `objectstore` and tested against a real S3 API (`TestMinIO`, run against RustFS).

## Verification

A Job in the operator's namespace (`qumine-operator verify`) gets the location's credentials from its Secret. It streams the staged object once to compute the SHA-256 and reports size, checksum and ETag in its termination message. The operator then copies the object server-side to the final key with `x-amz-copy-source-if-match` on that ETag (a multipart copy above 5 GB), records the checksum as object metadata and in the backup's status, marks the backup `Completed` and then deletes the staged object and the verification Job (retried until they are gone). A final key that already exists is never replaced.

Backup data never passes through the operator process. No upload URL covers a final key.

## Bucket lifecycle rules (set up by the platform team)

- Expire objects under `<prefix>/.staging/` after one day.
- Abort incomplete multipart uploads after one day.

Final archives are never expired by lifecycle rules (see below).

## Expiry and the sweep

Lifecycle rules filter on exact tag values and expire by object age or a fixed date. They cannot compare a timestamp in a tag with the current time, and some stores have no tag-filtered lifecycle at all. Expiry of final archives is therefore the operator's job:

- Deleting a `MinecraftBackup` normally deletes its archive (key checked against the backup's namespace, server UID and UID).
- While the backup's namespace terminates, the finalizer instead tags the archive `qumine-expires-at=<RFC 3339>` with `status.expirationTime`, or `orphanRetention` from now when the backup has none, and releases the object.
- Once a day, the operator lists the final keys of every location, under its current prefix and every earlier one: changing the prefix leaves earlier archives in place, so the location records its prefixes and those of its backups' keys in the annotation `qumine.io/prefixes`. For each key without a `MinecraftBackup` of that UID in that namespace (looked up in the informer cache through a UID index; keys modified in the last hour are skipped to avoid racing new backups) it reads the tag, deletes the archive once it has passed, and tags untagged archives with `orphanRetention` from now. It records `status.lastSweepTime` and `status.orphanedArchives` on the location, and `Swept=False` when a sweep fails.
- A location's bucket and prefix therefore belong to one installation: the sweep treats every archive without a `MinecraftBackup` in this cluster as orphaned, so two installations sharing a bucket and prefix (staging and production, or two clusters during a migration) delete each other's archives after `orphanRetention`.

Listing costs one request per 1000 keys; tag lookups are only made for unreferenced archives.

## Resetting terrain in a restored world

On a MinecraftRestore with a UID-pinned Java backup in object storage, set `spec.resetDimension` to `nether` or `end`. Leave `spec.safetyBackup` enabled. This setting is immutable and incompatible with snapshots, new worlds, native servers, URL imports and version recovery.

The operator holds the server, takes the safety backup and asks the restore job to regenerate terrain in the replacement claim. It checks the reported dimension before switching. A failed job or missing acknowledgement leaves the original claim in place. The source archive is unchanged.

Update the CRD and finish rolling out the controller and compatible restore images before submitting requests. Older controllers can ignore the field. Existing clients that omit it keep the ordinary restore behavior.
