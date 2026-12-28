# QuMine API

Kubernetes API for running Minecraft Java Edition and dedicated Bedrock servers. The operator owns the qumine.io resources. The gateway and runtime own their respective [contracts](contracts.md). Use it with `kubectl`, GitOps, a UI or your own tooling.

| Group | Kind | Scope | Purpose |
|---|---|---|---|
| `qumine.io` | [MinecraftServer](https://operator.qumine.io/docs/minecraftserver/) | Namespaced | One server with its own persistent world: software, size, settings, addons, modpack, backups |
| `qumine.io` | [MinecraftServerClass](https://operator.qumine.io/docs/minecraftserverclass/) | Cluster | Infrastructure profile: runtime catalog, how players reach servers (gateway or Service), placement, backup location, operational defaults |
| `qumine.io` | [MinecraftRuntimeCatalog](https://operator.qumine.io/docs/minecraftruntimecatalog/) | Cluster | Software type + version → digest-pinned runtime image (with its mod loader version for Fabric, Quilt, Forge and NeoForge), plus an optional pull secret |
| `qumine.io` | [MinecraftBackupLocation](https://operator.qumine.io/docs/minecraftbackuplocation/) | Cluster | Where backups are stored: an S3-compatible bucket, or CSI snapshots |
| `qumine.io` | [MinecraftBackup](https://operator.qumine.io/docs/minecraftbackup/) | Namespaced | A consistent backup that outlives its server |
| `qumine.io` | [MinecraftRestore](https://operator.qumine.io/docs/minecraftrestore/) | Namespaced | Replaces a server's data from a backup, an archive or a new world |
| `gateway.qumine.io` | `MinecraftRoute` | Namespaced | Hostname route attached to a Gateway API `Gateway`; written by the operator |

Open a kind above for the generated field reference. See also the [runtime configuration](https://server.qumine.io/docs/runtime/) and [agent API](https://server.qumine.io/docs/api/).

## A server

Install the operator and [create the catalog and private class](../docs/quickstart.md#2-choose-the-server-images) first. Confirm the catalog offers the requested version and the cluster has suitable storage. Only set `accepted: true` after accepting the [Minecraft EULA](https://aka.ms/MinecraftEULA).

```yaml
apiVersion: qumine.io/v1alpha1
kind: MinecraftServer
metadata: {name: survival, namespace: default}
spec:
  className: local
  eula: {accepted: true}
  software: {type: Paper, version: "26.3"}
```

A server needs a resolvable class. Omit `className` only with exactly one [cluster default](../docs/classes.md) annotated `qumine.io/is-default-class: "true"`. Defaults include Always, 15m idle timeout, 10Gi storage, 2Gi memory, 1 CPU and 2Gi ephemeral storage. The Java heap [adapts to the container memory limit](../docs/software.md#java-heap-sizing) unless you set a percentage. Older runtime images use 75%.

**Stopping preserves data. Deleting this server can delete its PVC without a final backup.** The original `local` class has no storage for backups. For an initialized world with class storage and final capture enabled, deletion normally waits for success. Namespace deletion can bypass capture. [Retire worlds before uninstalling](../docs/uninstall.md).

For a [complete public example](../docs/gateway.md#create-a-routed-class-and-world), install Gateway, enable integration, provide a listener and DNS, configure the backup location and create the shared class and OnDemand server together. Private and Service classes fall back to Always for OnDemand, even on first start. Expect `Accepted=False` with `SleepRequiresGateway` and `status.unappliedFields` naming `spec.runStrategy`.

## Reading server status

The [lifecycle guide](../docs/lifecycle.md) describes `status.phase`, including Provisioning before the server container starts, and the VolumeHeld condition. Use Ready to determine when Minecraft accepts players. A wake can be in progress with zero replicas while the file manager releases the volume.

## Who writes what

| Component | Reads | Writes |
|---|---|---|
| You (kubectl, GitOps, a UI) | `MinecraftServer`, `MinecraftBackup`, `MinecraftRestore` status | their spec |
| Cluster admin | | classes, catalogs, backup locations |
| Operator | servers, classes, catalogs, backup locations, Gateways, route status, agent status (polled) | StatefulSet (0/1 replicas), PVC, ConfigMaps, Secrets, Services, NetworkPolicies, operation Leases, files Pod, VolumeSnapshots, `MinecraftRoute` spec, Jobs for backups, restores, verification and content checks, its own `MinecraftBackup` and `MinecraftRestore` objects, all `qumine.io` status. See [objects of a server](../docs/controllers.md#objects-of-a-server) |
| Gateway | `MinecraftRoute`, `Gateway`, `Service`, `EndpointSlice` | route status (`parents` with per-parent `conflictedHostnames`, `wakeRequests`, `activity`) |
| Agent (in the server Pod) | its mounted config | nothing in Kubernetes; the Pod has no service account token |

The gateway does not import `qumine.io`; the operator is the only component that knows both groups.

## Exposure and ports

A class exposes its servers in one of two ways:

- **`exposure.gateway`:** every server's hostnames go on a QuMine gateway, so all servers share one address. This is required for `OnDemand` sleep and wake and for the PROXY protocol.
  - The Gateway uses GatewayClass `controllerName: gateway.qumine.io/minecraft` and listeners of `protocol: gateway.qumine.io/Minecraft`, plus one of `gateway.qumine.io/Bedrock` for Bedrock players. Select that listener with `bedrockSectionName`, or with `bedrockParentRef` when it is on a separate Gateway. See [Bedrock routing](../docs/bedrock.md#connecting-through-gateway).
  - Gateway data-plane Pods carry `gateway.networking.k8s.io/gateway-name: <Gateway name>`, which the operator's NetworkPolicy relies on.
  - To limit which namespaces may attach routes, use the listener's `allowedRoutes`.
- **`exposure.service`** gives each world its own Service. Load balancers sharing a game port need separate addresses. NodePort allocates a public Java port. Without exposure use the namespace network or a port forward. Expect `Routable=False` with `NotExposed`.

| Feature | Backend | Public connection |
| --- | --- | --- |
| Java including Pumpkin | TCP 25565 | Java listener or Service port |
| Native Bedrock | TCP and UDP 19132 | Bedrock listener or dual-protocol LoadBalancer |
| Geyser alongside Java, or Pumpkin with `spec.bedrock` | TCP and UDP 19132 plus Java TCP 25565 | Separate Bedrock and Java listeners or LoadBalancer |
| [Shared voice](../docs/voice.md) | Plugin on loopback UDP 24454, private bridge TCP and UDP 24455 | Gateway UDP 24454 by default |

`Routable` follows Java for Java worlds including Geyser and Pumpkin. `BedrockPublished` tracks their separate Bedrock parent. Native Bedrock uses only the Bedrock parent for both and requires current-generation Accepted, ResolvedRefs and Programmed, the QuMine controller and a known port. See [publication conditions](../docs/bedrock.md#publication-conditions). Deliver Bedrock TCP and UDP to one Gateway replica. Java startup holds depend on [supported profiles and capacity](https://gateway.qumine.io/docs/hold/#who-is-held). Reconnect after startup if a hold is unavailable or expires.

## Management proxy

The [authenticated proxy](../docs/proxy.md) checks each named object, namespace, subresource and verb. `qumine-view` aggregates into `view` and grants `get` on `minecraftservers/stats` and `minecraftservers/http`. Stats can expose roster names, tick performance, installation and voice diagnostics beyond `kubectl top`. Review forwarded application content too. `edit` and `admin` also inherit console, file, log and backup download permissions.

## Contracts

- [Control run strategy, requests and volume holds](../docs/lifecycle.md). Use current conditions for decisions and the phase for display.
- [Update rules and ports](../docs/updates.md) explain immediate changes and deferred restarts.
- [Import once at creation](../docs/import.md) or [restore into a new volume](../docs/restore.md). Backups and restores pin identities and serialize per server. Successful replacement normally deletes the old claim.
- [Backup retention](../docs/schedules.md) and [location ownership](../docs/backups.md) control deletion. Reserve a unique bucket or prefix per installation.
- [Controller responsibilities](../docs/controllers.md) describe managed objects and ownership.

## Validation

Kubernetes 1.35+ enforces CRD OpenAPI and CEL checks. A ValidatingAdmissionPolicy reserves non-Manual backup triggers for the operator. Install the [complete release](../docs/manifests.md) including its ServiceAccount and policy. Grant status writes only to the operator. Admission does not check live catalog availability or world compatibility. Inspect `Accepted` and `status.unappliedFields` after each change.

## API limits

- Each `MinecraftServer` manages one server. Velocity and BungeeCord networks with multiple backends are outside its scope.
- Supported software types are Vanilla, Paper, Purpur, Leaf, Folia, Fabric, Quilt, Forge, NeoForge, Bedrock and Pumpkin.
- A server can have up to 128 individual addons. A modpack uses the separate `modpack` field.
- Use a Modrinth `.mrpack` or a self-contained server ZIP. Client-only exports and installer-based packs are unsupported.
- The API does not accept free-form JVM arguments, per-server container images or offline-mode servers.
- A class can select one primary Gateway listener, one Bedrock listener (`bedrockSectionName`, or `bedrockParentRef` on a separate Gateway) and one voice listener (`voiceSectionName`, default `voice`).
- Backup schedules use UTC.
