# Reconciliation and storage transactions

## Applying the spec

**What is held back** (`resolve`) is only what the server's state cannot take:

- Software, addons, `spec.modpack` and `spec.bedrockPacks` are held back together to keep the world compatible. Vanilla can change to another Java runtime. Paper, Purpur, Leaf and Folia can change among each other. A Fabric, Quilt, Forge or NeoForge world keeps its loader. While software is held back, a changed addon list or modpack is held back with it and the applied ones stay.
- Downgrades, and removed and deprecated catalog entries.
- Volume shrink, unknown time zones and unparsable schedules.
- `OnDemand` without gateway exposure, which runs `Always`.
- A missing EULA acceptance, which blocks the first start and stops a server that ran.

Resources, storage size, player counts and hostnames apply as written.

A blocked server is handled as follows:

- One whose applied configuration is missing or does not match its hash is scaled to zero as well.
- One that is stopped (`runStrategy: Stopped`, the missing EULA acceptance, or that configuration) gets a stopped, drained route, so joins get the stopped message instead of being held for a start.

A server's Pod template is only rewritten in these cases:

- The server is not running.
- `restartRequest` changes. This also retries a crash-looping server.
- `updatePolicy: Immediate` is set, for platform changes.
- `maxUpdateDelay` expires. The update waits up to an hour for players to leave.

