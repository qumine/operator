# Backup storage mechanics

This note describes how the operator stores backups on S3-compatible stores. The guarantees are in the API (`MinecraftBackupLocation`, `MinecraftBackup`). Nothing here is part of the API contract, so it can change per store.

To set up storage or take a backup, see [backup storage](../backups.md) and [Back up and restore](../restore.md).

## Keys

| Purpose | Key |
|---|---|
| Staging upload | `<prefix>/.staging/<backup UID>/archive` |
| Final archive | `<prefix>/<namespace>/<server UID>/<backup UID>` |

Namespaces cannot start with `.`, so staging keys never collide with final keys.

## Upload

For a live backup the controller derives the exact HTTPS origin from the storage SDK’s presigned URLs. It writes the backup UID and origin, separated by a newline, to the `backup-origin` key in the server’s existing read-only agent Secret. Signed paths and queries stay out of that Secret. The agent waits for the key of its backup before it disables saves, and the controller retries meanwhile. A location change affects the next backup without restarting the game.

A stopped-server capture Job reads `QUMINE_BACKUP_ORIGIN` from a separate key in its request Secret.

Pods in server namespaces (the agent of a running server, or the backup Job on a stopped volume) never get credentials, only pre-signed URLs for the parts of one multipart upload to the staging key:

- The operator derives the staging key from the backup's UID and the prefix its final key recorded when it started, and acts only on the uploads the store lists for that key. Namespace editors can write a backup's metadata, so nothing in it names storage.
- The operator starts the multipart upload and pre-signs part URLs for the server's volume size (64 MiB parts, larger when that would take more than 1000 URLs, which must fit the Job request Secret), valid for six hours. Parts never exceed the agent's 512 MiB (`agent/v1` `MaxPartSize`), so a volume over 500 GiB fails its backup before anything is captured; back such servers up to a VolumeSnapshot location.
- The uploader streams the archive into the parts in order (`agent/v1` `Upload`), whatever its size.
- The operator completes the upload itself by listing the parts, after checking that they are numbered from 1 without gaps and add up to no more than the volume size. Over the limit, it aborts the upload and fails the backup. When completing returns an error (a response lost after the store committed it), a staged object within the limit is verified and published like any other.
- Part URLs only allow writing parts of that upload, and only until it is completed or aborted. S3 does not check the size of single parts, so a misbehaving uploader can put more than the volume size into staging. The operator then refuses to complete the upload and aborts it. The [lifecycle rule](../backups.md#bucket-lifecycle-rules-set-up-by-the-platform-team) clears uploads that were left incomplete.
- The code is in `objectstore`. `TestMinIO` tests it against a real S3 API, RustFS in CI.

## Verification

A Job in the operator's namespace (`qumine-operator verify`) gets the location's credentials from its Secret. It streams the staged object once to compute the SHA-256 and reports size, checksum and ETag in its termination message. The operator then copies the object server-side to the final key with `x-amz-copy-source-if-match` on that ETag (a multipart copy above 5 GB), records the checksum as object metadata and in the backup's status, marks the backup `Completed` and then deletes the staged object and the verification Job (retried until they are gone). A final key that already exists is never replaced.

Backup data never passes through the operator process. No upload URL covers a final key.

## Expiry and the sweep

The operator expires final archives itself. Lifecycle rules filter on exact tag values and expire by object age or a fixed date, so they cannot compare a timestamp in a tag with the current time, and some stores have no tag-filtered lifecycle at all.

- Deleting a `MinecraftBackup` normally deletes its archive (key checked against the backup's namespace, server UID and UID).
- While the backup's namespace terminates, the finalizer instead writes `status.expirationTime` (RFC 3339) to the marker `<prefix>/.expiry/<namespace>/<server UID>/<backup UID>`, or `orphanRetention` from now when the backup has none, and releases the object.
- Once a day, the operator lists the final keys of every location, under its current prefix and every earlier one: changing the prefix leaves earlier archives in place, so the location records its prefixes and those of its backups' keys in the annotation `qumine.io/prefixes`. For each key without a `MinecraftBackup` of that UID in that namespace (looked up in the informer cache through a UID index; keys modified in the last hour are skipped to avoid racing new backups) it reads the marker, deletes the archive once its expiry has passed, and writes a marker with `orphanRetention` from now where none exists. It records `status.lastSweepTime` and `status.orphanedArchives` on the location, and `Swept=False` when a sweep fails.
- A location's bucket and prefix therefore belong to one installation: the sweep treats every archive without a `MinecraftBackup` in this cluster as orphaned, and two installations that share them delete each other's archives after `orphanRetention`.
- Never write object tags. Backblaze B2 ignores the `tagging` parameter of a PUT and stores the body as the object, which destroyed archives in 0.7.0 and older. The tag `qumine-expires-at` of those releases is still read when there is no marker. That read takes at most 64 KiB and treats anything that is not a tag set as no tag, in case a store ignores the parameter there too. B2 answers it with an empty set. Deleting an archive deletes its marker last, so an interruption can leave a marker of a few bytes behind but never an archive without its expiry.

Listing costs one request per 1000 keys. Expiry lookups are only made for unreferenced archives.
