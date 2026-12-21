# Install QuMine Operator with Helm

Manage Minecraft servers, storage and backups. Install one operator per cluster. Gateway integration is optional and disabled in the default chart. Enable it for automatic hostname routes, idle sleep and wake-on-join.

## Install on its own

This chart requires Kubernetes 1.35 or later. For a source checkout, follow the [local installation guide](../CONTRIBUTING.md#local-images). To install a [published release](https://github.com/qumine/operator/releases), use Helm 3.8 or later.

```sh
helm install manager \
  oci://ghcr.io/qumine/charts/qumine-operator \
  -n qumine-system --create-namespace --wait
```

The chart installs six qumine.io resource definitions, the controller, management proxy, roles and backup admission policy. The chart uses its `appVersion` as the `ghcr.io/qumine/operator` image tag. A standalone install needs no gateway resources.

## Upgrade precautions

Before upgrading, update the CRDs using the command below. Helm retains CRDs on uninstall. Back up worlds before retiring a deployment.

```sh
helm show crds oci://ghcr.io/qumine/charts/qumine-operator |
  kubectl apply --server-side -f -
```

The [stats proxy](stats.md) can expose player names alongside TPS and MSPT. Review `minecraftservers/stats` grants, including the aggregated view role, when upgrading.

For [terrain resets](backups.md#resetting-terrain-in-a-restored-world), upgrade the restore image, the MinecraftRestore CRD and every operator replica before enabling the option. No Gateway is required.

The `qumine-operator` ServiceAccount disables automatic token mounting. The controller Pod explicitly requests its API token. Reserve this account for the controller. If you reuse it for a custom workload, review that workload’s identity before upgrading.

Upgrading from a release without the explicit token mount restarts the controller Pods. Upgrade or roll back the complete Helm release so the Deployment and ServiceAccount stay together. A Deployment-only rollback to a template that inherits the account default can leave new Pods without API access. For staged manifest updates, see [controller identity](reference.md#controller-identity).

For an initialized world, enable backups on its class. Set `spec.backups.requireBeforeUpdate: true` on the server to block upgrades if its class has no backup location. The check Job needs network access to the configured sources and temporary disk space. Keep the original catalog digests available for [recovery](lifecycle.md#versioned-recovery). Upgrade the CRDs before the controller and its clients.

## Server packs

Upgrade the MinecraftServer, MinecraftServerClass and MinecraftRestore CRDs before selecting [ServerZip](reference.md#server-zip-imports). HTTPS imports need no extra storage. For local files the class administrator selects a dedicated read-only import claim in each server namespace.

## Game Pod metrics

Set `serverMetricsNamespace` to the collector namespace to enable private TCP 9090 on managed game Pods. The default is empty. Upgrade every selected game image to a version supporting `qumine-agent run --metrics-bind-address` before enabling this setting. The Pod template changes, and the name `metrics` and port 9090 are reserved while enabled.

The game Service omits this port. The generated ingress rule requires a collector Pod labelled `qumine.io/scrape=true` in the selected namespace. Use a network plugin that enforces NetworkPolicy. Discover the named `metrics` port and scrape `/metrics`. This option is separate from the controller's own metrics and the authenticated stats proxy.

## Runtime downloads

A [QuMine Server catalog](https://github.com/qumine/server/tree/main/catalog) can point many game versions at the same image digest. The controller passes the game and loader selection to the Pod. The agent checks the cache on the world volume against the release digest on each boot. The first boot or a restore needs access to the pinned sources. For private images, see [registry access](#registry-access).

### Runtime mirrors

Install the [Server mirror chart](https://github.com/qumine/server/tree/main/charts/mirror) in a private namespace. Set the operator values as needed.

```yaml
catalogMirrorService: game-mirror.qumine-cache
downloadProxy: ""
downloadMirrors:
  Fabric: https://artifacts.example.net/qumine
  Forge: ""
```

The first matching rule wins.

1. A per-type entry overrides both other settings, including for custom builds. An empty string selects the direct path.
2. A catalog mirror is used for bundled releases only. Give its Kubernetes Service as `name.namespace`. It must use the Server mirror chart labels and port 8090. The operator adds a scoped egress rule to restricted game Pods and Jobs. Configure the mirror ingress selector to admit the server namespaces.
3. Other downloads use the global `downloadProxy`, or direct downloads if it is empty.

The operator selects one route before the download. Mirror failures never cause an automatic retry against the publisher. Leave both mirror settings empty to keep existing behavior.

To share a cache across managed servers, set `--set-string downloadProxy=https://cache.example.net/minecraft` on the operator release. It sets `QUMINE_DOWNLOAD_PROXY` on the game Pods. Leave it empty for direct downloads. Changes follow the server's normal update policy. The cache must serve [verified public game artifacts](https://github.com/qumine/server/blob/main/docs/helm.md#download-proxy). World files and player authentication use separate connections. Keep credentials out of this value.

Check network policy before using a private cache. The default egress policy excludes private ranges. Allow only the necessary destination through an additional NetworkPolicy or the operator's `--egress-allow-cidrs` option. The latter applies to all managed servers.

### Flexible catalogs

Install the new CRDs before importing a catalog with `spec.javaRuntimes`. The [runtime selection rules](reference.md#flexible-java-catalogs) allow one shared JVM image to check multiple game versions and exact loaders. The catalog must include the requested distribution and an approved Java image. Generated catalogs include these JVM groups by default. Administrators can omit the groups to keep a closed catalog. A check Job needs the new Server image, temporary disk and access to the relevant provider endpoints.

## Native servers

For a content change, allow the runtime image to run a [preflight Job without the world volume](reference.md#content-upgrades) before the normal backup and rollout. Apply the new CRDs before using Quilt, Leaf or `spec.bedrockPacks`. The selected image must include `qumine-agent check`.

The managed Floodgate plugin enables Floodgate authentication on a Geyser listener. Configure the gateway’s separate Bedrock listener for both TCP and UDP.

Use `spec.software.type: Bedrock` for a dedicated Bedrock world on amd64. Omit `spec.bedrock`, which enables [Geyser on a Java server](reference.md#bedrock-players-on-java). Choose a class without exposure for private use or a `LoadBalancer` class that supports both TCP and UDP on port 19132. For hostname routing, select a [Bedrock listener](reference.md#native-bedrock). Native Bedrock does not support NodePort or a Java listener. To use Pumpkin, set `spec.software.type: Pumpkin` and choose a supported Java client version from the catalog. It speaks Java Edition on TCP 25565.

Use a fresh volume for each native world format. These servers have no JVM, managed Java access lists or Java addons. Use stopped-volume backups. See [the server guide](https://github.com/qumine/server/blob/main/docs/helm.md#bedrock-and-pumpkin) for native configuration and network requirements.

## Choose how servers connect

Follow the [catalog setup](quickstart.md#2-choose-the-server-images) to download the digest-pinned catalog named `default`. You can also [build a custom catalog](https://github.com/qumine/server/blob/main/docs/reference.md#catalog).

For one node port per server, save the following as `direct.yaml` and run `kubectl apply -f direct.yaml`. It designates the class as the cluster default, so check for an existing default first.

```yaml
apiVersion: qumine.io/v1alpha1
kind: MinecraftServerClass
metadata:
  name: direct
  annotations:
    qumine.io/is-default-class: "true"
spec:
  catalogName: default
  exposure:
    service:
      type: NodePort
```

Omit exposure for namespace-only access. Use Always or Stopped with these classes. OnDemand without gateway exposure runs as Always and reports SleepRequiresGateway.

## Pair with QuMine Gateway

Install QuMine Gateway and its Gateway API prerequisites first. Enable the integration on the operator release, preserving your other values.

```sh
helm upgrade manager oci://ghcr.io/qumine/charts/qumine-operator \
  -n qumine-system \
  --reuse-values --set gateway.enabled=true
```

Use a separate class for servers that should share the gateway.

```yaml
apiVersion: qumine.io/v1alpha1
kind: MinecraftServerClass
metadata:
  name: shared
spec:
  catalogName: default
  exposure:
    gateway:
      parentRef:
        namespace: qumine-system
        name: minecraft
        sectionName: java
```

Set `spec.className: shared` and supply `spec.hostnames` on each managed MinecraftServer. The operator writes the route and observes activity, acknowledgement and wake counters. The gateway handles player traffic. Neither process calls the other.

- Without the route CRD at startup, the operator keeps managing direct and private servers. Servers requesting gateway exposure report GatewayUnavailable. After installing the missing CRD, restart the operator deployment to discover it.
- If the gateway stops reporting, automatic idle sleep pauses. Game connections through that gateway require a serving proxy. Direct Services still work.
- If the operator stops, ready backends remain routable. Provisioning and wake requests wait for reconciliation.
- Before disabling integration, migrate gateway classes to direct or private exposure while the operator still manages their routes. Confirm the routes have been removed. Disabling the integration revokes route access and leaves existing routes unmanaged.

## Shared Simple Voice Chat

Upgrade both projects’ CRDs. Enable the Gateway chart’s `voiceChat.enabled` listener and configure a gateway-backed class. For a server with the compatible Simple Voice Chat plugin or mod, set `spec.voiceChat: true`. The voice listener must be named `voice`. Set the plugin to bind to `127.0.0.1:24454` and advertise the Gateway's public host and port with `voice_host`. The operator configures the probe, internal TCP/UDP 24455, network isolation, and the route parent. Do not duplicate either port in `spec.ports`. Leave this off for a dedicated public UDP port.

## Choosing a release

Helm selects the newest stable chart when you omit `--version`. The chart names the image built for that release, so a Pod restart keeps the same version. To repeat an installation, add `--version "$CHART_VERSION"` with the exact chart version. Review the changelog before upgrading an existing installation.

For a disposable test, you can set `--set image.tag=latest --set image.pullPolicy=Always`. Kubernetes checks this tag at container startup. A change in the registry alone does not restart existing Pods.

## Registry access

The OCI chart selects the operator image from the same release. Public packages need no login. For private packages, [sign Helm in to ghcr.io](https://helm.sh/docs/topics/registries/) and ensure your cluster can pull the image separately. A Helm login applies to your workstation only.

To use an existing pull Secret in the release namespace, add `--set 'imagePullSecrets[0].name=ghcr-pull'` to the install command. For custom images, set `image.repository` and `image.tag`. See [all values](../charts/operator/values.yaml).

The chart's pull Secret applies to the controller Pods. For private runtime images, set `spec.imagePullSecretRef.name` on the catalog. Use a dedicated read-only pull Secret in the operator namespace. The operator copies this Secret to each server namespace that uses the catalog. Verification Jobs also need pull access to the operator image in the operator namespace.