Run state (replicas and the operator's annotations) has its own server-side apply field owner, so it never touches the template. An operator upgrade that renders templates differently reaches each server on its next start.

## Sleep and wake

These rules apply to `OnDemand` servers.

### Idle sleep

- While awake, the route asks for activity reports at a third of the idle timeout. The operator times counter changes with its own clock and persists them (`status.activity`) at most every 15 minutes.
- Idle sleep requires a fresh gateway report and an unchanged `activeSequence` for `idleTimeout` while `reportSequence` keeps moving.
- A positive agent player count less than two minutes old from the same Pod UID and container restart count blocks idle sleep.
- A clean exit (code 0) can still trigger sleep independently.
- When gateway reports go stale the operator reports `Degraded=GatewayNotReporting` and stays up.

### Requested sleep

- A server also sleeps on a new `sleepRequest`, also while starting or crash-looping, without idleness or gateway reports. The request waits for the route and for an agent capture.
- A request that cannot act (another run strategy, already asleep or draining, no hostnames) is recorded without effect, as is one that arrives while the server wakes.
- A request made during a restore, a bootstrap or while the spec is blocked waits and acts if the server is awake afterwards.
- The token is recorded on the StatefulSet (`qumine.io/sleep-request`) in the same apply that starts the drain, and `status.observedSleepRequest` mirrors it.
- A `SleepRequested` or `SleepRequestIgnored` event says what a new token did.

### Drain and wake

- To sleep, the operator persists `status.wake`, then drains with wake-on-join and the class's sleeping message. It waits for every parent's `Programmed` (True, or False for a parent that does not serve the route) at the drained generation, at most `stopGracePeriod`, and then scales to zero.
- A drain neither starts nor finishes while the server's agent captures a backup. A backup that would start during a drain waits for the server to sleep.
- While an awake server drains, or a requested sleep waits for a backup, `Progressing` is True with reason `GoingToSleep`.
- A higher `wakeRequests` than the baseline, or a new `startRequest`, scales up first and then moves the baseline.
- Joins count only under `wakePolicy: OnJoin`. Under `OnRequest` the route drains without wake-on-join, only a new `startRequest` wakes the server, and joins the route counted before the policy changed are acknowledged without waking it.

## Backups

### Queue and Lease

- One operation per server runs at a time, in creation order. A restore's safety backup runs as part of the restore.
- A safety backup is told by its `BeforeRestore` trigger, which the admission policy reserves for the operator, and the restore's server UID. Its name and `qumine.io/safety-backup-of` annotation are not enough, because a user can give them to a `Manual` backup.
- An operation is admitted by an optimistic write of its UID to the server's operation Lease (read uncached) before its first side effect. Two operations that both see themselves first in the queue therefore never both run.
- The reservation lapses once its holder has left the queue. An admitted operation keeps its turn when an older one joins the queue late.

### Failure and deletion

- A restore that fails or is deleted cancels its safety backup unless that started. A started one finishes and is kept.
- A backup deleted while it runs keeps its place until the server's saves resumed and its capture Job is deleted with no Pod of it left running (read uncached). It then ends `Failed`, and the cleanup of its storage retries without holding the server.
- A running backup that fails records that in its `Succeeded` condition before it resumes saves or cleans up, so a pass that retries the cleanup never completes it.
- A capture of the stopped volume that fails ends the same way as a deleted one: its Job is deleted, and it stays `Running` with the failure in its `Succeeded` condition until no Pod of that Job runs (read uncached). Until then it holds the server stopped and keeps its place.

### BeforeUpdate backups

- One is taken before a change of the world format (a new software type or a newer data version).
- When the applied configuration is known, one is also taken before a change of game version, build, loader version, addons, Bedrock packs or `spec.modpack` (its URL, checksum or excludes), which can remove modded blocks from the world.
- One that has not started is deleted when its update is reverted or replaced.
- An update from a configuration whose ConfigMap is missing or does not match its hash (read uncached before it counts as either) is checked against the world recorded on the volume instead. It takes its `BeforeUpdate` backup when none is recorded. When that backup fails, the server stays stopped.

### How a backup captures

- A running server is captured by its agent, which pauses saves. A stopped or sleeping one is captured by a Job on the volume without waking it.
- `BeforeUpdate`, `BeforeRestore` and `Final` always capture the stopped volume. The server stays stopped while such a Job runs, and a join waits for it.
- A capture of the stopped volume (a Job or a snapshot) starts only once uncached reads show the StatefulSet at zero replicas and neither the server nor the files Pod.
- How a backup captures is read from `status.capturedBy`. A backup that starts drops the run state a copied manifest carries in its metadata.

### Object store upload

- The archive goes through a multipart upload with pre-signed part URLs, an operator-side size check and verification in a Job. A conditional server-side copy then moves it to the final key (see [backup storage](../backups.md)).
- Uploads are capped at the server's volume size.

### Snapshots: save pause

VolumeSnapshot locations take CSI snapshots.

- Saves on a running server pause for at most 5 minutes. A snapshot that is rejected or not cut by then fails the backup, as does a cut after that deadline, also one seen only later.
- Any snapshot that is not cut within 5 minutes of its request (the VolumeSnapshot's creation) fails the backup, so a stopped server is not held for a snapshot controller that is down.
- The pause is the agent's (`POST /v1/saves/pause` and `/v1/saves/resume`, see agent/v1). The agent turns saving back on by itself a minute after the operator's deadline, should the operator be gone.
- Saving that was off before the pause stays off. The agent decides that.
- The server process whose agent is asked to pause is recorded on the server's operation Lease before the pause is asked for, because a backup's metadata is the user's to edit. The process is identified by its Pod's UID and the server container's restart count, read uncached. The Pod that is owed the resume is read uncached too.
- That process is owed a resume until its agent answered it or the process is gone (its Pod replaced or its container restarted), also when the backup is deleted, except in a terminating namespace. Until then the backup keeps the server's reservation, also once it failed or completed.
- The snapshot is requested only once the agent answered the pause, with the world flushed. A pass waits at most 30 seconds for the answer, and later passes ask again, under the same pause ID, until the deadline.
- A pause the agent refuses fails the backup with its message. An agent that predates the pause API (404) fails it too. There is no console fallback.
- A process that replaces the paused one before the snapshot is requested (a new Pod, or the container restarted in place) is paused and flushed again.

### Snapshots: cut and resume

- Once the snapshot is requested and until the cut is recorded, any server process other than the paused one, or one that cannot be told, fails the backup and its snapshot is deleted. For a stopped volume that means any server Pod. These reads are uncached.
- The cut (the snapshot's `creationTime`) is recorded as `status.volumeSnapshot` before the resume is sent.
- The cut releases the server before the resume is answered. The server may then stop, sleep, start or be deleted (and its class or the location removed) while the backup waits for `readyToUse` to complete.
- The snapshot counts only once the agent answered the resume with the pause still held. The backup fails when saving was turned back on before that (by the agent's own deadline, a stop or a restart), or the paused process was gone before it answered.
- If the server stops or sleeps before its agent answers, which happens only when the resume has to be retried, the backup fails rather than count a snapshot it could not confirm.
- A server deleted while its resume is still owed takes the pause record (its operation Lease) with it. The snapshot then counts on the cut's deadline check alone.
- A snapshot deleted after the cut fails the backup instead of being cut again.
- The snapshot is named after the backup and labelled `qumine.io/operation` with its UID. One the backup did not create is never used. The snapshot of a backup that fails or is deleted before it completes is deleted with it.

### Retention and deletion

- Pruning keeps `spec.backups.keep` scheduled backups.
- `status.expirationTime` is the earliest of `retainUntil` and the class's retention for the trigger, with failed backups kept a week.
- Deletion, namespace termination, the sweep and the upload origin are described in [object store mechanics](object-store.md).

## Restores

The API describes what a restore does. These rules keep it safe.

### Holding the server

- A running restore works only once the server controller completed its hold for it. The controller scales the server to zero, removes the files Pod and applies the Jobs' NetworkPolicy. It records the restore's UID on that policy last (`qumine.io/restore-hold`), also for a server that cannot be rendered yet.
- A deleting server is never held, so its restores that have not committed fail (`ServerNotFound`) and roll back. Any requested final backup with configured storage captures the volume it ran on. A restore that committed finishes its cleanup.

### Filling the volume

- A restore fills only a volume the operator created for it (labelled `qumine.io/operation` with its UID), never one its metadata names.
- A volume no restore Job fills (from a VolumeSnapshot, or a new world) is mounted by a Job that only prints the agent's version, so storage that binds on first use provisions it. The restore fails if that Job fails, and commits once the volume is bound.
- For a snapshot restore, every pass before the commit reads the snapshot uncached, which must still have its recorded UID.
- A snapshot restore's volume requests at least the snapshot's restore size (the backup's `status.sizeBytes`). A snapshot that needs more than the server's volume (`spec.storage.size`, or the current volume when larger) fails the restore (`DownloadFailed`) before the server is held.
- An archive that could not fit twice fails the restore in the same way, because it is downloaded into the restored volume and extracted beside it.
- A new world's volume records the restore's settings (`qumine.io/new-world`), which the server starts it from instead of `spec.bootstrap`.

### Software check

- Before the commit, the restored world must open in the runtime the server will start by its software rules. That is `spec.software`'s, or the applied one while `spec.software` is held back (a deprecated or removed catalog entry, say). Otherwise the restore fails (`IncompatibleSoftware`, `DowngradeRejected`).
- The world's data version is the newer of what the restore Job found in the archive and what the backup recorded.
- A capture of a stopped volume records the world format recorded on the volume. It adds the server's runtime details only when that runtime saved the world. A runtime applied while the server stayed stopped never opened the volume.
- The server never starts a runtime that cannot open the world on its volume. When the `BeforeUpdate` backup of a restored world fails, the update to that runtime stays back and the server stays stopped instead of starting its previous runtime (`Ready` says why). Its route is stopped and drained, so joins get the stopped message instead of being held.
- A template that a failed `BeforeUpdate` backup keeps is rendered again on the active volume before it starts.

### Commit

- The commit is a single optimistic-locked patch of the StatefulSet's volume annotation. It is made only while uncached reads show the StatefulSet at zero replicas and neither the server nor the files Pod.
- Without a StatefulSet, recording the world commits the server's first volume, only on the volume the server selects and while no other volume holds a world. Otherwise the restore fails and the server keeps its volumes.
- A restore commits only the claim that was filled. Its Job's Pod template records the claim's UID (`qumine.io/claim-uid`), checked uncached before the world is recorded and again before the switch. A snapshot restore commits only a claim provisioned from the backup's snapshot.
- A restore completes only once an uncached read shows the server on the restored volume.
- Whether a running restore committed is read uncached from the commit point, never from its metadata. One whose commit was made but not recorded therefore completes, and a copied restore restores.

### Rollback and cleanup

- A restore that fails or is deleted before its commit rolls back: its volume, Job and request Secret are deleted.
- After the switch, `complete` calls `deleteReplaced` before reporting success. The controller checks the active claim and server identity again. It normally deletes other data claims, but preserves them when it cannot confirm the switch or an expected ZIP grant changed. See the [commit](../../restore/restore.go) and [volume](../../restore/volume.go) code.

### Bootstrap

- `bootstrap.backup` runs as an internal restore, `<server>-bootstrap`, before the server's first start. Another server's restore under that name holds the bootstrap until it is deleted.
- A bootstrapped server whose volume is deleted later reports `BootstrapFailed` until that restore is deleted, which bootstraps it again.

## State and ownership

- **Status loss**: the applied configuration, restart, start and sleep state, the last sleep request, the last scheduled slot and the last counted session are all on the StatefulSet. The world record is on the PVC.
- **The operator never writes a spec it read**, except to pin an empty `serverUID` of a backup or restore. Finalizers are patched alone, so GitOps tools and typed clients see no drift.
