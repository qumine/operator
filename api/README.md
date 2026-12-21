# QuMine API

Kubernetes API for running Minecraft Java Edition and dedicated Bedrock servers. The operator owns the qumine.io resources. The gateway and runtime own their respective [contracts](contracts.md). Use it with `kubectl`, GitOps, a UI or your own tooling.

| Group | Kind | Scope | Purpose |
|---|---|---|---|
| `qumine.io` | `MinecraftServer` | Namespaced | One server with its own persistent world: software, size, settings, addons, modpack, backups |
| `qumine.io` | `MinecraftServerClass` | Cluster | Optional infrastructure profile: runtime catalog, how players reach servers (gateway or Service), placement, backup location, operational defaults |
| `qumine.io` | `MinecraftRuntimeCatalog` | Cluster | Software type + version → digest-pinned runtime image (with its mod loader version for Fabric, Quilt, Forge and NeoForge), plus an optional pull secret |
| `qumine.io` | `MinecraftBackupLocation` | Cluster | Where backups are stored: an S3-compatible bucket, or CSI snapshots |
| `qumine.io` | `MinecraftBackup` | Namespaced | A consistent backup that outlives its server |
| `qumine.io` | `MinecraftRestore` | Namespaced | Replaces a server's data from a backup, an archive or a new world |
| `gateway.qumine.io` | `MinecraftRoute` | Namespaced | Hostname route attached to a Gateway API `Gateway`; written by the operator |

Other Go packages:
- **`runtime/v1`:** the files, ports and configuration the runtime image reads.
- **`agent/v1`:** the HTTP API and job modes of the agent in every server Pod.

## A server

```yaml
apiVersion: qumine.io/v1alpha1
kind: MinecraftServer
metadata:
  name: survival
spec:
  eula: {accepted: true}          # https://aka.ms/MinecraftEULA
  software: {type: Paper, version: "26.3"}
  resources: {memory: 4Gi, cpu: "2"}
  storage: {size: 20Gi}
  runStrategy: OnDemand           # sleeps when idle, wakes when a player joins (needs the gateway)
  hostnames: [survival.example.com]
  game: {motd: "§aSurvival", difficulty: Hard}
  backups: {schedule: "@daily", keep: 7}
```

Everything else has defaults:
- `resources`: 2Gi of memory, 1 CPU, 2Gi of ephemeral storage
- `storage`: 10Gi
- heap: 75% of memory
- `runStrategy`: `Always`
- `idleTimeout`: 15m
- class: the cluster's default class (annotated `qumine.io/is-default-class: "true"`)

A server needs nothing but its software and an accepted EULA.

## Reading server status

The [lifecycle guide](../docs/lifecycle.md) describes `status.phase`, including Provisioning before the server container starts, and the VolumeHeld condition. Use Ready to determine when Minecraft accepts players. A wake can be in progress with zero replicas while the file manager releases the volume.

## Who writes what

| Component | Reads | Writes |
|---|---|---|
| You (kubectl, GitOps, a UI) | `MinecraftServer`, `MinecraftBackup`, `MinecraftRestore` status | their spec |
| Cluster admin | | classes, catalogs, backup locations |
| Operator | servers, classes, catalogs, backup locations, Gateways, route status, agent status (polled) | StatefulSet (0/1 replicas), PVC, ConfigMaps, Services, NetworkPolicies, `MinecraftRoute` spec, backup/restore/verification Jobs, all `qumine.io` status |
| Gateway | `MinecraftRoute`, `Gateway`, `Service`, `EndpointSlice` | route status (`parents` with per-parent `conflictedHostnames`, `wakeRequests`, `activity`) |
| Agent (in the server Pod) | its mounted config | nothing in Kubernetes; the Pod has no service account token |

The gateway does not import `qumine.io`; the operator is the only component that knows both groups.

