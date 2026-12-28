# Runtime selection and server packs

## Runtime selection

Each `MinecraftRuntimeCatalog` entry names a game, version, world data version and image digest. Mod loaders also pin `loaderVersion`. The same digest can serve several games. The effective Pod config includes the game selection so changing it still follows the update policy. For a shared download cache, [configure the operator chart](helm.md#runtime-downloads).

Use a separate volume for each native world format. Bedrock Dedicated Server needs amd64 and a class with a Bedrock Gateway listener, a private Service or a dual-protocol LoadBalancer on port 19132. Pumpkin serves Java clients on TCP 25565, and [Bedrock clients](bedrock.md#pumpkin) when you ask for it. The operator keeps both on offline backups. Native servers take no JVM settings or Java addons. The optional [`spec.bedrock` translator](bedrock.md#bedrock-players-on-java) is for Java runtimes only. Paper releases through 1.17.1 receive plain TCP even when a class prefers PROXY v2.

### Old Minecraft releases

Minecraft 1.3.1 to 1.7.10 need Operator v0.12.0 and a catalog from Server v0.9.0 or later. Vanilla runs every release, Paper 1.7.10, and Forge 1.5.2, 1.6 and 1.7.10.

- Players before 1.7 need [Gateway v0.6.0 or later](https://gateway.qumine.io/docs/connections/#minecraft-13-to-16) to join by hostname. They can wake a sleeping server but have to join again once it runs.
- Before 1.7.6 the game knows [operators and allowlisted players by name](access.md#before-minecraft-176).
- Worlds from before 1.9 carry no data version, so the operator refuses an older release line than the one that last ran them, such as 1.6.4 after 1.7.10.

## Java heap sizing

Leave `spec.jvm.heapPercentage` unset to let the Server agent choose the maximum Java heap at startup from the container memory limit. The [Server sizing guide](https://server.qumine.io/docs/runtime/#jvm-sizing) describes the curve. At the default `spec.resources.memory: 2Gi`, a compatible agent targets 65%. At 8 GiB it targets 85%. The remaining memory covers the agent, JVM native allocations and other container costs.

To keep a fixed share, supply an integer from 25 to 90 on the `MinecraftServer`. For example, this sets a 6 GiB maximum heap target in an 8 GiB container.

```yaml
spec:
  resources:
    memory: 8Gi
  jvm:
    heapPercentage: 75
```

The standalone Server chart accepts the string `auto`. On a `MinecraftServer`, remove the field to select adaptive sizing. The class update policy controls when changes roll out. Check [live stats](stats.md) for the actual maximum after startup.

## Flexible Java catalogs

An administrator chooses which Java images can resolve additional versions. `spec.images` holds the tested defaults. Each active distribution in that list can request another exact version if the catalog also provides a matching digest under `spec.javaRuntimes`. A catalog without this field keeps its original restrictions. Deprecated entries cannot be selected through fallback. Pumpkin uses the native image of its own active entry, which has to come from Server v0.5.0 or later, and needs any `spec.javaRuntimes` in the catalog as the opt-in. Its worlds record no data version, so the operator refuses a version older than the one last applied. Bedrock always needs an explicit entry.

The [Server catalog builder](https://server.qumine.io/docs/images/#catalog) writes these groups by default. For a restricted installation, generate the catalog with `--upstream=false`. The fragment below shows how one Java image can support additional Fabric loaders while keeping one release default. Substitute the actual digest everywhere.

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

`spec.software.build` selects a Paper, Leaf or Folia build. An unbundled Purpur build also requires `spec.software.buildSHA256` from a trusted source. Check [supported sources and availability](https://server.qumine.io/docs/compatibility/) before choosing a version.

**Verifying the selection.** For a flexible request, the controller runs the candidate image in a Job without mounting the world. The agent uses the bundled lock when possible. Otherwise it asks the upstream provider for metadata, verifies the downloads, prepares a private installation and calculates its SHA-256. The game never starts in this Job. Allow egress to the distributor, metadata and artifact services. The optional mirror can serve verified game downloads for both the Job and the first game Pod.

The operator records the successful result in `status.checkedRuntime`, tied to a hash of the selection. The controller checks the resolved data version against the existing world **before** a backup or rollout. An unrelated restart or change to the server description reuses the result. The running selection remains in `status.runtime`. `status.runtime.loaderVersion`, `build` and `installSHA256` describe what was applied where relevant. Avoid editing status to change software.

**Failure and recovery.** A failed first check cannot create a game Pod. During an upgrade, a failed check keeps the old configuration. Correct the selector, choose a compatible pack, or change `spec.restartRequest` to retry a transient failure. Restore the matching pack and software settings with a backup. Keep the saved installation digest and the previous image available when planning a rollback.

## Server ZIP imports

`ServerZip` packs need QuMine Server 0.1.0 or newer. An omitted format keeps the existing Modrinth behavior. The ZIP must already include the server mod JARs. The agent does not run pack scripts or resolve client exports.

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

The game and candidate check mount the entire claim read-only at `/imports`. Use storage that permits concurrent readers across nodes. Every game using the claim can read its contents, so keep credentials, private files and world volumes off it. The check never receives the world claim. Keep prior archives available for recovery. To change a pack, update the file or URL and checksum together. Remove `spec.modpack` to uninstall it. See [supported ZIP layouts](https://server.qumine.io/docs/content/#server-zip-files).

Removing or replacing the class claim withdraws access. The controller scales the old workload down even if a replacement fails its check. Wait for the old game and check Pods to terminate before repurposing the claim. A local ZIP recovery pins the verified claim separately from the backup's content hash. The controller records a successful ZIP check in server status. A restore specification alone cannot stand in for that check. A change detected before the switch cancels it. If a grant changes during the switch, the controller checks again before deleting the old volume and retains it on a mismatch. Review the active volume before retrying recovery.

Before downgrading, migrate local packs to a compatible source, verify the replacement Pods no longer mount the import claim and wait for recoveries to finish.

## Content upgrades

The [standalone Server chart](https://server.qumine.io/docs/helm/) has its own upgrade hook. The operator uses the following sequence for a managed upgrade. For a new server, bundled selections are prepared in the game Pod and flexible selections can use an initial check Job.

1. Software, loader, build, image, addon or pack changes can trigger a Job using the **candidate image and configuration**. It has no world claim, agent token or backup request. A running game can stay online during the check. Superseded checks release their quota. An unchanged restart skips the Job.
2. `UpdatePending=True` with reason `CheckingContent` means the Job is running. `ContentCheckFailed` keeps the previous template and restart token. Check the message and Job logs. Fix an incompatible pin or missing file, or use a fresh `spec.restartRequest` for a transient download error.
3. When the update is due, an initialized world with backups enabled gets a stopped-volume `BeforeUpdate` backup before a change of game, build, loader, managed addons or packs. This includes removals. An image rebuild alone does not require a new backup. Set `spec.backups.requireBeforeUpdate: true` to keep the previous template when the class lacks a backup location. Standalone classes can leave it unset.
4. The agent checks local files and starts the game. The check Job cannot test every third-party mod or local edit. Until the replacement first accepts players, `status.upgrade.backup` names the specific backup and UID for rollback. An early exit with code zero can still indicate a failed launch. Once the game becomes ready, later crashes no longer offer the old recovery point.

See [versioned recovery](recovery.md) for switching a saved selection and world together.

Inspect a pending update with the following command.

```sh
kubectl -n default get minecraftserver survival \
  -o jsonpath='{range .status.conditions[?(@.type=="UpdatePending")]}{.reason}{"  "}{.message}{"\n"}{end}'
```

## Pumpkin

On Pumpkin, `spec.properties` are settings of `pumpkin.toml` by their dotted key. They apply at the next start, and a removed one returns to Pumpkin's default. The API refuses keys the runtime manages, such as listeners, sign-in and proxies. See [how the agent applies them](https://server.qumine.io/docs/runtime/#pumpkin).

```yaml
# MinecraftServer.spec
properties:
  - name: networking.java.view_distance
    value: "10"
  - name: pvp.enabled
    value: "false"
```
