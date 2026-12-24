# Install QuMine Operator with Helm

Manage Minecraft servers, storage and backups. Install one operator per cluster. Gateway integration is optional and disabled in the default chart. Enable it for automatic hostname routes, idle sleep and wake-on-join.

## Install on its own

This chart requires Kubernetes 1.35 or later. For a source checkout, follow the [local installation guide](../CONTRIBUTING.md#local-images). To install a [published release](https://github.com/qumine/operator/releases/latest), use Helm 3.8 or later.

```sh
helm install manager \
  oci://ghcr.io/qumine/charts/qumine-operator \
  -n qumine-system --create-namespace --wait
```

The chart installs six qumine.io resource definitions, the controller, management proxy, roles and backup admission policy. The chart uses its `appVersion` as the `ghcr.io/qumine/operator` image tag. A standalone install needs no gateway resources.

## Upgrade precautions

Follow the [upgrade and rollback guide](upgrades.md) to apply CRDs and update the controller in order. The updated MinecraftServer CRD leaves the heap percentage unset for [adaptive Java heap sizing](software.md#java-heap-sizing).

Helm retains CRDs on uninstall. [Retire worlds and resolve finalizers](uninstall.md) before removing the release.

## Game Pod metrics

Set `serverMetricsNamespace` to the collector namespace to enable private TCP 9090 on managed game Pods. The default is empty. Upgrade every selected game image to a version supporting `qumine-agent run --metrics-bind-address` before enabling this setting. The Pod template changes, and the name `metrics` and port 9090 are reserved while enabled.

The game Service omits this port. The generated ingress rule requires a collector Pod labelled `qumine.io/scrape=true` in the selected namespace. Use a network plugin that enforces NetworkPolicy. Discover the named `metrics` port and scrape `/metrics`. This option is separate from the controller's own metrics and the authenticated stats proxy.

## Runtime downloads

A [QuMine Server catalog](https://server.qumine.io/docs/images/#catalog) can point many game versions at the same image digest. The controller passes the game and loader selection to the Pod. The agent checks the cache on the world volume against the release digest on each boot. The first boot or a restore needs access to the pinned sources. For private images, see [registry access](#registry-access).

### Runtime mirrors

Install the [Server mirror chart](https://server.qumine.io/docs/mirror/) in a private namespace. Set the operator values as needed.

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

To share a cache across managed servers, set `--set-string downloadProxy=https://cache.example.net/minecraft` on the operator release. It sets `QUMINE_DOWNLOAD_PROXY` on the game Pods. Leave it empty for direct downloads. Changes follow the server's normal update policy. The cache must serve [verified public game artifacts](https://server.qumine.io/docs/helm/#download-proxy). World files and player authentication use separate connections. Keep credentials out of this value.

Check network policy before using a private cache. The default egress policy excludes private ranges. Allow only the necessary destination through an additional NetworkPolicy or the operator's `--egress-allow-cidrs` option. The latter applies to all managed servers.

## Choose how servers connect

Follow the [catalog setup](quickstart.md#2-choose-the-server-images) to download the digest-pinned catalog named `default`. You can also [build a custom catalog](https://server.qumine.io/docs/images/#catalog).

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

Omit exposure for namespace-only access. Use Always or Stopped with these classes. OnDemand without Gateway exposure runs as Always and reports `Accepted=False` with reason `SleepRequiresGateway`.

Server features have their own guides: [Bedrock](bedrock.md), [server packs](software.md#server-zip-imports) and [voice](voice.md).

## Pair with QuMine Gateway

Follow [Publish a world and wake it on join](gateway.md) to install the Gateway API prerequisites, restrict route attachment, enable integration and verify a managed hostname. The operator writes routes and observes activity. Gateway handles player traffic.

- Without the route CRD at startup, the operator keeps managing direct and private servers. Servers requesting gateway exposure report GatewayUnavailable. After installing the missing CRD, restart the operator deployment to discover it.
- If the gateway stops reporting, automatic idle sleep pauses. Game connections through that gateway require a serving proxy. Direct Services still work.
- If the operator stops, ready backends remain routable. Provisioning and wake requests wait for reconciliation.
- Before disabling integration, migrate gateway classes to direct or private exposure while the operator still manages their routes. Confirm the routes have been removed. Disabling the integration revokes route access and leaves existing routes unmanaged.

## Choosing a release

Helm selects the newest stable chart when you omit `--version`. The chart names the image built for that release, so a Pod restart keeps the same version. To repeat an installation, pass the recorded chart version with `--version`. Review the changelog before upgrading an existing installation.

For a disposable test, you can set `--set image.tag=latest --set image.pullPolicy=Always`. Kubernetes checks this tag at container startup. A change in the registry alone does not restart existing Pods.

## Registry access

The OCI chart selects the operator image from the same release. Public packages need no login. For private packages, [sign Helm in to ghcr.io](https://helm.sh/docs/topics/registries/) and ensure your cluster can pull the image separately. A Helm login applies to your workstation only.

To use an existing pull Secret in the release namespace, add `--set 'imagePullSecrets[0].name=ghcr-pull'` to the install command. For custom images, set `image.repository` and `image.tag`. See [all values](../charts/operator/values.yaml).

The chart's pull Secret applies to the controller Pods. For private runtime images, set `spec.imagePullSecretRef.name` on the catalog. Use a dedicated read-only pull Secret in the operator namespace. The operator copies this Secret to each server namespace that uses the catalog. Verification Jobs also need pull access to the operator image in the operator namespace.