**Exposure.** A class exposes its servers in one of two ways:
- **`exposure.gateway`:** every server's hostnames go on a QuMine gateway, so all servers share one address. This is required for `OnDemand` sleep and wake and for the PROXY protocol.
  - The Gateway uses GatewayClass `controllerName: gateway.qumine.io/minecraft` and listeners of `protocol: gateway.qumine.io/Minecraft`, plus one of `gateway.qumine.io/Bedrock` for Bedrock players (`bedrockSectionName`, see the Bedrock contract below).
  - Gateway data-plane Pods carry `gateway.networking.k8s.io/gateway-name: <Gateway name>`, which the operator's NetworkPolicy relies on.
  - To limit which namespaces may attach routes, use the listener's `allowedRoutes`.
- **`exposure.service`:** each server gets its own `LoadBalancer` or `NodePort` Service, without a gateway. `status.addresses` lists the load balancer's addresses; for a NodePort the `Routable` condition names the port. Every server's Service uses port 25565, so the load balancer must give each Service its own address (MetalLB, a cloud); k3s ServiceLB on a single node cannot.

Without exposure, servers are reachable only from Pods in their own namespace (such as a Velocity proxy) and with `kubectl port-forward`; `Routable` is False with reason `NotExposed`.

**Proxy API.** UIs and tools reach console, logs, files, live stats (CPU, memory, players), a server's own HTTP ports (`spec.ports` with `appProtocol: http`, such as a web map) and backup downloads through the operator's proxy API.
- Each request is authorized with a `SubjectAccessReview` on a subresource, for example `create` on `minecraftservers/console`, so access is ordinary RBAC. The operator's `qumine-proxy` ClusterRole grants all of them and aggregates into `edit` and `admin`. `qumine-view`, aggregated into `view`, grants `get` on `minecraftservers/stats` and `minecraftservers/http` too: stats reveal no more than `kubectl top`, and an HTTP port serves what the server's players see.
- The agent authenticates the operator with a per-server bearer token. The operator derives it from a key in its own namespace, and the NetworkPolicy admits only the operator to the agent port.
- The agent treats everything in its Pod as untrusted plugin and mod code, so its API grants nothing that code couldn't already do.
- For a stopped or sleeping server, the proxy runs a temporary agent-only Pod on the volume, so files are available whatever the run state.

## Contracts

- **Run strategies.** `runStrategy` is `Always`, `OnDemand` or `Stopped`, and defaults to `Always`.
  - It is not `power: On | Off`, because YAML 1.1 parsers turn `On`/`Off` into booleans.
  - Automation that writes servers should always set it, because server-side apply hands a field it stops carrying back to its default.
  - `spec.startRequest` starts a sleeping `OnDemand` server without a player joining. In any other state the token is recorded without effect, so it is never replayed later.
  - `spec.restartRequest` restarts a starting or running server, and retries a `Failed` one with its crash-loop backoff reset.
  - `spec.sleepRequest` puts an awake `OnDemand` server to sleep now, as an idle sleep would: new joins are refused, then the server saves and stops, and a join wakes it. It waits for a backup the agent is capturing. In any other state the token is recorded without effect. `status.observedSleepRequest` and the `Progressing` condition (reason `GoingToSleep`) show it.
  - A server process that exits by itself with code 0 (an in-game `/stop`) is not a crash: `Always` restarts and `OnDemand` goes to sleep.
