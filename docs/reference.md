# QuMine Operator reference

[Quickstart](quickstart.md) · [Helm guide](helm.md) · [Kubernetes API](../api/README.md)

QuMine Operator creates and manages the Kubernetes resources for each `MinecraftServer`. Its proxy provides access to the console, logs, stats, files, HTTP services and backup downloads.

Choose a `MinecraftServerClass` by name or use the cluster default. The class selects the runtime catalog and determines how players reach the server. The Helm chart runs without QuMine Gateway by default. The binary and Kustomize installation detect `MinecraftRoute` at startup unless you set `--gateway-integration=false`.

## Configuration

- [Helm values and defaults](https://operator.qumine.io/docs/values/) · [Controller flags](flags.md) · [Kubernetes manifests](manifests.md)
- [Runtime selection and pack upgrades](software.md) · [Java heap sizing](software.md#java-heap-sizing) · [Bedrock and cross-play](bedrock.md)
- [Controllers and storage](controllers.md) · [Management proxy](proxy.md) · [Backup storage](backups.md)
- [Server lifecycle](lifecycle.md) · [Live stats](stats.md) · [Troubleshooting](troubleshooting.md)

## Requirements

- Kubernetes 1.35 or later.
- The gateway integration needs QuMine Gateway, including the GatewayClass, Gateway and MinecraftRoute CRDs. Standalone classes need none of them.
- For gateway exposure, label the gateway Pods with `gateway.networking.k8s.io/gateway-name`. Service exposure needs a load balancer implementation (cloud, MetalLB, k3s ServiceLB) or node ports.
- Cluster DNS Pods matching `--dns-pod-labels`, and a CNI that enforces NetworkPolicies (otherwise they are ignored).
- For object-store backups: an S3-compatible store (AWS S3, MinIO, RustFS, Garage, …) with pre-signed URLs, multipart uploads (and listing a key's uploads), server-side copy with `x-amz-copy-source-if-match`, and object tagging, reachable from server Pods. A store on a private network needs `--egress-allow-cidrs`.

## Limits and residual risks

- **Single-cluster state in memory**: activity and usage ticking are in memory between persists, so an operator restart can delay a sleep by up to 15 minutes and lose up to 15 minutes of `runningSeconds`.
- **Files Pod scheduling**: a files Pod and a starting server would share a ReadWriteOnce volume. The operator deletes the files Pod and scales up only once it is gone (a join waits meanwhile), a capture of the stopped volume waits until it is gone, and the proxy answers 409 while the server starts or stops, while a restore or a backup Job uses the volume, and while the server is deleted, also when that began (or the server was replaced under its name) while the files Pod started.
- **VolumeSnapshot backups** are tested end to end only with csi-driver-host-path on a single node (`hack/e2e-csi.sh`, see the [CSI guide](csi-test.md)); envtest has no CSI snapshotter.
- **Final backups that fail** block the server's deletion (data safety first), and so does another backup under the final backup's name (only a completed `Final` backup with the server's UID counts; the conflict is reported as a `FinalBackupConflict` event on the server), and so does a class that cannot be resolved while the server has an initialized volume: whether it would back up is unknown, so the volume is kept and a `FinalBackupBlocked` event says so (unless the namespace terminates, which deletes the volume anyway). Set `spec.backups.finalBackup: false` to delete it anyway.
- **Service exposure on single-node load balancers.** k3s ServiceLB (also OrbStack's) binds each LoadBalancer's port on the node, so only one Service can hold 25565 there: a second server's load balancer (or one next to the gateway's) stays pending. Use the gateway, `type: NodePort`, or a load balancer that assigns an address per Service (MetalLB, a cloud).

## Topic index

- <a id="controllers"></a>[Controllers](controllers.md#controllers)
- <a id="controller-identity"></a>[Controller identity](controllers.md#controller-identity)
- <a id="objects-of-a-server"></a>[Objects of a server](controllers.md#objects-of-a-server)
- <a id="runtime-selection"></a>[Runtime selection](software.md#runtime-selection)
- <a id="flexible-java-catalogs"></a>[Flexible Java catalogs](software.md#flexible-java-catalogs)
- <a id="server-zip-imports"></a>[Server ZIP imports](software.md#server-zip-imports)
- <a id="content-upgrades"></a>[Content upgrades](software.md#content-upgrades)
- <a id="bedrock-players-on-java"></a>[Bedrock players on Java](bedrock.md#bedrock-players-on-java)
- <a id="native-bedrock"></a>[Native Bedrock](bedrock.md#native-bedrock)
- <a id="contracts-implemented"></a>[Contracts implemented](controllers.md#contracts-implemented)
- <a id="controller-configuration"></a>[Controller configuration](flags.md)
