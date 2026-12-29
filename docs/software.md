# Runtime selection and server packs

## Runtime selection

Each `MinecraftRuntimeCatalog` entry names a game, version, world data version and image digest. Mod loaders also pin `loaderVersion`. For a shared download cache, [configure the operator chart](helm.md#runtime-downloads).

Bedrock Dedicated Server and Pumpkin each have their own world format and need a separate volume. They take no JVM settings or Java addons, and the operator backs both up offline.

- **Bedrock Dedicated Server** needs amd64 and a class with a Bedrock Gateway listener, a private Service or a dual-protocol LoadBalancer on port 19132.
- **Pumpkin** serves Java clients on TCP 25565, and [Bedrock clients](bedrock.md#pumpkin) when you ask for it.

Java servers can serve Bedrock players through the optional [`spec.bedrock` translator](bedrock.md#bedrock-players-on-java). Paper releases through 1.17.1 receive plain TCP even when a class prefers PROXY v2.

### Old Minecraft releases

Minecraft 1.3.1 to 1.7.10 need Operator v0.12.0 and a catalog from Server v0.9.0 or later. Vanilla runs every release, Paper 1.7.10, and Forge 1.5.2, 1.6 and 1.7.10.

- Players before 1.7 need [Gateway v0.6.0 or later](https://gateway.qumine.io/docs/connections/#minecraft-13-to-16) to join by hostname. They can wake a sleeping server but have to join again once it runs.
- Before 1.7.6 the game knows [operators and allowlisted players by name](access.md#before-minecraft-176).
- Worlds from before 1.9 carry no data version, so the operator refuses an older release line than the one that last ran them, such as 1.6.4 after 1.7.10.

### Forge 1.7.10 on Java 21

Server packs with the mod lwjgl3ify, such as GT New Horizons for Java 17 and newer, need its launcher and a newer Java. Name both versions in `spec.software.loaderVersion`, as in `10.13.4.1614+lwjgl3ify.3.1.0`. The operator then uses the catalog's Java 21 runtime, and the agent checks that the [combination is supported](https://server.qumine.io/docs/content/#packs-with-lwjgl3ify) and fits the ZIP before the server changes. Any other loader version keeps Java 8.

This needs a Server release and catalog that support it. Keep both while a server or a backup you may want to restore uses such a version. An Operator from before this release selects Java 8 for it, and its check fails.

## Java heap sizing

Leave `spec.jvm.heapPercentage` unset to let the Server agent choose the maximum Java heap at startup from the container memory limit. The target is 65% at the default `spec.resources.memory: 2Gi` and 85% at 8 GiB, along the curve in the [Server sizing guide](https://server.qumine.io/docs/runtime/#jvm-sizing). The rest is for the agent, native JVM memory and other container costs.

To keep a fixed share, set an integer from 25 to 90. This example targets a 6 GiB maximum heap in an 8 GiB container.

```yaml
spec:
  resources:
    memory: 8Gi
  jvm:
    heapPercentage: 75
```

The standalone Server chart accepts the string `auto`. On a `MinecraftServer`, remove the field instead. The class update policy controls when changes roll out. Check [live stats](stats.md) for the actual maximum after startup.

## Flexible Java catalogs

`spec.images` in the catalog lists the tested defaults. To request another Minecraft version on Java software, the catalog needs an entry for that distribution that is not deprecated, and a `spec.javaRuntimes` image for the Java major version the game needs. A version that is listed as deprecated stays unavailable. Without `spec.javaRuntimes`, only the listed versions work.

Pumpkin and Bedrock differ:

- **Pumpkin** runs other versions in the native image of its own active entry, which has to come from Server v0.5.0 or later. Any `spec.javaRuntimes` entry in the catalog opts it in. Its worlds record no data version, so the operator refuses a version older than the one last applied.
- **Bedrock** always needs an explicit entry.

The [Server catalog builder](https://server.qumine.io/docs/images/#catalog) writes these groups by default. For a restricted installation, generate the catalog with `--upstream=false`. This fragment lets one Java image serve additional Fabric loaders beside one release default. Substitute the actual digest in both places.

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

**Selecting software.** For a Modrinth pack, set the exact game and loader family. The agent reads the exact loader from the pack. You can also set the loader yourself, but it has to match the pack.

```yaml
# MinecraftServer.spec
software:
  type: Fabric
  version: "1.21.1"
  loaderVersion: "0.18.2"
```

`spec.software.build` selects a Paper, Leaf or Folia build. An unbundled Purpur build also requires `spec.software.buildSHA256` from a trusted source. Check [supported sources and availability](https://server.qumine.io/docs/compatibility/) before choosing a version.

**Verifying the selection.** The controller first runs the candidate image in a Job that never starts the game or mounts the world. Allow egress to the distributor, metadata and artifact services. The optional mirror can serve verified game downloads for both the Job and the first game Pod.

The operator records the result in `status.checkedRuntime` and reuses it for unrelated restarts or edits. It checks the resolved data version against the existing world **before** a backup or rollout. `status.runtime` shows what is applied, including `loaderVersion`, `build` and `installSHA256` where relevant. Change `spec.software` to change software, not the status.

**Failure and recovery.** After a failed first check no game Pod starts. During an upgrade, a failed check keeps the old configuration. Correct the selector, choose a compatible pack, or change `spec.restartRequest` to retry a temporary failure. To roll back, restore the matching pack and software settings together with a backup, so keep the saved installation digest and the previous image available.

## Server ZIP imports

`ServerZip` packs need QuMine Server 0.1.0 or newer. Without a `format`, a pack is a Modrinth pack. The ZIP must already include the server mod JARs. The agent does not run pack scripts or resolve client exports.

For a direct HTTPS download, set the pack author's exact Minecraft version, loader and loader version, and the checksum of the whole ZIP. These fields go under `MinecraftServer.spec`.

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

For a local archive, the administrator sets `spec.packImportClaim: modpack-inputs` on the MinecraftServerClass and provides a dedicated PVC with that name in the server namespace. Put the ZIP at its root, readable by UID 10001. The server owner replaces `url` with `file: server.zip`. The checksum, loader and optional `exclude` patterns work the same way. Without the class field, local imports are disabled.

The game and the candidate check mount the entire claim read-only at `/imports`. Every game using the claim can read its contents, so keep credentials, private files and world volumes off it. Use storage that permits concurrent readers across nodes, and keep prior archives available for recovery.

To change a pack, update the file or URL and checksum together. Remove `spec.modpack` to uninstall it. See [supported ZIP layouts](https://server.qumine.io/docs/content/#server-zip-files).

Removing or replacing the class claim withdraws access. The controller scales the old workload down even if a replacement fails its check. Wait for the old game and check Pods to terminate before you reuse the claim.

If the claim changes before the switch, a recovery with a local ZIP is cancelled. If it changes during the switch, the operator keeps the old volume. Review the active volume before you retry.

Before you downgrade Operator, move local packs to a compatible source, verify that the replacement Pods no longer mount the import claim and wait for recoveries to finish.

## Content upgrades

A new server prepares bundled selections in the game Pod and can use a first check Job for flexible ones. The [standalone Server chart](https://server.qumine.io/docs/helm/) has its own upgrade hook.

1. A software, loader, build, image, addon or pack change can trigger a Job with the **candidate image and configuration**. It cannot reach the world, and a running game can stay online. An unchanged restart skips the Job.
2. `UpdatePending=True` with reason `CheckingContent` means the Job is running. `ContentCheckFailed` keeps the previous template and restart token. Read the message and Job logs, then fix the incompatible pin or missing file. For a temporary download error, use a fresh `spec.restartRequest`.
3. When the update is due and backups are enabled, an initialized world gets a stopped-volume `BeforeUpdate` backup before its game, build, loader, managed addons or packs change or are removed. An image rebuild alone does not need one. By default, a class without a backup location updates without a backup. Set `spec.backups.requireBeforeUpdate: true` to keep the previous template instead.
4. The agent checks local files and starts the game. The check Job cannot test every third-party mod or local edit. Until the new version first accepts players, `status.upgrade.backup` names the backup and UID to roll back to.

To switch a saved selection and its world together, see [versioned recovery](recovery.md). To see why an update is pending, run this command.

```sh
kubectl -n default get minecraftserver survival \
  -o jsonpath='{range .status.conditions[?(@.type=="UpdatePending")]}{.reason}{"  "}{.message}{"\n"}{end}'
```

## Pumpkin

On Pumpkin, `spec.properties` sets keys of `pumpkin.toml` by their dotted path. They apply at the next start, and a removed one returns to Pumpkin's default. The API refuses keys the runtime manages, such as listeners, sign-in and proxies. See [how the agent applies them](https://server.qumine.io/docs/runtime/#pumpkin).

```yaml
# MinecraftServer.spec
properties:
  - name: networking.java.view_distance
    value: "10"
  - name: pvp.enabled
    value: "false"
```
