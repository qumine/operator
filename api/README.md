# QuMine API

Use these resources with `kubectl`, GitOps, a UI or your own tooling. The operator owns the qumine.io kinds. The gateway and runtime own their [contracts](contracts.md).

| Group | Kind | Scope | Purpose |
|---|---|---|---|
| `qumine.io` | [MinecraftServer](https://operator.qumine.io/docs/minecraftserver/) | Namespaced | One server with its own persistent world: software, size, settings, addons, modpack, backups |
| `qumine.io` | [MinecraftServerClass](https://operator.qumine.io/docs/minecraftserverclass/) | Cluster | Infrastructure profile: runtime catalog, how players reach servers (gateway or Service), placement, backup location, operational defaults |
| `qumine.io` | [MinecraftRuntimeCatalog](https://operator.qumine.io/docs/minecraftruntimecatalog/) | Cluster | Software type + version → digest-pinned runtime image (with its mod loader version for Fabric, Quilt, Forge and NeoForge), plus an optional pull secret |
| `qumine.io` | [MinecraftBackupLocation](https://operator.qumine.io/docs/minecraftbackuplocation/) | Cluster | Where backups are stored: an S3-compatible bucket, or CSI snapshots |
| `qumine.io` | [MinecraftBackup](https://operator.qumine.io/docs/minecraftbackup/) | Namespaced | A consistent backup that outlives its server |
| `qumine.io` | [MinecraftRestore](https://operator.qumine.io/docs/minecraftrestore/) | Namespaced | Replaces a server's data from a backup, an archive or a new world |
| `gateway.qumine.io` | `MinecraftRoute` | Namespaced | Hostname route attached to a Gateway API `Gateway`; written by the operator |

Each kind links to its generated field reference. The [runtime configuration](https://server.qumine.io/docs/runtime/) and [agent API](https://server.qumine.io/docs/api/) are part of QuMine Server.

## A server

Install the operator and [create the catalog and private class](../docs/quickstart.md#2-choose-the-server-images) first. The catalog must offer the requested version, and the cluster needs a suitable StorageClass. Set `accepted: true` only if you accept the [Minecraft EULA](https://aka.ms/MinecraftEULA).

```yaml
apiVersion: qumine.io/v1alpha1
kind: MinecraftServer
metadata: {name: survival, namespace: default}
spec:
  className: local
  eula: {accepted: true}
  software: {type: Paper, version: "26.3"}
```

Omit `className` only with exactly one [cluster default](../docs/classes.md). Defaults include Always, 15m idle timeout, 10Gi storage, 2Gi memory, 1 CPU and 2Gi ephemeral storage. The Java heap [adapts to the container memory limit](../docs/software.md#java-heap-sizing) unless you set a percentage. Older runtime images use 75%.

**Stopping preserves data. Deleting this server can delete its PVC without a final backup**, because the quickstart's `local` class has no backup storage. [Retire worlds safely](../docs/uninstall.md).

The [Gateway guide](../docs/gateway.md#create-a-routed-class-and-world) has a complete public OnDemand example. Private and Service classes run OnDemand as Always, even on first start, and report `Accepted=False` with `SleepRequiresGateway`.

## Reading server status

Use the Ready condition to tell when Minecraft accepts players. The [lifecycle guide](../docs/lifecycle.md) explains `status.phase` and VolumeHeld.

## Who writes what

| Component | Reads | Writes |
|---|---|---|
| You (kubectl, GitOps, a UI) | `MinecraftServer`, `MinecraftBackup`, `MinecraftRestore` status | their spec |
| Cluster admin | | classes, catalogs, backup locations |
| Operator | servers, classes, catalogs, backup locations, Gateways, route status, agent status (polled) | StatefulSet (0/1 replicas), PVC, ConfigMaps, Secrets, Services, NetworkPolicies, operation Leases, files Pod, VolumeSnapshots, `MinecraftRoute` spec, Jobs for backups, restores, verification and content checks, its own `MinecraftBackup` and `MinecraftRestore` objects, all `qumine.io` status. See [objects of a server](../docs/controllers.md#objects-of-a-server) |
| Gateway | `MinecraftRoute`, `Gateway`, `Service`, `EndpointSlice` | route status (`parents` with per-parent `conflictedHostnames`, `wakeRequests`, `activity`) |
| Agent (in the server Pod) | its mounted config | nothing in Kubernetes; the Pod has no service account token |

## Exposure and ports

A class exposes its servers in one of two ways:

- **`exposure.gateway`:** every server's hostnames go on a QuMine gateway, so all servers share one address. `OnDemand` sleep and wake and the PROXY protocol require it.
  - The Gateway uses GatewayClass `controllerName: gateway.qumine.io/minecraft` and listeners of `protocol: gateway.qumine.io/Minecraft`, plus one of `gateway.qumine.io/Bedrock` for Bedrock players. Select that listener with `bedrockSectionName`, or with `bedrockParentRef` when it is on a separate Gateway. See [Bedrock routing](../docs/bedrock.md#connecting-through-gateway).
  - Gateway data-plane Pods carry `gateway.networking.k8s.io/gateway-name: <Gateway name>`, which the operator's NetworkPolicy relies on.
  - To limit which namespaces may attach routes, use the listener's `allowedRoutes`.
- **`exposure.service`** gives each world its own Service. Load balancers sharing a game port need separate addresses. NodePort allocates a public Java port.

Without exposure, use the namespace network or a port forward. `Routable` is then `False` with `NotExposed`.

| Feature | Backend | Public connection |
| --- | --- | --- |
| Java including Pumpkin | TCP 25565 | Java listener or Service port |
| Native Bedrock | TCP and UDP 19132 | Bedrock listener or dual-protocol LoadBalancer |
| Geyser alongside Java, or Pumpkin with `spec.bedrock` | TCP and UDP 19132 plus Java TCP 25565 | Separate Bedrock and Java listeners or LoadBalancer |
| [Shared voice](../docs/voice.md) | Plugin on loopback UDP 24454, private bridge TCP and UDP 24455 | Gateway UDP 24454 by default |

`Routable` follows the Java listener for Java and Pumpkin worlds, and `BedrockPublished` their separate Bedrock listener. Native Bedrock uses only the Bedrock listener for both. See [publication conditions](../docs/bedrock.md#publication-conditions). Run one Bedrock Gateway replica.

## Management proxy

The [authenticated proxy](../docs/proxy.md) serves the console, logs, stats, files, HTTP ports and backup downloads. It checks each named object, namespace, subresource and verb. The built-in `view`, `edit` and `admin` roles inherit some of these permissions, so [review effective access](../docs/proxy.md#effective-access).

<a id="contracts"></a>

## Validation

Kubernetes 1.35+ enforces the CRDs' OpenAPI and CEL checks. A ValidatingAdmissionPolicy reserves non-Manual backup triggers for the operator, so install the [complete release](../docs/manifests.md) including its ServiceAccount and policy. Grant status writes only to the operator. Admission does not check whether the catalog offers a version or the world is compatible, so read `Accepted` and `status.unappliedFields` after each change.

## API limits

- Each `MinecraftServer` manages one server. Velocity and BungeeCord networks are outside its scope.
- Supported software types are Vanilla, Paper, Purpur, Leaf, Folia, Fabric, Quilt, Forge, NeoForge, Bedrock and Pumpkin.
- A server can have up to 128 individual addons. A modpack uses the separate `modpack` field.
- Packs are a Modrinth `.mrpack` or a self-contained server ZIP. Client-only exports and installer-based packs are unsupported.
- The API does not accept free-form JVM arguments, per-server container images or offline-mode servers.
- A class can select one primary Gateway listener, one Bedrock listener and one voice listener.
