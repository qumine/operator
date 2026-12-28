# QuMine Operator reference

QuMine Operator creates and manages the Kubernetes resources for each `MinecraftServer`. The server's `MinecraftServerClass`, named or the cluster default, selects the runtime catalog and how players reach the server.

The Helm chart leaves Gateway integration off by default. The binary and Kustomize installation detect `MinecraftRoute` at startup unless you set `--gateway-integration=false`.

## Resource fields

The generated pages list every field:

- [MinecraftServer](https://operator.qumine.io/docs/minecraftserver/) · [MinecraftServerClass](https://operator.qumine.io/docs/minecraftserverclass/) · [MinecraftRuntimeCatalog](https://operator.qumine.io/docs/minecraftruntimecatalog/)
- [MinecraftBackupLocation](https://operator.qumine.io/docs/minecraftbackuplocation/) · [MinecraftBackup](https://operator.qumine.io/docs/minecraftbackup/) · [MinecraftRestore](https://operator.qumine.io/docs/minecraftrestore/)

These fields have their own guides. They belong to `MinecraftServer`, except `spec.exposure.gateway` and `spec.backups.liveBackupTimeout`, which belong to `MinecraftServerClass`. `spec.messages` and `spec.serverList` work on both, and the server overrides the class field by field.

| Field | Purpose | Needs |
| --- | --- | --- |
| `spec.access` | [Operators and allowlist](access.md) on Java and Pumpkin | |
| `spec.bedrockAccess` | [Operators and allowlist](access.md#bedrock-dedicated-server) on Bedrock Dedicated Server | Server v0.8.0 |
| `spec.bedrock` | [Geyser](bedrock.md#check-geyser) or [Pumpkin's Bedrock listener](bedrock.md#pumpkin). Reports `BedrockReady`. | |
| `spec.voiceChat` | [Shared voice](voice.md). Reports `VoiceChatReady`. The class picks the listener with `spec.exposure.gateway.voiceSectionName` (default `voice`). | |
| `spec.blueMap` | [Web map](bluemap.md#add-a-map-to-vanilla) beside a Vanilla server. Reports `BlueMapReady`. | Server v0.4.0 |
| `spec.wakePolicy` | `OnRequest` [stops joins from waking the server](lifecycle.md#wake-only-by-request) | |
| `spec.worldPolicy` | `RequireExisting` [refuses to start without the saved world](lifecycle.md#require-the-saved-world) | Server v0.3.0 |
| `spec.backups.liveBackupTimeout` | [Limits live backups](backups.md#upload) | Server v0.3.0 |
| `spec.messages` | [MOTDs and disconnect text](gateway.md#customize-lifecycle-messages) while the game is unavailable | |
| `spec.serverList` | [Icon, displayed capacity and Bedrock hints](gateway.md#customize-the-server-list) while the game is unavailable | Gateway v0.3.1 |
| `spec.exposure.gateway` | [Bedrock listener, wake policy and join wait](bedrock.md#connecting-through-gateway) | Gateway v0.4.0 for the wake policy, join wait and idle sleep across two Gateways |

## Configuration

- [Kubernetes API](../api/README.md) · [Helm guide](helm.md) · [Helm values and defaults](https://operator.qumine.io/docs/values/) · [Controller flags](flags.md) · [Kubernetes manifests](manifests.md)
- <a id="flexible-java-catalogs"></a>[Runtime selection and pack upgrades](software.md) · [Java heap sizing](software.md#java-heap-sizing) · [Bedrock and cross-play](bedrock.md) · [BlueMap](bluemap.md)
- [Controllers and storage](controllers.md) · [Management proxy](proxy.md) · [Backup storage](backups.md) · [Schedules](schedules.md) · [Updates and ports](updates.md)
- [Server lifecycle](lifecycle.md) · [Live stats](stats.md) · [Troubleshooting](troubleshooting.md)

## Requirements

- Kubernetes 1.35 or later.
- The gateway integration needs QuMine Gateway, including the GatewayClass, Gateway and MinecraftRoute CRDs. Standalone classes need none of them.
- For gateway exposure, the gateway Pods need the label `gateway.networking.k8s.io/gateway-name`. Service exposure needs a load balancer implementation (cloud, MetalLB, k3s ServiceLB) or node ports.
- Cluster DNS Pods matching `--dns-pod-labels` and `--dns-port`, and a CNI that enforces NetworkPolicies (otherwise they are ignored).
- For object-store backups, an [S3-compatible store](backups.md#s3-compatible-storage) (AWS S3, MinIO, RustFS, Garage, …) with pre-signed URLs, multipart uploads (and listing a key's uploads) and server-side copy with `x-amz-copy-source-if-match`, reachable from server Pods. A store on a private network needs `--egress-allow-cidrs`.

## Limits and residual risks

- **Operator restarts.** Activity and usage are kept in memory between writes, so an operator restart can delay a sleep by up to 15 minutes and lose up to 15 minutes of `runningSeconds`.
- **File access and starts.** A files Pod and a starting server would share a ReadWriteOnce volume, so the operator removes the files Pod before it scales up or backs up the stopped volume. A join waits meanwhile. The proxy answers 409 for files while the server starts, stops or is deleted, and while a restore or backup Job uses the volume.
- **VolumeSnapshot backups** depend on your CSI driver. The project tests them only on a single node with csi-driver-host-path, so [test recovery](backups.md#csi-snapshots-instead) before you rely on them.
- **Deletion** can remove a world's PVC without a final backup when storage is absent, the final backup is disabled or the namespace terminates. With storage, failed final backups, conflicting names and unresolved classes can block cleanup. [Keep a separate copy and check the finalizers](uninstall.md).
- **Load balancers on one node.** k3s ServiceLB (also OrbStack's) binds each LoadBalancer's port on the node, so only one Service can hold 25565 there. A second server's load balancer, or one next to the gateway's, stays pending. Use the gateway, `type: NodePort`, or a load balancer that assigns an address per Service (MetalLB, a cloud).