- **Sleep and wake trust the gateway, never the agent.** The gateway publishes counters, not timestamps, and the operator times their changes with its own clock.
  - *Sleep:* while an `OnDemand` server starts or runs, the operator asks the gateway for activity reports at a third of `idleTimeout`.
    - `reportSequence` proves the gateway is reporting.
    - `activeSequence` moves while counted connections are open, and once more when the last closes. A counted connection is a Java login that sent its Encryption Response and stayed open 60 seconds, or a Bedrock relay session that lasted 60 seconds.
    - The server sleeps when `activeSequence` has not changed for `idleTimeout`, but only while `reportSequence` keeps moving.
    - The last value seen is persisted (`status.activity`) at most every 15 minutes, so an operator restart only ever delays a sleep.
  - *Stop:* the operator first persists the wake baseline (`status.wake`). Then it drains the route with wake-on-join enabled and waits until the gateway reports `Programmed` at that route generation, bounded by `stopGracePeriod`.
    - A player who joined in the last moments loses the connection and wakes the server by rejoining. Aborting the sleep instead would let anyone keep a server awake by timing joins.
  - *Wake:* join attempts that get the unavailable response increment the route's `status.wakeRequests`. For Bedrock that includes the status request a client sends for its server list, since Bedrock clients can't be held: a player who only looks at the server list wakes the server. Because the baseline was persisted first, every such join puts the counter ahead of `status.wake`. The operator scales up before moving the baseline.
  - *Waiting instead of rejoining:* while a server starts or sleeps, its route sets `unavailable.holdTimeout`. The gateway then keeps a joining 1.20.5+ client on a loading screen and transfers it to the server once the server runs. The server authenticates the player as usual. Older clients get the disconnect message and rejoin.
  - *Limits:*
    - Anyone who knows a hostname can wake its server; with Bedrock, a client refreshing its server list does.
    - The counters are a connection heuristic: an AFK client or plugin code can keep a server awake. `status.usage` (`starts`, `runningSeconds`) reports how much servers actually ran.
    - `OnDemand` needs gateway exposure. With Service exposure the server runs `Always`, and `spec.runStrategy` is reported as held back with reason `SleepRequiresGateway`.
- **When changes take effect**
  - `runStrategy`, `idleTimeout`, `hostnames`, `access`, `backups`, `stoppedMessage`, volume growth, and the Services and NetworkPolicy openings of `ports` apply live.
  - Changing `spec.bedrock` or the address Geyser advertises can restart the Pod. Pending content changes can delay the restart so that the server and its authentication settings update together.
  - Withdrawing EULA acceptance stops a running server (`Accepted=False`, reason `EULANotAccepted`).
  - Everything else waits for the next start and shows up as `UpdatePending`. Change `spec.restartRequest` to apply it now.
- **The operator only holds back what can't work.** Admission validates each field on its own. What depends on actual state is checked by the operator, which keeps what runs and reports the field in `Accepted=False` and `status.unappliedFields`, with the effective value:
  - software the world in the volume cannot take (`IncompatibleSoftware`, `DowngradeRejected`)
  - versions missing from the catalog or deprecated
  - shrinking a volume
  - unknown time zones and unparseable schedules
  - `OnDemand` without a gateway

  Before the first start these keep the server `Pending`. A server whose EULA is not accepted stays `Pending` with `EULANotAccepted`. Limits on what may be requested (sizes, counts, allowed software) are not part of the API; use admission policies, `ResourceQuota`, or the tool that writes servers.
