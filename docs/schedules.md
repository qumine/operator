# Schedule and retain backups

[Set up backup storage and verify a manual backup](backups.md#connect-the-class-and-verify) first. The world must be initialized. This example runs at 03:15 UTC each day.

```sh
kubectl -n default patch minecraftserver survival --type=merge \
  -p '{"spec":{"backups":{"schedule":"15 3 * * *","keep":7,"beforeUpdate":true,"requireBeforeUpdate":true,"finalBackup":true}}}'
kubectl -n default get minecraftserver survival -o jsonpath='{.status.nextScheduledBackupTime}{"\n"}'
kubectl -n default get minecraftbackups --watch
```

Use five cron fields or a preset such as `@daily`. Schedules always use UTC, regardless of `spec.timeZone`. Set `schedule` to `""` to disable future runs. If nothing runs, check `Accepted` for `InvalidSchedule` and `Degraded` for `ScheduledBackupFailed`.

## When a slot passes

A slot is skipped while an earlier scheduled backup is unfinished or the world is uninitialized. After downtime only the newest missed slot can still run. If creating the backup is refused, the operator can try again. Backups and restores of one server run one at a time. A scheduled object alone does not prove that you have a usable backup, so check `Succeeded`.

Folia, native Bedrock and Pumpkin need a stopped volume. Plan a [stop](lifecycle.md#control-a-world) or sleep window and wait for the backup before you start again. A restart is not enough, because the new Pod can take the volume right away. Sleeping servers stay asleep during the backup.

## Retention and safeguards

| Setting | Effect |
| --- | --- |
| `keep` | Keep the newest completed scheduled backups for this server UID (1–365, default 7). Older ones are deleted. Manual and protection backups are separate. |
| `beforeUpdate` | Defaults to true. With storage, back up the stopped world before changing software, game, build, loader, addons or packs. Rebuilding an image with the same selection does not trigger it. |
| `requireBeforeUpdate` | Defaults to false. Holds an initialized world's upgrade if its class cannot back it up. Takes precedence over `beforeUpdate`. |
| `finalBackup` | Defaults to true. With storage, deletion normally waits for a completed backup of the stopped volume. Without storage or with this disabled, the PVC can be deleted without one. [Do not delete the namespace first](uninstall.md). |

The class sets how long other backups are kept:

- `spec.backups.automaticBackupRetention` (default 168h) covers BeforeUpdate and BeforeRestore backups.
- `spec.backups.finalBackupRetention` (default 720h) covers Final backups and caps every other backup once its server is deleted.

Manual backups have no count limit. Failed backups normally expire after seven days. `spec.retainUntil` on a backup can shorten its retention. To keep a completed backup while something still needs it, set [`spec.holdUntil`](#hold-a-backup). Check `status.expirationTime`, and keep independent copies outside the sweep. Large worlds may need a longer [live backup limit](backups.md#upload).

## Hold a backup

A hold keeps a completed backup until `spec.holdUntil`, even if it would expire or be pruned before.

```sh
kubectl -n default patch minecraftbackup survival-before-update --type=merge \
  -p '{"spec":{"holdUntil":"2027-01-31T12:00:00Z"}}'
kubectl -n default get minecraftbackup survival-before-update \
  -o jsonpath='{.metadata.generation} {.status.observedGeneration} {.status.heldUntil}{"\n"}'
```

**The hold counts once `status.heldUntil` is set and both generations are equal.** Until then, the backup can still expire. A hold lasts at most seven days longer than `status.expirationTime`, which stays as it is. Once confirmed, only changing `spec.holdUntil` shortens it: a shorter retention in the class doesn't. It doesn't stop anyone from deleting the backup or its namespace. Remove the field to end it early.
