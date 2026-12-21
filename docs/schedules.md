# Schedule and retain backups

First [verify a manual backup](backups.md#connect-the-class-and-verify). A schedule cannot create storage. Start with an initialized world and a class with `spec.backups.locationName`. This example runs at 03:15 UTC each day.

```sh
kubectl -n default patch minecraftserver survival --type=merge \
  -p '{"spec":{"backups":{"schedule":"15 3 * * *","keep":7,"beforeUpdate":true,"requireBeforeUpdate":true,"finalBackup":true}}}'
kubectl -n default get minecraftserver survival -o jsonpath='{.status.nextScheduledBackupTime}{"\n"}'
kubectl -n default get minecraftbackups --watch
```

Use five cron fields or a preset such as `@daily`. Schedules always use UTC, regardless of `spec.timeZone`. Set `schedule` to `""` to disable future runs. Inspect `Accepted` for `InvalidSchedule` and `Degraded` for `ScheduledBackupFailed`.

## When a slot passes

An unfinished scheduled backup or an uninitialized world skips the slot. After downtime only the newest missed slot is eligible. A refused create can be retried. Backups and restores serialize per server. Check the backup trigger, `status.capturedBy` and `Succeeded`. A scheduled object alone does not prove you have a usable backup.

Folia, native Bedrock and Pumpkin need a stopped volume. Arrange a [stop](lifecycle.md) or sleep window and wait for completion before starting again. A restart alone can immediately reclaim the volume. Sleeping servers stay asleep during capture.

## Retention and safeguards

| Setting | Effect |
| --- | --- |
| `keep` | Keep the newest completed scheduled backups for this server UID (1–365, default 7). Older ones are deleted. Manual and protection backups are separate. |
| `beforeUpdate` | Defaults to true. With storage, capture the stopped world before changing software, game, build, loader, addons or packs. A same-selection image rebuild alone does not trigger it. |
| `requireBeforeUpdate` | Defaults off. Takes precedence over `beforeUpdate` and holds an initialized world’s upgrade if its class cannot back it up. |
| `finalBackup` | Defaults to true. With class storage, deletion normally waits for a completed stopped-volume backup. Without storage or with this disabled the PVC can be deleted without one. [Do not delete the namespace first](uninstall.md). |

The class’s `spec.backups.automaticBackupRetention` defaults to 168h for BeforeUpdate and BeforeRestore. `finalBackupRetention` defaults to 720h for Final and caps other backups after server deletion. A manual backup has no schedule count limit. Failed backups normally expire after seven days. A backup’s `spec.retainUntil` can shorten retention. Check `status.expirationTime` and keep independent copies outside the sweep. Only the operator may set non-Manual triggers. Large worlds may need a longer [live backup limit](backups.md#upload).