- **Software changes keep the world intact.**
  - Images come from the catalog by digest, together with the world `dataVersion`. A removed entry keeps working for servers already on it.
  - `software.type` can move from Vanilla to another Java runtime, or between Paper, Purpur, Leaf and Folia (Folia only loads plugins that declare Folia support). A Fabric, Quilt, Forge or NeoForge world keeps its loader.
  - Software, `addons`, `modpack` and `bedrockPacks` move together. An incompatible software change also holds back the proposed content.
  - Fabric, Quilt, Forge and NeoForge have a default `loaderVersion`. With [`spec.javaRuntimes`](../docs/reference.md#flexible-java-catalogs) the pack can select its exact loader. `spec.software.loaderVersion` is an explicit constraint. `spec.software.build` selects a Paper-family build. An unbundled Purpur selection also needs `spec.software.buildSHA256`.
  - `status.checkedRuntime` records the verification result. `status.runtime` describes the last applied runtime, including the actual loader and installation digest when applicable.
  - Bedrock and Pumpkin have separate world formats. Their catalog entries set `dataVersion: 0`. Each can reopen only its own worlds. A reset to a new world allows any software.
  - Multiple game and loader versions can share an image digest. The operator also passes the selected type, version and loader to the Pod, where the agent verifies the installation. The [chart guide](../docs/helm.md#native-servers) covers native ports, placement and backups.
  - A restore checks `spec.software` against the restored world, as if it were already in place. To roll back an upgrade, set the old version (it's held back while the upgraded world is in place), then restore a backup from before the upgrade.
  - When configured, `beforeUpdate` protects changes to the software, game, loader, Java modpack or Bedrock packs. A same-version image rebuild alone does not trigger a backup.
- **`bootstrap` is consumed once.** It can only be set at creation, and a backup source must pin its UID.
  - It can be corrected until `status.dataInitializedTime` is set.
  - It can be removed once the data was initialized or bootstrapping failed (`DataInitialized=False`, reason `BootstrapFailed`).
- **Mods and modpacks.** Fabric, Quilt, Forge and NeoForge take `Mod` addons in `mods/`. Plugins require Paper, Purpur, Leaf or Folia. Select a Modrinth `.mrpack` with `spec.modpack.url`, `checksum` and optional `exclude` patterns. The game and loader family must match the server. Restricted catalogs additionally require the exact bundled loader. Check [how content upgrades work](../docs/reference.md#content-upgrades) and the [runtime guide](https://github.com/qumine/server/blob/main/docs/reference.md#the-modpack).
- **Self-contained Java server ZIPs.** Set `spec.modpack.format: ServerZip`, an exact `spec.software.loaderVersion`, and the archive checksum. Use an HTTPS `url` or a single `file` from the class's read-only import claim. See [server ZIP examples](../docs/reference.md#server-zip-imports).
- **Bedrock world packs.** Set `spec.bedrockPacks` to an ordered list of up to 16 HTTPS archives, each with `url` and `checksum`. The runtime validates resource and behavior manifests and their dependencies. Use `spec.software.type: Bedrock`. The separate `spec.bedrock` field configures Geyser on Java. See [pack limits and activation](https://github.com/qumine/server/blob/main/docs/bedrock.md#add-resource-and-behavior-packs).
- **Failed starts say why.** `Ready=False` carries the runtime's reason: `AddonDownloadFailed`, `AddonChecksumMismatch`, `AddonConflict`, `AddonIncompatible`, `ModpackDownloadFailed`, `ModpackChecksumMismatch`, `ModpackInvalid`, `ModpackIncompatible`, `ModpackConflict`, `ConfigFailed` (a file of `spec.configs` can't be set; the message names it), `InvalidConfig`, `PrepareFailed`, `BootstrapFailed` or `CrashLooping`. `AgentAPIFailed` can end a start or a server that has run for days: the agent's API stopped, so it stopped the server it could no longer manage. `status.lastTermination.message` holds the details (display only).
- **Plugin settings and Bedrock access.** Use `spec.addons` to install plugins. Changes to container ports and plugin configuration apply at the next start (`UpdatePending`).
  - **`spec.ports`** (at most 8): named TCP or UDP ports, 1024–65535, that the server's software listens on beside the game port. Names are lower-case DNS labels of at most 15 characters without `--`. Refused: 25565 and 8080 (the game and agent ports), 19132 while `bedrock` is set, duplicate names and (protocol, port) pairs, and the operator's port names `minecraft`, `agent`, `bedrock` and `bedrock-rtc`.
    - *Published:* with gateway exposure the class's `exposure.ports` publishes them on a `<server>-ports` Service: `LoadBalancer` (the default) with annotations such as MetalLB's `metallb.io/allow-shared-ip`, so every server's ports share the gateway's address, or `NodePort`. With Service exposure they go on the server's own Service. With gateway exposure but no `exposure.ports`, or without exposure, only the server's namespace reaches them. The public port is the port's own number wherever the exposure can keep it: a NodePort Service uses it as the node port when it lies in 30000–32767 and is free, and otherwise gets one from the cluster.
    - `status.ports` lists each published port's address (empty for a NodePort: any node's) and public port. `PortsExposed`, set only while `spec.ports` is not empty, is True (`Exposed`) or False with `NotExposed`, `AddressPending` or `NodePortChanged` (the cluster gave another node port, which software that advertises its own port gets wrong).
    - *HTTP ports:* a TCP port with `appProtocol: http` (a web map, say) is never published. The operator's proxy forwards `GET` and `HEAD` to it while the server runs (`get minecraftservers/http`, at `/v1/namespaces/{ns}/servers/{name}/http/{port}/{path}`, the port by number or name), passing only caching, range and encoding headers: never the user's token or cookies, and no `Set-Cookie` back. Redirects pass only as paths on the port, and bodies are capped at 64 MiB (details in `operator/README.md`). The NetworkPolicy opens such a port to the server's namespace and the operator.
    - *While the server runs:* its container ports change at the next start, but the Services, the NetworkPolicy and the HTTP route follow `spec.ports` at once. An added port is published at once and answers once the software listens on it, usually after the next start; a removed port is closed at once, although the software listens until the next start.
    - Traffic on these ports neither wakes a sleeping server nor counts as activity.
  - **`spec.configs`**: keys the runtime sets in `.properties`, YAML (`.yml`, `.yaml`) or HOCON (`.conf`, top-level keys only) files under `plugins/` or `config/` at every start, after addons are installed, creating a missing file. Other keys, their order and comments are kept; a YAML file is re-indented.
    - *Values* are literals, typed strictly so that Bukkit's YAML 1.1, YAML 1.2 and HOCON read the same thing. In YAML and HOCON a plain integer or decimal (`24454`, `-1`, `0.75`) is a number, `true` or `false` exactly is a boolean, and anything else is a string: `yes`, `on`, `True`, `007`, `+1` and `1e3` stay strings, quoted where YAML 1.1 would read them otherwise. Properties files get the value as written.
    - *Refused at admission:* paths with `.`, `..` or hidden segments, over 128 characters, or with an extension other than the format's, and files the runtime manages (`config/paper-global.yml`). *Refused by the runtime*, which fails the start with `ConfigFailed` naming the file: those paths again, a symbolic link on the path, a file over 4 MiB, a file the runtime installed (an addon, a file of the modpack's index), and a file that doesn't parse.
    - At most 8 files, 16 keys and 1024 characters of values in all, a limit set by the object size budget below.
  - **`spec.bedrock`** starts [Geyser Standalone](../docs/reference.md#bedrock-players-on-java) alongside a compatible Java server and opens TCP and UDP port 19132. Players need a Java account unless the server uses Floodgate. For a [dedicated Bedrock world](../docs/reference.md#native-bedrock), choose `spec.software.type: Bedrock` and omit `spec.bedrock`.
    - *Through the gateway:* the class's `exposure.gateway.bedrockSectionName` names a `gateway.qumine.io/Bedrock` listener on the same Gateway. The server's route then gets a second parent reference and `bedrockPort: 19132`, and Bedrock players join with the server's hostnames on that listener's port. Bedrock clients from 26.60 join over NetherNet: an HTTP request for the server's status (`GET /v1/join`), one with a WebRTC offer (`POST /v1/join/{id}`), then WebRTC over UDP. The gateway routes the signaling by its `Host` header, rewrites the ICE candidates of the offer and the answer so that client and server only see the gateway, and relays the UDP media, matched to the join by the answer's ICE username fragment. Login and game data stay encrypted end to end. The gateway needs `--bedrock-advertise-addresses`, the IPs clients reach it at (its LoadBalancer IPs); without them Bedrock listeners are not accepted (`UnsupportedAddress`). `--bedrock-max-sessions` (10000) bounds the sessions one replica relays, and one client IP gets 8. Bedrock listeners use HTTP for signaling and do not accept `tls`.
    - *One gateway replica:* each replica keeps its own Bedrock sessions, so a join's `POST` and its UDP media must reach the same replica. The gateway Service's `sessionAffinity: ClientIP` doesn't ensure that: kube-proxy keeps the affinity per Service port, so a player's TCP and UDP can land on different replicas, and the join fails. Until replicas share their sessions, serve Bedrock from a single gateway replica (the shipped Deployment runs 2), or one replica per node behind L2 load balancing (MetalLB L2 with `externalTrafficPolicy: Local`), where all of a client's packets reach one node. See `gateway/README.md`.
    - *Sleep and wake:* Bedrock clients can't be held. A status request wakes a sleeping `OnDemand` server and gets the unavailable MOTD; a join gets 503 with the disconnect message until the server runs. A relay session counts as activity once it lasted 60 seconds.
    - *Through a LoadBalancer Service:* the server's Service publishes 19132 over TCP and UDP, and Geyser advertises the load balancer's IP address, which a server that does not run yet waits for. A NodePort Service (TCP and UDP would get different node ports, which Bedrock clients can't use) and no exposure don't publish it.
    - `status.bedrockAddresses` (also reflected in `addresses` for a dedicated server) and `BedrockPublished`, set for a dedicated Bedrock server or while `spec.bedrock` is set: True (`Published`), or False with `NoBedrockListener`, `NoHostnames`, `UnsupportedExposure` or `NoAddress`. `Routable` reports only the Java listener.
- **Hostname collisions.** When two routes claim a hostname, the gateway keeps it for the oldest route and lists it in the newer route's `conflictedHostnames`. Deciding who may use a hostname is up to whoever writes servers.
- **Status can be lost without harm.** After a cluster restore that drops status, the operator recovers decision state from objects it owns, never from the volume plugin code can write:
  - `dataInitializedTime` and `world` are mirrored on the PVC
  - a missing wake baseline becomes the route's current counter
  - restart, start and sleep state live on the StatefulSet

  `status.usage` restarts from zero.
- **Operations pin identities.**
  - Backups and restores pin the server UID. When `spec.serverUID` is omitted, the operator pins it when it first sees the operation; tools should set it to close that window.
  - A backup source pins the backup UID.
  - Operators (permission level up to 4) are keyed by player UUID.
  - The PVC carries no owner reference; the operator deletes it after the final backup is verified.
- **Backup storage is owned by the cluster admin and movable.** A `MinecraftBackupLocation` holds the bucket, prefix and credentials (or the snapshot class); classes pick one with `backups.locationName`. Each backup records only the location name, its key and checksum.
  - Editing a location applies to every backup in it, which is how storage is migrated.
  - Credentials and the catalog's pull secret are Secrets in the operator's namespace, referenced by name only.
  - Pre-signed URLs point at the location's endpoint, so server Pods must reach it. With `egress: Internet` that means a public address, or one opened with the operator's `--egress-allow-cidrs`.
- **Backups are trustworthy where it matters.**
  - Only the operator and its Jobs hold bucket credentials. Server Pods and the operator's Jobs in server namespaces get pre-signed uploads for one staging object, capped at the server's volume size.
  - A verification Job computes the checksum, and the object is copied server-side to a final key no URL ever covers. A `Completed` backup can never be rewritten, and restores check the checksum again.
  - Keys follow `<prefix>/<namespace>/<server UID>/<backup UID>`. The operator only deletes an object whose key ends in the backup's own namespace, server UID and UID.
  - Backups and restores of one server run one at a time, in creation order. Stopped and sleeping servers are backed up from their volume without being woken.
  - Folia, Bedrock and Pumpkin require a stopped volume. Backups wait for the server to stop or sleep. A restart gives the volume back to the new game Pod immediately.
  - Backups that guard a destructive step (`BeforeUpdate`, `BeforeRestore`, `Final`) are captured from the stopped volume; `status.capturedBy` says which path produced a backup.
  - Retention: `spec.backups.keep` for scheduled backups, the class's `automaticBackupRetention` and `finalBackupRetention`, and `spec.retainUntil`. The operator publishes `status.expirationTime`, which `retainUntil` can shorten but never extend.
  - Only the operator may create backups with a trigger other than Manual. A `ValidatingAdmissionPolicy` in the operator's installation (`config/policy`) enforces this; it names the operator's service account. Grant `/status` subresources only to the operator.
  - *Deleting a namespace:* delete its servers first, so their final backups are taken. Archives of backups that disappear with a namespace are tagged with their expiry and removed by the location's sweep.
- **No configuration injection, no oversized objects.**
  - `server.properties` entries and JVM system properties are validated lists, and values cannot contain control characters.
  - Reserved keys include typed fields, listeners (ports, RCON, query, JMX, management server), the world location, `online-mode` (always true), `prevent-proxy-connections` (always false) and `accepts-transfers`.
  - There are no free-form JVM arguments.
  - URLs use only RFC 3986 characters, and every string and list a server's writer controls has a maximum (only cluster administrators write the unbounded class maps such as annotations and node selectors). A test builds the worst case from characters stored as 6-byte JSON escapes: with one server-side apply manager and the largest status the operator writes, it measures below 1.35 MB, well within etcd's 1.5 MiB request limit. That is a measured budget for the test's object, not a guarantee: annotations, labels and more field managers add to it. Above etcd's limit the API server would drop `managedFields`, and appliers would lose their field ownership.
  - `spec.properties` holds at most 64 entries, HTTPS URLs (addon URLs, a location's endpoint) at most 768 characters, and durations and quantities at most 32.
  - Write servers with server-side apply: client-side `kubectl apply` keeps a full copy of the object in an annotation, which a maximal object does not fit into.
- **Downloads happen in the server's own Pod.** Addons, modpacks and archives are fetched inside the server's network sandbox, never by the operator.

## Validation

There is no admission webhook. All rules are OpenAPI schema or CEL rules on the CRDs, plus one `ValidatingAdmissionPolicy` for the one rule that depends on who makes a request. The policy names the operator's service account, so it is part of the operator's kustomization (`config/policy`), which `make operator-deploy` applies after the CRDs:

```sh
kubectl apply --server-side -f charts/operator/crds/
kubectl apply --server-side -k config
```

```sh
make test                         # from the repository root, against kube-apiserver 1.36 (envtest)
make test-compat ENVTEST_K8S_VERSION=1.35.x
make test-compat ENVTEST_K8S_VERSION=1.37.x
```

The suite installs the CRDs and the policy into a real kube-apiserver. It covers:
- defaults
- the CEL rules and the security-relevant rejections
- the worst-case object size
- update and status rules
- typed read-back of timestamps
- the admission policy

Kubernetes 1.35 is the minimum supported version. CI runs the full suite on 1.36 and repeats the API and scenario tests on 1.35 and 1.37.

## API limits

- Each `MinecraftServer` manages one server. Velocity and BungeeCord networks with multiple backends are outside its scope.
- Supported software types are Vanilla, Paper, Purpur, Leaf, Folia, Fabric, Quilt, Forge, NeoForge, Bedrock and Pumpkin.
- A server can have up to 128 individual addons. A modpack uses the separate `modpack` field.
- Use a Modrinth `.mrpack` or a self-contained server ZIP. Client-only exports and installer-based packs are unsupported.
- The API does not accept free-form JVM arguments, per-server container images or offline-mode servers.
- A class can select one primary Gateway listener and one Bedrock listener (`bedrockSectionName`).
- Backup schedules use UTC.
