# QuMine Operator changelog

Changes are grouped by release, newest first. Upgrade notes call out steps for existing installations.

## Unreleased

## 0.16.0 · 2026-12-30

**Update the CRDs before you use the new class setting.** Existing worlds need no migration, and upgrading Operator restarts no running server.

- Servers can share one copy of the public game files. Install a [QuMine Cache](https://github.com/qumine/cache), set [`downloadCacheService`](docs/helm.md#download-cache) and turn it on for a class with `spec.downloads.cache: Prefer`. Its servers and the Jobs that check their changes then ask the cache first. If it is down, slow or doesn't have a file, they download directly. Only a file that the cache's administrator blocked stops a start. With `downloadCacheService`, the NetworkPolicies of all servers and their Jobs open the way to the cache's Pods. It needs Server 0.10.0 or newer, and older images ignore it. **A running server takes the change at its next start,** unless its class has `updatePolicy: Immediate` or a `maxUpdateDelay`, which restarts it that long after the class changed. A check that is running at that moment starts again. **Before you go back to an older version, [remove `downloadCacheService`](docs/upgrades.md#with-the-download-cache):** older ones don't start with it.
- The [stats](docs/stats.md#installation-progress) count files that the cache was asked for but didn't deliver, and that then came from their own site, as `mirrorFallbacks`.
- The [management proxy](docs/proxy.md#endpoint-reference) answers a request that follows the logs at once, also while the server prints nothing. Before, the answer came with the server's next line, so a client that waits only so long for it gave up on a quiet server.

## 0.15.0 · 2026-12-30

Existing worlds need no migration, the CRDs are unchanged and upgrading Operator restarts no running server.

- Starting, waking, stopping and deleting a server no longer waits for other servers that change at the same time. Operator reconciled one server after the other, and a sleeping one came last. It now reconciles up to 4 at once, and what someone asked for goes first. Operations of one server keep their order, and backups and restores run as many at a time as before.
- Operator now sends the Kubernetes API [40 requests a second at most](docs/flags.md#load-and-concurrency) on average, where it had no limit, so that a burst of changes leaves room for other clients on a small control plane. Many servers created at once start later than before: the last of 200 after about one and a half minutes. Raise `--kube-api-qps` where that matters, 0 removes the limit. Operator also sends fewer requests: none for a StatefulSet whose status alone changed, and the agent's token not in every pass.
- [`--server-workers`](docs/flags.md#load-and-concurrency) sets how many servers are reconciled at once. **`--server-workers=1 --kube-api-qps=0` is the [way back](docs/flags.md#one-server-at-a-time)** to one server after the other in the old order, without a new image.
- The [stats](docs/stats.md#questions-before-the-world-opens) say what Forge before Minecraft 1.14 asks before it opens a world, while the server waits for an answer in its console. This needs a Server release that reports it.
- The Job of an offline or final backup and the file manager start only once the server's NetworkPolicy for them is there. A backup that waits for it says so in its condition, and a deletion whose final backup waits has a `FinalBackupBlocked` event with the reason.
- Two servers whose names overlap no longer take each other's objects. The ports Service of a server `fox` has the name of the Service of a server `fox-ports`: whichever exists first keeps it, and the other server reports the name as taken. The NetworkPolicies of new servers have the server's UID in their name, such as `fox.job.<UID>`, as `fox-jobs` was the name of two policies. Existing servers keep their policies' names.
- A CA bundle or registry Secret that is rotated while Operator copies it is no longer reverted to the one before.

## 0.14.0 · 2026-12-30

**Update the CRDs before the controller, and [let running backups finish](docs/upgrades.md#upgrade-precautions) first.** With older CRDs no backup to object storage completes, and the operator's log says so. They go on once the CRDs are updated. Existing worlds need no migration, and upgrading Operator restarts no running server.

- A backup completes only if the store has exactly the archive that the server or its backup Job uploaded, and only if that archive can be read to its end. Before, an upload that lost its last part, or a damaged archive, could complete and push out an older backup. It now fails with the reason. This applies to object storage and to every kind of server, needs no other version of Server, and doesn't check existing backups again. While a backup runs, `status.objectStore.captured` shows what was uploaded.
- Verification now unpacks the archive too, still within six hours. That matters for very large ones: 500 GiB need [24 MiB/s on average](docs/backups.md#verification).
- A backup whose upload an older operator completed just before the upgrade fails, because nothing says what was uploaded. Take it again.
- A completed backup can be held with `spec.holdUntil`, up to seven days past its expiry, for example while something still restores from it. The hold counts once `status.heldUntil` is set for the current generation. [Details](docs/schedules.md#hold-a-backup). An older Operator ignores the field and deletes the backup at its expiry, so let holds end before you go back.
- `status.uploadedBytes` of a MinecraftBackup says how much of a running server's archive is uploaded so far. It grows by whole parts, of 64 MiB for most servers, and goes once the backup ends. The final size isn't known before that, so it gives no percentage. Backups of stopped volumes don't have it.

## 0.13.0 · 2026-12-29

Existing worlds need no migration, and the CRDs change in a description alone. Upgrade Operator before you apply a new catalog. Running servers keep running, except those named below.

- Forge for Minecraft 1.7.10 can run on Java 21 with the mod lwjgl3ify, as the GT New Horizons pack for Java 17 and newer needs. Set `spec.software.loaderVersion` to both versions, as in `10.13.4.1614+lwjgl3ify.3.1.0`. [Details](docs/software.md#forge-1710-on-java-21). It needs a catalog from Server v0.9.4 or later. **Go back to an older Operator only while no such server or backup exists:** it picks Java 8 for them, so they can neither start again nor be restored. Other servers keep their image.
- Paper and Purpur 1.18 and 1.18.1, and 1.18.2 before Paper build 360 and Purpur build 1630, become ready behind a gateway with `proxyProtocol: V2`. They can't read the protocol, or not in health checks, so the gateway now reaches them without it, as it does older versions. The server then sees the gateway's address instead of the players', so don't ban or limit by address there. **Servers on these builds can restart with the update,** because their configuration changes. All others keep running.

## 0.12.1 · 2026-12-29

Existing worlds need no migration, the CRDs are unchanged and upgrading Operator restarts no running server.

- A backup can be restored with its saved game versions after a Server release changes the catalog's runtime image digest, as long as the game, loader, build, world data version and installation are unchanged: the new image counts as an approved successor. Before, that restore, and the rollback of a failed update, were refused once the digest changed. Ordinary restores of world and files, saved worlds, imports, resets and copies were never affected.
- The CRDs' field descriptions, which `kubectl explain` and the [reference](docs/reference.md#resource-fields) show, are complete and corrected. They now say, for example, which servers `proxyProtocol` applies to and that installations must not share a backup prefix. The schemas are otherwise unchanged.

## 0.12.0 · 2026-12-27

Existing worlds need no migration, the CRDs are unchanged and upgrading Operator restarts no running server. Upgrade it before you apply the catalog of Server v0.9.0.

- Servers can run Minecraft 1.3.1 to 1.7.10, with a catalog from Server v0.9.0 or later: Vanilla on every release, Paper on 1.7.10, and Forge on 1.5.2, 1.6 and 1.7.10. Players before 1.7 need Gateway v0.6.0 or later. Before 1.7.6 the game knows [operators and allowlisted players by name](docs/access.md#before-minecraft-176).
- A Java world from before Minecraft 1.9 can no longer be set to an older release line, such as 1.6.4 after 1.7.10. These worlds carry no data version, so the change was accepted and the game dropped what it didn't know. 1.8.9 and 1.8.8 stay interchangeable.

## 0.11.0 · 2026-12-26

Existing worlds need no migration, and upgrading Operator restarts no running server. Update the CRDs before the controller.

- Bedrock Dedicated Server takes operators and an allowlist from [`spec.bedrockAccess`](docs/access.md#bedrock-dedicated-server), live and at start. `status.bedrockAccess` lists what the server has. It needs QuMine Server v0.8.0 or later.
- A Bedrock server can no longer be set to a version older than the one that last ran its world. Bedrock opens such a world without a warning.

## 0.10.1 · 2026-12-26

Existing worlds need no migration, the CRDs are unchanged and upgrading Operator restarts no running server.

- `spec.blueMap` works on Vanilla releases newer than the catalog, such as 26.4.1. The version was refused before its check Job could run, which also held back every other change to the server.
- Reading many files of a sleeping or stopped server at once is cheaper: reads within five seconds share one check of its volume. Use the [file proxy](docs/proxy.md#endpoint-reference) to show a drawn [map while the server sleeps](docs/bluemap.md#sleep-statistics-and-removal). Writes are checked each time, as before.

## 0.10.0 · 2026-12-25

Upgrade to manage players, settings and Bedrock on Pumpkin. **If you run Pumpkin, apply the catalog from Server v0.6.0 or later first.** With `proxyProtocol: V2` on the class, Pumpkin servers from 26.4 get a PROXY header from their next start, and older native images refuse to start with it. Remove the flags named below from `extraArgs`, and update the CRDs before the controller. Existing worlds need no migration, and upgrading Operator restarts no running server.

- Pumpkin servers accept [`spec.access`](docs/access.md). `status.access` reports operators and players changed in game, and those from before, once `spec.access` lists something.
- `spec.properties` on Pumpkin sets [`pumpkin.toml` by dotted key](docs/software.md#pumpkin), such as `networking.java.view_distance`.
- `spec.bedrock: {}` on Pumpkin opens [its own Bedrock listener](docs/bedrock.md#pumpkin), without a Geyser sidecar.
- Behind a gateway that sends PROXY v2, Pumpkin from 26.4 sees Java players' real addresses.
- **Breaking:** the flags `--zap-devel`, `--zap-time-encoding` and `--zap-stacktrace-level` are gone, and the operator does not start with them. Remove them from the chart's `extraArgs` before upgrading. `--zap-log-level` and `--zap-encoder` stay. Times are RFC 3339 and errors keep their stack trace, as before.
- The operator's role no longer has `update` on whole objects or the other write permissions the operator never used. If you maintain your own copy of the role, you can remove the same verbs.
- Changing `resetDimension` or `expectedPackImportClaim` of a MinecraftRestore is still refused, now with the same `spec is immutable` message as its other fields.
- When the operator cannot start or its manager stops with an error, it now logs `running the operator` with the reason in `err`. Update any log alert that matches an earlier message, such as `creating manager` or `running manager`.
- A server no longer takes over a Service it does not own that has its name or `<server>-ports`. Before, the operator replaced that Service's selector and ports, and deleting the server deleted it. `Routable`, `BedrockPublished` or `PortsExposed` now names the Service in the way. Rename or delete it, and the operator creates the server's own within a minute. Check for such Services before upgrading: one that was already taken over belongs to the server and stays that way.
- Restoring a Bedrock Dedicated Server that never started now provisions its volume on an amd64 node, where it can run.
- A failed final backup is now reported by an event on the server that waits for it.
- A backup location whose bucket cannot be reached is checked again after ten minutes. Some connection errors made the operator check it in a tight loop.
- Finished backups keep a current `observedGeneration` when their spec changes.
- `UpdatePending` says correctly which backup an update waits for.
- `HEAD` on the file routes of the management proxy needs the `get` verb, like `GET`. It was handled as an upload action and failed.
- An invalid `--download-proxy` is reported before the operator exits.

## 0.9.0 · 2026-12-24

Existing worlds need no migration, and upgrading Operator restarts no running server.

- Pumpkin servers can select [versions outside the catalog](docs/software.md#flexible-java-catalogs), as Java servers can. **Apply the catalog from Server v0.5.0 or later before selecting one.** Older native images refuse the check.
- A Pumpkin server no longer moves to an older version than the one last applied to its world.

## 0.8.0 · 2026-12-23

Existing worlds need no migration, and upgrading Operator restarts no running server.

- Set `spec.wakePolicy: OnRequest` on an OnDemand server to [wake it only by request](docs/lifecycle.md#wake-only-by-request). Players and scanners that try to join a sleeping server then get a message instead of starting it. The default `OnJoin` keeps existing behavior. Update the CRDs before the controller.
- A `startRequest` that arrives while a server goes to sleep is no longer lost. It keeps the server up, or wakes it once it sleeps.

## 0.7.1 · 2026-12-22

Existing worlds need no migration, and upgrading Operator restarts no running server.

- **Upgrade before keeping backups in Backblaze B2.** Deleting a namespace replaced its backup archives there with a few bytes, and so did the daily sweep of orphaned archives. Every earlier release is affected, and the B2 support in 0.6.0 did not prevent it. The operator now [records expiry beside the archives](docs/backups.md#where-expiry-is-recorded) in every store and no longer writes object tags. Tags from earlier releases are still read. Backups whose namespace still exists were not affected. An archive that was already replaced cannot be recovered.
- Restoring a Bedrock Dedicated Server no longer crashes the reconcile and stalls when its class has [no Bedrock listener](docs/bedrock.md) anymore. The restore proceeds, and the server stays blocked afterwards until the class has a listener again.

## 0.7.0 · 2026-12-22

Existing worlds need no migration, and upgrading Operator restarts no running server.

- Set `spec.blueMap` on a Vanilla server from 26.1.2 to [draw a web map](docs/bluemap.md#add-a-map-to-vanilla) of the world. The new `BlueMapReady` condition reports it, and a broken map never keeps players out. Update the CRDs before the controller, and apply the catalog from Server v0.4.0 or later.

## 0.6.0 · 2026-12-22

Upgrade if you run QuMine in a vCluster or keep backups in a store without object tags, such as Backblaze B2. Existing worlds need no migration, and upgrading Operator restarts no running server.

### Added

- Set `--dns-port` when the cluster's DNS Pods listen on another port than 53, as [in a vCluster](docs/flags.md#dns-in-a-vcluster). Managed servers there could not resolve names.

### Fixed

- Deleting a namespace no longer hangs when its backups are in a [store without object tags](docs/backups.md#where-expiry-is-recorded), such as Backblaze B2. Orphaned archives in those stores now expire too.

### Upgrade notes

- No CRD, chart or permission changes. The defaults keep existing NetworkPolicies and archive tags as they are.

## 0.5.0 · 2026-12-22

Upgrade if you run Java servers with Geyser cross-play, then apply the catalog from Server v0.3.2 and restart those servers. Existing worlds need no migration, and upgrading Operator restarts no running server.

- A broken [Geyser](docs/bedrock.md#check-geyser) no longer keeps Java players out. The new `BedrockReady` condition reports it instead. Running servers change at their next start. With older Server runtimes, a Geyser that exits still takes Java offline. The operator needs to reach TCP 19132 on game Pods, and the managed NetworkPolicy allows it.

## 0.4.0 · 2026-12-22

**Upgrade if you back up running servers to an object store.** Those backups never completed in earlier releases.

### Added

- Set `spec.worldPolicy: RequireExisting` on a MinecraftServer to [refuse a start without its saved world](docs/lifecycle.md#require-the-saved-world), for example after a wrong volume mount. New servers and `newWorld` recoveries can still create a world. The default `Auto` keeps existing behavior.
- Set `spec.backups.liveBackupTimeout` on a class to change the agent’s 30-minute [live backup limit](docs/backups.md#upload), up to six hours.

### Fixed

- [Live backups](docs/backups.md#upload) of running servers to an object store now complete. Every earlier release stopped before the upload because the operator lacked a permission it tried to use. It no longer needs that permission. Check that your scheduled backups completed, and take a new one after upgrading.

### Upgrade notes

- [Upgrade the Operator CRDs before the controller](docs/upgrades.md) to use the new fields. Existing servers do not restart.
- Both settings need Server v0.3.0 or later. Older agents ignore `worldPolicy`, but they reject the backup option and fail to start. Update every runtime image of a class before setting `liveBackupTimeout`.
- For [Geyser cross-play](docs/bedrock.md), apply the catalog from Server v0.3.1 and restart affected servers. The Java images of Server v0.2.0 and v0.3.0 cannot serve Bedrock players.

## 0.3.0 · 2026-12-21

### Added

- [Shared voice](docs/voice.md) reports `VoiceChatReady` separately from game readiness. Upgrade the Operator CRDs to select a different listener with class field `spec.exposure.gateway.voiceSectionName`. Existing classes keep `voice`.
- Gateway routes show [lifecycle messages](docs/gateway.md#customize-lifecycle-messages) and release held joins on startup failure. Update Operator CRDs before setting new class or world messages.
- Gateway-backed worlds can customize [Java icons, displayed capacity and Bedrock hints](docs/gateway.md#customize-the-server-list) per class or world. Update the Operator CRDs and Gateway to v0.3.1 with its route CRD before using these settings.
- Classes can select a [separate Bedrock Gateway](docs/bedrock.md#connecting-through-gateway) with `spec.exposure.gateway.bedrockParentRef`. Update the MinecraftServerClass CRD and Operator first. Cross-play can sleep automatically when both Gateways report fresh activity. Upgrade Gateway to v0.4.0 with its route CRD for per-Gateway reports and optional class settings `bedrockWakePolicy` and `bedrockJoinWaitTimeout`.

### Upgrade notes

- [Upgrade the Operator CRDs before the controller](docs/upgrades.md). Existing classes and worlds need no edits, and world volumes are reused. Standalone installations still need no Gateway or Gateway permissions.
- Upgrade Gateway before Operator to use the new Gateway features. With older Gateways, worlds split across two Gateways stay awake until you put them to sleep.
- Gateway routes now show separate built-in messages while a world is provisioning, updating, restoring or failed. Set [`spec.messages`](docs/gateway.md#customize-lifecycle-messages) to change them.
- Server v0.3.0 stops [live backups](docs/backups.md#upload) after 30 minutes. Operator cannot change this limit yet. Check how long your largest world takes before adopting that runtime.

## 0.2.0 · 2026-12-21

### Changed

- New Java servers default to [adaptive heap sizing](docs/software.md#java-heap-sizing) when no heap percentage is set.

### Fixed

- A join during automatic idle sleep keeps a ready world running if Gateway reports the wake before scale-down. The [idle timeout](docs/lifecycle.md) starts again.
- OnDemand worlds stay awake when the current game session recently reported players online, even if Gateway sees no traffic. [Idle sleep](docs/lifecycle.md#control-a-world) still requires fresh Gateway reports.
- Gateway addresses now require current programming on the matching listener. With Gateway v0.2 or later, [Java and Bedrock addresses](docs/bedrock.md#publication-conditions) can remain visible when another port fails if the listener confirms its own ports resolve. Drained routes still require `ResolvedRefs=True`.

### Upgrade notes

- [Upgrade the MinecraftServer CRD before the controller](docs/upgrades.md) and use a compatible Server image for adaptive heap sizing. Stored percentages stay fixed, including the former default of 75%. Older agents use 75% when no percentage is set.
- Existing worlds reuse their volumes. Standalone installations still need no Gateway or Gateway permissions.

## 0.1.0 · 2026-12-21

The first release manages persistent Java and Bedrock worlds on Kubernetes 1.35 and newer. Install the [Helm chart](docs/helm.md) or [Kubernetes manifests](docs/manifests.md), then [create a server](docs/quickstart.md).

### Added

- Run private, LoadBalancer or NodePort worlds without Gateway. Add [shared Java hostnames and wake-on-join](docs/gateway.md), [native Bedrock or Geyser](docs/bedrock.md) and optional [shared voice](docs/voice.md).
- Choose [digest-pinned runtimes](docs/classes.md), flexible Java versions, exact loaders, plugins, Modrinth packs, self-contained server ZIPs and Bedrock packs. Use a private mirror or per-distribution cache.
- [Import existing data](docs/import.md), schedule verified object-store backups or CSI snapshots, restore to a fresh volume and reset Java terrain with a safety backup. Check candidate content and protect changes with `requireBeforeUpdate` and [versioned recovery](docs/recovery.md).
- Follow provisioning separately from startup. Inspect `VolumeHeld`, manage access, use the [authenticated management proxy](docs/proxy.md) and collect optional [private game metrics](docs/monitoring.md).

### Distribution

Linux amd64 and arm64 controller and verification Jobs use UID 65532 on Chainguard Static. [Verify the release](docs/releases.md) including the image, chart, checksums and both manifest bundles. The stable image alias is `ghcr.io/qumine/operator:latest`. Helm defaults to the chart’s matching image.

### Upgrade notes

For pre-release deployments, [update CRDs and controller together](docs/upgrades.md). The [original release notes](https://github.com/qumine/operator/blob/v0.1.0/CHANGELOG.md) retain the detailed development history.
