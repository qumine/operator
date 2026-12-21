# QuMine Operator reference

[Quickstart](quickstart.md) · [Helm guide](helm.md) · [Kubernetes API](../api/README.md)

QuMine Operator creates and manages the Kubernetes resources for each `MinecraftServer`. Its proxy provides access to the console, logs, stats, files, HTTP services and backup downloads.

Choose a `MinecraftServerClass` by name or use the cluster default. The class selects the runtime catalog and determines how players reach the server. The Helm chart runs without QuMine Gateway by default. The binary and Kustomize installation detect `MinecraftRoute` at startup unless you set `--gateway-integration=false`.

- [Controllers](#controllers)
- [Runtime selection](#runtime-selection) and [flexible Java catalogs](#flexible-java-catalogs)
- [Server ZIP imports](#server-zip-imports) and [content upgrades](#content-upgrades)
- [Bedrock players on Java](#bedrock-players-on-java) and [native Bedrock](#native-bedrock)
- [Contracts implemented](#contracts-implemented)
- [Limits and residual risks](#limits-and-residual-risks)
- [Requirements](#requirements)
- [Controller configuration](#controller-configuration)

## Controllers

| Controller | Does |
|---|---|
| `MinecraftServer` | Resolves its class (named, or the one annotated `qumine.io/is-default-class: "true"`); provisions and runs the server; sleep and wake; scheduled and before-update backups; usage and player counts; final backup and volume deletion |
| `MinecraftBackup` | Pins `spec.serverUID` when it is empty; captures (agent or Job), uploads, verifies and stores backups; expiry; deletes or tags archives |
| `MinecraftRestore` | Pins `spec.serverUID` when it is empty; stops the server, takes the safety backup, fills a new volume, checks the software, commits by switching volumes |
| `MinecraftBackupLocation` | `Ready` (bucket reachable, snapshot class exists), finalizer while backups reference it, daily sweep for orphaned archives. The operator keeps a location's bucket open for 5 minutes, so rotated credentials and CA certificates apply within 5 minutes and a spec change at once |
| `MinecraftServerClass` | `Ready` (catalog and backup location exist) |

### Controller identity

The controller Deployment opts in to the Kubernetes API token on the `qumine-operator` ServiceAccount. Other Pods using that account inherit `automountServiceAccountToken: false` unless they override it. The controller disables namespace Service environment variables with `enableServiceLinks: false`. Kubernetes API discovery and the explicit `POD_NAME` and `POD_NAMESPACE` fields remain available.

For a fresh install, apply the complete manifests. If you stage an upgrade, roll out the Deployment with the explicit token mount first, then disable automatic mounting on the ServiceAccount. To roll back to an older template, restore the previous ServiceAccount default first. The controller Pod template change does not change game Pod templates or world volumes.

### Objects of a server

| Object | Name | Notes |
|---|---|---|
| PersistentVolumeClaim | `<server>-data` (after a restore `<server>-data-<restore UID>`) | No owner reference; grows, never shrinks; carries the world record. The StatefulSet annotation `qumine.io/volume` names the active one, or without it the claim its Pod template mounts. |
| ConfigMap | `<server>-config-<hash>` | Everything a Pod starts from (`api/runtime/v1` Config plus Pod settings), named after its hash |
| ConfigMap | `<server>-access` | Operators and allowlist, applied live by the agent |
| Secret | `<server>-agent` | The agent's bearer token, derived from `qumine-operator-key` in the operator's namespace |
| StatefulSet | `<server>` | 0 or 1 replicas. Non-root, read-only root filesystem, no service account token, all capabilities dropped. The Pod exposes the agent port, configured extra ports and the game's ports. Java clients use TCP 25565, including on Pumpkin. Dedicated Bedrock uses TCP and UDP 19132. On Java servers `spec.bedrock` adds these two ports and the `GEYSER_*` environment |
| Service | `<server>` | Headless (the gateway or a proxy in the namespace resolves the Pod through it), or of the class's `exposure.service` type with its annotations, then with the published `spec.ports` too. For dedicated Bedrock and Java servers with `spec.bedrock` it carries 19132 over TCP (`bedrock`) and UDP (`bedrock-rtc`), except as a NodePort Service. Switching between headless and not recreates it |
| Service | `<server>-ports` | Gateway exposure with the class's `exposure.ports` only, while the server has published ports (`spec.ports` without `appProtocol`): of `exposure.ports`' type (LoadBalancer by default) and annotations. Deleted once the server needs none; a Service of that name the server does not own is never taken over |
| NetworkPolicies | `<server>`, `<server>-jobs`, `<server>-files` | Server: game port, and 19132 over TCP and UDP with `spec.bedrock`, from the Gateway's Pods (gateway exposure), from anywhere (Service exposure) or from the server's namespace (no exposure); `spec.ports` from anywhere when the class publishes them, else from the server's namespace; ports with `appProtocol: http` from the namespace and the operator; agent port from the operator; DNS and public egress, or all egress with `network.egress: Unrestricted`. Jobs: no ingress, DNS and public egress. Files Pod: agent port from the operator, DNS only |
| MinecraftRoute | `<server>` | Gateway exposure only. One parent (the class's listener), and with `spec.bedrock` and the class's `exposure.gateway.bedrockSectionName` a second one (that listener) with `bedrockPort: 19132`; drain, wake-on-join, activity reports and messages follow the run state. While the server starts or sleeps, `unavailable.holdTimeout` (the class's `startupTimeout`, at most 5m) asks the gateway to hold joining players and transfer them once the server runs |
| Jobs | `qumine-backup-…`, `qumine-restore-…` (server's namespace), `qumine-verify-…` (operator namespace) | Capture and restore with the server's runtime image, pull secret, RuntimeClass and placement (node selector, tolerations, affinity), so storage that binds on first use provisions a restored volume where the server can run; verification with the operator image |
| Lease | `<server>-operation` | Reserves the server for its one running backup or restore: `spec.holderIdentity` is that operation's UID. A snapshot backup that pauses the server's saves records the pause on it (`qumine.io/saves-paused` and its deadline, when the agent answered the pause, when it resumed, whether saving was turned back on before the operator's resume, and whether the paused process was gone before it answered) |
| Pod | `<server>-files` | Agent-only Pod on a stopped server's volume for the file manager, with the server Pod's RuntimeClass, pull secret and placement; removed after 10 idle minutes, or when the server starts, a backup or restore Job needs the volume, or the server is deleted |

## Runtime selection

Each `MinecraftRuntimeCatalog` entry names a game, version, world data version and image digest. Mod loaders also pin `loaderVersion`. The same digest can serve several games. The effective Pod config includes the game selection so changing it still follows the update policy. For a shared download cache, [configure the operator chart](helm.md#runtime-downloads).

Use a separate volume for each native world format. Bedrock Dedicated Server needs amd64 and a class with a Bedrock Gateway listener, a private Service or a dual-protocol LoadBalancer on port 19132. Pumpkin serves Java clients on TCP 25565. The operator keeps both on offline backups. The optional `spec.bedrock` translator below is for Java runtimes only. Paper releases through 1.17.1 receive plain TCP even when a class prefers PROXY v2.

## Flexible Java catalogs

An administrator chooses which Java images can resolve additional versions. `spec.images` holds the tested defaults. Each active distribution in that list can request another exact version if the catalog also provides a matching digest under `spec.javaRuntimes`. A catalog without this field keeps its original restrictions. Deprecated entries cannot be selected through fallback. Bedrock and Pumpkin always need explicit native entries.

The [Server catalog builder](https://github.com/qumine/server/blob/main/docs/reference.md#catalog) writes these groups by default. For a restricted installation, generate the catalog with `--upstream=false`. The fragment below shows how one Java image can support additional Fabric loaders while keeping one release default. Substitute the actual digest everywhere.

```yaml
# MinecraftRuntimeCatalog.spec
images:
  - type: Fabric
    version: "1.21.1"
    loaderVersion: "0.20.1"
    dataVersion: 3955
    image: ghcr.io/qumine/server@sha256:<image-digest>
javaRuntimes:
  - javaMajor: 21
    image: ghcr.io/qumine/server@sha256:<image-digest>
```

**Selecting software.** For a Modrinth pack set the exact game and loader family. The agent reads the pack's exact loader from the archive. To specify one yourself, use the following fields. An explicit loader has to match the pack.

```yaml
# MinecraftServer.spec
software:
  type: Fabric
  version: "1.21.1"
  loaderVersion: "0.18.2"
```

`spec.software.build` selects a Paper, Leaf or Folia build. An unbundled Purpur build also requires `spec.software.buildSHA256` from a trusted source. Check [supported sources and availability](https://github.com/qumine/server/blob/main/docs/compatibility.md) before choosing a version.

**Verifying the selection.** For a flexible request, the controller runs the candidate image in a Job without mounting the world. The agent uses the bundled lock when possible. Otherwise it asks the upstream provider for metadata, verifies the downloads, prepares a private installation and calculates its SHA-256. The game never starts in this Job. Allow egress to the distributor, metadata and artifact services. The optional mirror can serve verified game downloads for both the Job and the first game Pod.

The operator records the successful result in `status.checkedRuntime`, tied to a hash of the selection. The controller checks the resolved data version against the existing world **before** a backup or rollout. An unrelated restart or change to the server description reuses the result. The running selection remains in `status.runtime`. `status.runtime.loaderVersion`, `build` and `installSHA256` describe what was applied where relevant. Avoid editing status to change software.

**Failure and recovery.** A failed first check cannot create a game Pod. During an upgrade, a failed check keeps the old configuration. Correct the selector, choose a compatible pack, or change `spec.restartRequest` to retry a transient failure. Restore the matching pack and software settings with a backup. Keep the saved installation digest and the previous image available when planning a rollback.

## Server ZIP imports

Upgrade the MinecraftServer, MinecraftServerClass and MinecraftRestore CRDs, Operator and selected runtime images before using `ServerZip`. Use a Server build containing [Server #5](https://github.com/qumine/server/pull/5). An omitted format keeps the existing Modrinth behavior. The ZIP must already include the server mod JARs. The agent does not run pack scripts or resolve client exports.

For a direct HTTPS download, supply the pack author's exact Minecraft version, loader and loader version. Pin the checksum of the whole ZIP. This example shows fields under `MinecraftServer.spec`.

```yaml
software:
  type: Forge
  version: "1.20.1"
  loaderVersion: "47.4.28"
modpack:
  format: ServerZip
  url: https://example.org/server.zip
  checksum: "sha256:<64 lowercase hex digits>"
```

The check Job allows 5 GiB of ephemeral storage for ZIP packs. For large wrapped archives, set `spec.resources.ephemeralStorage` high enough for both archives (up to 4 GiB) plus installation files and logs. The normal game Pod default is 2 GiB.

For a local archive, the administrator sets `spec.packImportClaim: modpack-inputs` on the MinecraftServerClass. Provision a dedicated PVC with that name in the server namespace. Put the ZIP at its root and make it readable by UID 10001. The server owner replaces `url` with `file: server.zip`. The checksum, loader and optional `exclude` patterns work the same way. Leaving the class field unset disables local imports.

The game and candidate check mount the entire claim read-only at `/imports`. Use storage that permits concurrent readers across nodes. Every game using the claim can read its contents, so keep credentials, private files and world volumes off it. The check never receives the world claim. Keep prior archives available for recovery. To change a pack, update the file or URL and checksum together. Remove `spec.modpack` to uninstall it. See [supported ZIP layouts](https://github.com/qumine/server/blob/main/docs/reference.md#server-zip-files).

Removing or replacing the class claim withdraws access. The controller scales the old workload down even if a replacement fails its check. Wait for the old game and check Pods to terminate before repurposing the claim. A local ZIP recovery pins the verified claim separately from the backup's content hash. The controller records a successful ZIP check in server status. A restore specification alone cannot stand in for that check. A change detected before the switch cancels it. If a grant changes during the switch, the controller checks again before deleting the old volume and retains it on a mismatch. Review the active volume before retrying recovery.

Before downgrading, migrate local packs to a compatible source, verify the replacement Pods no longer mount the import claim and wait for recoveries to finish.

## Content upgrades

The [standalone Server chart](https://github.com/qumine/server/tree/main/charts/server) has its own upgrade hook. The operator uses the following sequence for a managed upgrade. For a new server, bundled selections are prepared in the game Pod and flexible selections can use an initial check Job.

1. Software, loader, build, image, addon or pack changes can trigger a Job using the **candidate image and configuration**. It has no world claim, agent token or backup request. A running game can stay online during the check. Superseded checks release their quota. An unchanged restart skips the Job.
2. `UpdatePending=True` with reason `CheckingContent` means the Job is running. `ContentCheckFailed` keeps the previous template and restart token. Check the message and Job logs. Fix an incompatible pin or missing file, or use a fresh `spec.restartRequest` for a transient download error.
3. When the update is due, an initialized world with backups enabled gets a stopped-volume `BeforeUpdate` backup before a change of game, build, loader, managed addons or packs. This includes removals. An image rebuild alone does not require a new backup. Set `spec.backups.requireBeforeUpdate: true` to keep the previous template when the class lacks a backup location. Standalone classes can leave it unset.
4. The agent checks local files and starts the game. The check Job cannot test every third-party mod or local edit. Until the replacement first accepts players, `status.upgrade.backup` names the specific backup and UID for rollback. An early exit with code zero can still indicate a failed launch. Once the game becomes ready, later crashes no longer offer the old recovery point.

See [versioned recovery](lifecycle.md#versioned-recovery) for switching a saved selection and world together.

Inspect a pending update with the following command.

```sh
kubectl -n games get minecraftserver survival \
  -o jsonpath='{range .status.conditions[?(@.type=="UpdatePending")]}{.reason}{"  "}{.message}{"\n"}{end}'
```

### Bedrock players on Java

Set `spec.bedrock: {}` on a compatible Java server to run Geyser Standalone in the same Pod. Use an updated Java 21+ QuMine runtime image with the `geyser` command. The translator connects to Java at `127.0.0.1:25565`. Without Floodgate it uses online authentication. Each Bedrock player needs a Java account. Vanilla 26.3 works in this mode with the bundled Geyser pin.

The managed plugin `geysermc-floodgate` or mod `mr-bwrnnfkb` switches authentication to Floodgate. Access lists accept Floodgate names with a leading dot, which counts toward the 16-character limit. Only the world's Floodgate directory is mounted read-only alongside the sidecar's own scratch volume. Keep the key private to the world. The sidecar requests 100m CPU and 512 MiB of memory. It downloads the runtime image's verified Standalone build, or a matching pair of `spec.bedrock.geyserURL` and `geyserChecksum` pins. Remove manually installed Geyser plugins and mods. The old managed Modrinth Geyser addon is retired through the regular content update.

### Native Bedrock

Use `spec.software.type: Bedrock` with a dedicated world. Leave `spec.bedrock` unset. For routing by hostname, set the class's `spec.exposure.gateway.bedrockSectionName` to the Bedrock listener name and give the server hostnames. The Operator attaches only that listener, serves TCP and UDP 19132, and waits for current Gateway programming before publishing addresses. On-demand worlds can sleep and wake on a join. Bedrock clients must retry after a cold start. A direct LoadBalancer must support TCP and UDP on 19132. The operator waits for a public address, then supplies its first IP through `QUMINE_BEDROCK_PUBLIC_IP`. With a hostname-only provider set the `server-public-ip` property to a reachable IP. Private backends do not need an external address. `BedrockPublished` describes configured exposure. Follow the [public two-player test](https://github.com/qumine/server/blob/main/docs/bedrock.md#public-acceptance-test) before advertising a provider.

```yaml
# MinecraftServer.spec
software:
  type: Bedrock
  version: "1.26.71.1"
bedrockPacks:
  - url: https://packs.example.org/survival.mcaddon
    checksum: "sha256:<64 lowercase hex digits>"
```

Back up Bedrock offline. Include the activation files in the world and the agent's archived pack bytes under `.qumine`. For Geyser on a Java server use `spec.bedrock` instead.

## Contracts implemented

- **What is held back** (`resolve`): only what the server's state cannot take. Software, addons, `spec.modpack` and `spec.bedrockPacks` together (world compatibility: Vanilla to another Java runtime; Paper, Purpur, Leaf and Folia among each other; a Fabric, Quilt, Forge or NeoForge world keeps its loader; while software is held back, a changed addon list or modpack is held back with it and the applied ones stay), downgrades, removed and deprecated catalog entries, volume shrink, unknown time zones, unparsable schedules, `OnDemand` without gateway exposure (runs `Always`), and a missing EULA acceptance (blocks the first start, stops a server that ran). A blocked server whose applied configuration is missing or does not match its hash is scaled to zero as well, and a blocked server that is stopped (`runStrategy: Stopped`, the missing EULA acceptance, or that configuration) gets a stopped, drained route, so joins get the stopped message instead of being held for a start. Resources, storage size, player counts and hostnames apply as written.
- **Edits never interrupt a running server.** Its Pod template is only rewritten when it is not running, on `restartRequest` (also retrying a crash-looping server), with `updatePolicy: Immediate` for platform changes, or when `maxUpdateDelay` expires (waiting up to an hour for players to leave). Run state (replicas and the operator's annotations) has its own server-side apply field owner, so it never touches the template. An operator upgrade that renders templates differently reaches each server on its next start.
- **Sleep and wake** (`OnDemand`):
  - While awake, the route asks for activity reports at a third of the idle timeout. The operator times counter changes with its own clock and persists them (`status.activity`) at most every 15 minutes.
  - After observing a fresh gateway report, it sleeps when `activeSequence` was unchanged for `idleTimeout` while `reportSequence` kept moving, or after a clean exit (code 0). Otherwise it reports `Degraded=GatewayNotReporting` and stays up. A drain neither starts nor finishes while the server's agent captures a backup, and a backup that would start during a drain waits for the server to sleep.
  - It also sleeps on a new `sleepRequest`, also while starting or crash-looping, without idleness or gateway reports. The request waits for the route and for an agent capture; one that cannot act (another run strategy, already asleep or draining, no hostnames) is recorded without effect, as is one that arrives while the server wakes. A request made during a restore, a bootstrap or while the spec is blocked waits and acts if the server is awake afterwards. The token is recorded on the StatefulSet (`qumine.io/sleep-request`) in the same apply that starts the drain, and `status.observedSleepRequest` mirrors it. A `SleepRequested` or `SleepRequestIgnored` event says what a new token did.
  - While an awake server drains, or a requested sleep waits for a backup, `Progressing` is True with reason `GoingToSleep`.
  - Sleep: persist `status.wake`, then drain with wake-on-join and the class's sleeping message, wait for every parent's `Programmed` (True, or False for a parent that does not serve the route) at the drained generation (at most `stopGracePeriod`), then scale to zero.
  - Wake: a higher `wakeRequests` than the baseline, or a new `startRequest`, scales up first and then moves the baseline.
- **Backups.**
  - One operation per server at a time, in creation order; a restore's safety backup runs as part of it. A safety backup is told by its `BeforeRestore` trigger, which the admission policy reserves for the operator, and the restore's server UID, not only by its name and `qumine.io/safety-backup-of` annotation, which a user can give a `Manual` backup. An operation is admitted by an optimistic write of its UID to the server's operation Lease (read uncached) before its first side effect, so two that both see themselves first in the queue never both run; the reservation lapses once its holder has left the queue, and an admitted operation keeps its turn when an older one joins the queue late. A restore that fails or is deleted cancels its safety backup unless that started; a started one finishes and is kept. A backup deleted while it runs keeps its place until the server's saves resumed and its capture Job is deleted with no Pod of it left running (read uncached); it then ends `Failed`, and the cleanup of its storage retries without holding the server. A running backup that fails records that in its `Succeeded` condition before it resumes saves or cleans up, so a pass that retries the cleanup never completes it. A capture of the stopped volume that fails ends the same way as a deleted one: its Job is deleted, and it stays `Running`, holding the server stopped and its place, with the failure in its `Succeeded` condition, until no Pod of that Job runs (read uncached). A `BeforeUpdate` backup is taken before a change of the world format (a new software type or a newer data version) and, when the applied configuration is known, before a change of `spec.modpack` (its URL, checksum or excludes), which can remove modded blocks from the world. A `BeforeUpdate` backup that has not started is deleted when its update is reverted or replaced. An update from a configuration whose ConfigMap is missing or does not match its hash (read uncached before it counts as either) is checked against the world recorded on the volume instead, and takes its `BeforeUpdate` backup when none is recorded; when that backup fails, the server stays stopped.
  - A running server is captured by its agent (pausing saves), a stopped or sleeping one by a Job on the volume without waking it, and `BeforeUpdate`, `BeforeRestore` and `Final` always from the stopped volume. The server stays stopped while such a Job runs; a join waits for it. A capture of the stopped volume (a Job or a snapshot) starts only once uncached reads show the StatefulSet at zero replicas and neither the server nor the files Pod. How a backup captures is read from `status.capturedBy`, and a backup that starts drops the run state a copied manifest carries in its metadata.
  - Multipart upload through pre-signed part URLs, an operator-side size check, verification in a Job, then a conditional server-side copy to the final key (see `docs/backups.md`). VolumeSnapshot locations take CSI snapshots, pausing saves on a running server for at most 5 minutes (a snapshot that is rejected or not cut by then fails the backup, as does a cut after that deadline, also one seen only later), and any snapshot that is not cut within 5 minutes of its request (the VolumeSnapshot's creation) fails the backup, so a stopped server is not held for a snapshot controller that is down; the pause is the agent's (`POST /v1/saves/pause` and `/v1/saves/resume`, see agent/v1), which turns saving back on by itself a minute after the operator's deadline, should the operator be gone. The server process whose agent is asked to pause (its Pod's UID and the server container's restart count, read uncached, as is the Pod that is owed the resume) is recorded on the server's operation Lease before the pause is asked for (a backup's metadata is the user's to edit), and is owed a resume until its agent answered it or the process is gone (its Pod replaced or its container restarted), also when the backup is deleted (except in a terminating namespace); until then the backup keeps the server's reservation, also once it failed or completed. Saving that was off before the pause stays off; the agent decides that. The snapshot is requested only once the agent answered the pause, the world flushed; a pass waits at most 30 seconds for the answer, and later passes ask again, under the same pause ID, until the deadline. A pause the agent refuses fails the backup with its message, and an agent that predates the pause API (404) fails it too; there is no console fallback. A process that replaces the paused one before the snapshot is requested (a new Pod, or the container restarted in place) is paused and flushed again; once it is requested and until the cut is recorded, any server process other than the paused one, or one that cannot be told (any server Pod, for a stopped volume; read uncached), fails the backup and its snapshot is deleted. The cut (the snapshot's `creationTime`) is recorded as `status.volumeSnapshot` before the resume is sent. The snapshot counts only once the agent answered the resume with the pause still held; the backup fails when saving was turned back on before that (by the agent's own deadline, a stop or a restart), or the paused process was gone before it answered. A server deleted while its resume is still owed takes the pause record (its operation Lease) with it; the snapshot then counts on the cut's deadline check alone. The cut releases the server, which may then stop, sleep, start or be deleted (and its class or the location removed) while the backup waits for `readyToUse` to complete; a snapshot deleted after the cut fails the backup instead of being cut again. The cut releases the server before the resume is answered: if the server stops or sleeps before its agent answers, which happens only when the resume has to be retried, the backup fails rather than count a snapshot it could not confirm. The snapshot is named after the backup and labelled `qumine.io/operation` with its UID; one the backup did not create is never used, and the snapshot of a backup that fails or is deleted before it completes is deleted with it.
  - Uploads are capped at the server's volume size. Pruning keeps `spec.backups.keep` scheduled backups. `status.expirationTime` is the earliest of `retainUntil` and the class's retention for the trigger, with failed backups kept a week.
  - Deletion deletes the archive (key checked against namespace, server UID and backup UID). While a namespace terminates, the archive is tagged with its expiry for the sweep instead. A location's bucket and prefix belong to one installation: the sweep deletes archives no backup in this cluster owns (see `docs/backups.md`).
- **Backup origin** is projected by the controller for live uploads and supplied to stopped-volume Jobs. Upgrade Operator before switching to Server 0.1.0. See [backup storage](backups.md).
- **Restores**: as described in the API. A running restore works only once the server controller completed its hold for it: it scaled the server to zero, removed the files Pod and applied the Jobs' NetworkPolicy, and records the restore's UID on that policy last (`qumine.io/restore-hold`), also for a server that cannot be rendered yet. The commit is a single optimistic-locked patch of the StatefulSet's volume annotation, made only while uncached reads show the StatefulSet at zero replicas and neither the server nor the files Pod. Without a StatefulSet, recording the world commits the server's first volume, only on the volume the server selects and while no other volume holds a world; otherwise the restore fails and the server keeps its volumes. A restore completes only once an uncached read shows the server on the restored volume. A restore fills only a volume the operator created for it (labelled `qumine.io/operation` with its UID), never one its metadata names, and commits only the claim that was filled: its Job's Pod template records the claim's UID (`qumine.io/claim-uid`), checked uncached before the world is recorded and again before the switch, and a snapshot restore commits only a claim provisioned from the backup's snapshot. Before the commit, the restored world must open in the runtime the server will start by its software rules: `spec.software`'s, or the applied one while `spec.software` is held back (a deprecated or removed catalog entry, say); otherwise the restore fails (`IncompatibleSoftware`, `DowngradeRejected`). The world's data version is the newer of what the restore Job found in the archive and what the backup recorded; a capture of a stopped volume records the world format recorded on the volume, with the server's runtime details only when that runtime saved it (a runtime applied while the server stayed stopped never opened the volume). The server never starts a runtime that cannot open the world on its volume: when the `BeforeUpdate` backup of a restored world fails, the update to that runtime stays back and the server stays stopped (`Ready` says why), its route stopped and drained so joins get the stopped message instead of being held, instead of starting its previous runtime. A template that a failed `BeforeUpdate` backup keeps is rendered again on the active volume before it starts. A restore that fails or is deleted before its commit rolls back: its volume, Job and request Secret are deleted. A deleting server is never held, so its restores that have not committed fail (`ServerNotFound`) and roll back, and its final backup captures the volume it ran on; one that committed finishes its cleanup. Whether a running restore committed is read uncached from the commit point, never from its metadata, so one whose commit was made but not recorded completes, and a copied restore restores. A volume no restore Job fills (from a VolumeSnapshot, or a new world) is mounted by a Job that only prints the agent's version, so storage that binds on first use provisions it (the restore fails if that Job fails), and the restore commits once it is bound; every pass before the commit reads the snapshot uncached, which must still have its recorded UID. A snapshot restore's volume requests at least the snapshot's restore size (the backup's `status.sizeBytes`), and a snapshot that needs more than the server's volume (`spec.storage.size`, or the current volume when larger) fails the restore (`DownloadFailed`) before the server is held; so does an archive backup whose archive could not fit twice (it is downloaded into the restored volume and extracted beside it). A new world's volume records the restore's settings (`qumine.io/new-world`), which the server starts it from instead of `spec.bootstrap`. `bootstrap.backup` runs as an internal restore, `<server>-bootstrap`, before the server's first start; another server's restore under that name holds the bootstrap until it is deleted. A bootstrapped server whose volume is deleted later reports `BootstrapFailed` until that restore is deleted, which bootstraps it again.
- **Status loss**: the applied configuration, restart, start and sleep state, the last sleep request, the last scheduled slot and the last counted session are all on the StatefulSet; the world record is on the PVC.
- **The operator never writes a spec it read**, except to pin an empty `serverUID` of a backup or restore. Finalizers are patched alone, so GitOps tools and typed clients see no drift.
- **Game Pod metrics** are off by default. Set `--server-metrics-namespace` to the collector namespace after upgrading the game images. This reserves port 9090 and the name `metrics` for the agent. The [chart guide](helm.md#game-pod-metrics) describes the collector labels and ingress rule. The authenticated stats proxy continues to work independently.
- **Extra ports** (`spec.ports`):
  - The container ports follow the applied configuration, so they change at the next start (`UpdatePending`), like addons and `spec.configs`. The Services, the NetworkPolicy and the proxy's HTTP route follow `spec.ports` at once. A port added while the server runs is published and opened at once but answers only once the software listens on it, usually after the next start installs or configures it; the HTTP route answers 502 until then. A port removed while the server runs leaves the Service and the NetworkPolicy at once, so it is closed although the software listens until the next start.
  - Published ports are those without `appProtocol`. With gateway exposure they go on `<server>-ports` when the class has `exposure.ports`; with Service exposure on the server's own Service; otherwise nowhere. Ports with `appProtocol: http` are never published: the operator's proxy reaches them.
  - A NodePort Service asks for each port's own number as its node port when it lies in 30000–32767, and keeps a node port it already holds. When the API server refuses a node port (taken, or outside the cluster's range), the operator applies the Service again without new node ports, the cluster allocates them, and later passes keep those.
  - `status.ports` lists each published port's public address and port, and `PortsExposed` (only while `spec.ports` is not empty) says whether they work: True (`Exposed`) when every published port has its own number, on the load balancer's address or, for NodePort, on any node's (`address` empty), and also when every port has `appProtocol: http`; False with `NotExposed` (the class publishes no extra ports), `AddressPending` (the Service is being created or updated, or has no load balancer address or node ports yet) or `NodePortChanged` (the cluster gave another node port, which `status.ports` shows, while the software advertises its own number).
- **Bedrock** (`spec.bedrock`):
  - The sidecar gets Geyser's network settings as environment overrides: `GEYSER_BEDROCK_PORT=19132`, `GEYSER_BEDROCK_SIGNALING_MODE=builtin` (never Mojang's NXS service, which registers with an outside service) and `GEYSER_BEDROCK_SIGNALING_STUN_DISCOVERY=false`. Behind a gateway, Geyser trusts the forwarded client address (`GEYSER_ADVANCED_BEDROCK_SIGNALING_TRUSTED_PROXIES=0.0.0.0/0,::/0`, `GEYSER_ADVANCED_BEDROCK_PREFER_SIGNALING_PROXY_ADDRESS=true`), safe only because the NetworkPolicy admits 19132 from the gateway's Pods alone, and the gateway rewrites the advertised candidates. Behind a LoadBalancer Service, Geyser advertises the load balancer's first IP address (`GEYSER_BEDROCK_SIGNALING_ADVERTISE_ADDRESSES`); a server that does not run yet waits for it.
  - Changing the translator environment updates the Pod template. A pending content change can delay this until the corresponding backend and authentication configuration can roll together.
  - `BedrockPublished` (for native Bedrock or while `spec.bedrock` is set) and `status.bedrockAddresses`: with gateway exposure True once the Bedrock listener accepted the route and resolved its backend, with each of the route's hostnames not lost to a conflict and the listener's port; with a LoadBalancer Service True with each load balancer address and 19132. False with `NoBedrockListener` (the class has no `bedrockSectionName`, or the listener has not accepted the route; its message is passed on), `NoHostnames`, `UnsupportedExposure` (a NodePort Service gives TCP and UDP different node ports; no exposure at all) or `NoAddress` (no load balancer address yet, or only a hostname, which Geyser can't advertise).
  - `Routable` follows the Java parent for Java runtimes and the Bedrock parent for native Bedrock.
- **[Live game statistics](stats.md)** include optional TPS, MSPT and player names from the runtime. Access requires `get minecraftservers/stats`.

- **Proxy API** (`proxy`, `:8443`): `TokenReview` plus a `SubjectAccessReview` on `minecraftservers/console|logs|files|stats|http` and `minecraftbackups/download`. A files request passes its query to the agent as is (`ifMatch`, `ifNoneMatch`, `archive=zip`, see agent/v1) and the agent's `ETag` back. `POST` file operations need `update` (`?op=mkdir`), or `update` and `delete` (`?op=rename`: a move is also a delete, so a role that may write but not delete cannot move files away); any other op gets 400 before any review. `stats` is a running server's state, players, CPU and memory from its agent, 409 `not_running` without a running server Pod (see `docs/stats.md`). A request body must arrive within 30 seconds, except an authorized upload's. A 500 carries no details, which go to the operator's log; any 5xx from the agent's side, a mesh's 502 to 504 included, becomes such a 500. A files Pod the namespace's quota, LimitRange or Pod Security refuses is a 409 with the API server's reason, also logged.
- **Proxy HTTP route** (`GET` and `HEAD /v1/namespaces/{ns}/servers/{name}/http/{port}/{path}`, `get minecraftservers/http`): forwards to a `spec.ports` entry with `appProtocol: http`, named by its number or its name (else 404), on the server's running Pod only, dialled directly at its Pod IP, not through the agent and never on a files Pod; a server whose process does not run gets 503 with `{"reason": "NotRunning", "message": …}`. Nothing else crosses:
  - The path after the port and the query pass as they are. Request headers: only `Accept-Encoding`, `If-None-Match`, `If-Modified-Since`, `Range` and `If-Range`, never the bearer token or cookies. Response headers: only `Content-Type`, `Content-Encoding`, `Content-Length`, `Content-Range`, `Accept-Ranges`, `ETag`, `Last-Modified`, `Cache-Control` and `Vary` (no `Set-Cookie`), and the body as it was encoded.
  - Redirects are not followed. A `Location` passes back only when it is a path, without scheme or host (no `//`, backslash, space or control character), as it is, so the client resolves it against the proxy's URL; any other redirect is a 502.
  - 10 seconds to connect and 10 more for the response's headers (504 after a timeout, 502 when the port does not answer); the body is capped at 64 MiB: a larger `Content-Length` is a 502, and a longer body is cut off by aborting the connection, so a client never takes part of it for the whole.
  - The port's software is the tenant's, so its failures go to the client as the error's message, and the operator logs only a debug line for a port that does not answer.
- **Proxy TLS**: the proxy serves HTTPS only. By default the operator creates a self-signed CA and a certificate for `<service>.<namespace>.svc` and `<service>.<namespace>.svc.cluster.local` (`--proxy-service-name` in the operator's namespace) in the Secret `qumine-operator-proxy-tls`, which every replica serves (the replica that loses the race to create it serves the winner's). Each replica reads the Secret hourly: the certificate lasts 90 days, the first replica to find less than 30 days left renews it, and every replica serves the renewed one within the hour, without a restart. The CA lasts 10 years; one that would expire before a new certificate is replaced with it. The CA is published as `ca.crt` in the ConfigMap `qumine-operator-proxy-ca`, so clients in the cluster trust that and connect to `https://qumine-operator-proxy.qumine-system.svc:8443`, for example `kubectl -n qumine-system get configmap qumine-operator-proxy-ca -o jsonpath='{.data.ca\.crt}' > proxy-ca.crt` and `curl --cacert proxy-ca.crt`. For clients outside the cluster, or a CA of your own, mount a certificate for the names they use (a `kubernetes.io/tls` Secret, from cert-manager for example) and pass its directory as `--proxy-cert-dir`: the proxy serves its `tls.crt` and `tls.key`, reloaded when they change, and the operator manages no certificate.
- **User roles** (`config/rbac/user-roles.yaml`): `qumine-edit` and `qumine-proxy` aggregate into the built-in `edit` and `admin` roles, `qumine-view` into `view` (with `get` on `minecraftservers/stats` and `minecraftservers/http`, what a server's players see anyway), so whoever may edit a namespace may run servers in it. If the catalog is meant to restrict the images tenants run, give them roles limited to QuMine's resources (these three) instead of `edit`, which can create Pods itself; the operator trusts an applied configuration only while it matches its hash, but that is an integrity check, not a boundary.

## Limits and residual risks

- **Single-cluster state in memory**: activity and usage ticking are in memory between persists, so an operator restart can delay a sleep by up to 15 minutes and lose up to 15 minutes of `runningSeconds`.
- **Files Pod scheduling**: a files Pod and a starting server would share a ReadWriteOnce volume. The operator deletes the files Pod and scales up only once it is gone (a join waits meanwhile), a capture of the stopped volume waits until it is gone, and the proxy answers 409 while the server starts or stops, while a restore or a backup Job uses the volume, and while the server is deleted, also when that began (or the server was replaced under its name) while the files Pod started.
- **VolumeSnapshot backups** are tested end to end only with csi-driver-host-path on a single node (`hack/e2e-csi.sh`, see the [CSI guide](csi-test.md)); envtest has no CSI snapshotter.
- **Final backups that fail** block the server's deletion (data safety first), and so does another backup under the final backup's name (only a completed `Final` backup with the server's UID counts; the conflict is reported as a `FinalBackupConflict` event on the server), and so does a class that cannot be resolved while the server has an initialized volume: whether it would back up is unknown, so the volume is kept and a `FinalBackupBlocked` event says so (unless the namespace terminates, which deletes the volume anyway). Set `spec.backups.finalBackup: false` to delete it anyway.
- **Service exposure on single-node load balancers.** k3s ServiceLB (also OrbStack's) binds each LoadBalancer's port on the node, so only one Service can hold 25565 there: a second server's load balancer (or one next to the gateway's) stays pending. Use the gateway, `type: NodePort`, or a load balancer that assigns an address per Service (MetalLB, a cloud).

## Requirements

- Kubernetes 1.35 or later.
- The gateway integration needs QuMine Gateway, including the GatewayClass, Gateway and MinecraftRoute CRDs. Standalone classes need none of them.
- For gateway exposure, label the gateway Pods with `gateway.networking.k8s.io/gateway-name`. Service exposure needs a load balancer implementation (cloud, MetalLB, k3s ServiceLB) or node ports.
- Cluster DNS Pods matching `--dns-pod-labels`, and a CNI that enforces NetworkPolicies (otherwise they are ignored).
- For object-store backups: an S3-compatible store (AWS S3, MinIO, RustFS, Garage, …) with pre-signed URLs, multipart uploads (and listing a key's uploads), server-side copy with `x-amz-copy-source-if-match`, and object tagging, reachable from server Pods. A store on a private network needs `--egress-allow-cidrs`.

## Controller configuration

`config/policy` reserves backup triggers other than Manual for the operator. Its binding passes the `qumine-operator` ServiceAccount to the policy as its parameter, and `config/kustomizeconfig.yaml` carries an overlay's `namespace`, `namePrefix` and `nameSuffix` into the binding. Without that ServiceAccount, every backup create is refused.

The Kustomize Deployment uses the defaults below with leader election enabled. Set controller flags in your Kustomize overlay or use the Helm chart’s [`extraArgs` setting](../charts/operator/values.yaml).

| Flag | Default | Purpose |
|---|---|---|
| `--operator-namespace` | `$POD_NAMESPACE` or `qumine-system` | Backup credentials, pull secrets, the agent token key, verification Jobs |
| `--operator-image` | the image of the operator's own Pod, found through `$POD_NAMESPACE` and `$POD_NAME`; required outside a Pod (`make operator-run` passes `$(OPERATOR_IMAGE)`) | Image of verification Jobs, which get the location's credentials |
| `--proxy-bind-address` | `:8443` | Proxy API; `0` disables it |
| `--proxy-service-name` | `qumine-operator-proxy` | The proxy's Service in the operator namespace, which the managed certificate's DNS names come from. Set it in an overlay that renames the Service, with `namePrefix` say |
| `--proxy-cert-dir` | none | Directory with the proxy's `tls.crt` and `tls.key`, reloaded when they change, instead of the certificate the operator manages |
| `--egress-deny-cidrs` | private, shared, loopback, link-local and multicast ranges | Ranges server Pods can never reach under `network.egress: Internet` |
| `--egress-allow-cidrs` | none | Ranges server Pods and Jobs may reach despite the deny list, such as a self-hosted object store |
| `--ca-bundle` | none | ConfigMap in the operator namespace (key `ca.crt`) with extra CAs for object stores with a private CA, trusted by the operator, server Pods and Jobs. The stock deployment does not set it; add it in an overlay together with the ConfigMap. While a configured ConfigMap is missing, the system roots apply and Jobs start without it |
| `--dns-namespace`, `--dns-pod-labels` | `kube-system`, `k8s-app=kube-dns` | DNS egress rule |
| `--operator-pod-labels` | `app.kubernetes.io/name=qumine-operator` | Agent-port ingress rule |

See [runtime mirrors](helm.md#runtime-mirrors) for `--catalog-mirror-service=name.namespace` and repeatable `--download-mirror=Paper=https://cache.example.net`.
