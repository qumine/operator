# Install QuMine Operator with Helm

Install one operator per cluster. Gateway integration is off by default. Enable it for hostname routes, idle sleep and wake-on-join.

## Install on its own

You need Kubernetes 1.35 or later and Helm 3.8 or later. This installs the [latest stable release](https://github.com/qumine/operator/releases/latest). To install from a source checkout, follow the [local installation guide](../CONTRIBUTING.md#local-images).

```sh
helm install manager \
  oci://ghcr.io/qumine/charts/qumine-operator \
  -n qumine-system --create-namespace --wait
```

The chart installs six qumine.io resource definitions, the controller, management proxy, roles and backup admission policy.

## Upgrade precautions

Follow the [upgrade and rollback guide](upgrades.md) to apply CRDs and update the controller in order.

Helm retains CRDs on uninstall. [Retire worlds and resolve finalizers](uninstall.md) before removing the release.

## Game Pod metrics

Set `serverMetricsNamespace` to your collector's namespace to let it scrape TCP 9090 on managed game Pods. It is empty by default. Before you enable it, upgrade every selected game image to a version that supports `qumine-agent run --metrics-bind-address`. Enabling it changes the Pod template and reserves the port name `metrics` and port 9090.

The game Service omits this port. The generated ingress rule admits only Pods labelled `qumine.io/scrape=true` in that namespace, and needs a network plugin that enforces NetworkPolicy. Discover the named `metrics` port and scrape `/metrics`.

## Runtime downloads

A [QuMine Server catalog](https://server.qumine.io/docs/images/#catalog) can point many game versions at the same image digest. On each boot the agent checks the cache on the world volume against the release digest. The first boot or a restore needs access to the pinned sources. For private images, see [registry access](#registry-access).

### Download cache

Several servers can share one copy of the public game files, such as game JARs, loaders, Geyser and BlueMap.

1. Install the [QuMine Cache](https://github.com/qumine/cache/blob/main/docs/install.md) and admit the namespaces of your servers. To admit only the Pods that use it, set its `clients.podSelector` to `matchLabels: {qumine.io/downloads: cache}`.
2. Give Operator its Service, as `<release>.<namespace>`:

   ```yaml
   downloadCacheService: downloads.qumine-cache
   ```

3. Turn it on for a class. You can start with one that few servers use:

   ```yaml
   spec:
     downloads:
       cache: Prefer
   ```

The game, its sidecars and the Jobs that check a change then ask the cache first. **If it doesn't have a file, is down or slow, they download from the original site,** so an outage of the cache stops no start. **There is one exception:** a file that the cache's administrator [blocked](https://github.com/qumine/cache/blob/main/docs/requests.md#answers) isn't downloaded at all, and a server that needs it doesn't start. Keep access to those sites. With `downloadCacheService`, the NetworkPolicies of every server and its Jobs open the way to the cache's Pods, whatever its class says. The class decides who gets the address and the label `qumine.io/downloads: cache`. So admit only that label at the cache, as in step 1, and backups and restores stay out.

Running servers take the change at their next start. With `updatePolicy: Immediate` they restart for it at once. With a `maxUpdateDelay` they restart once that is over, which counts from a change of the class, not of `downloadCacheService`. To turn it off, set `cache: Disabled`. Running servers may use the cache until their next start. If a check or a backup before an update is under way when you turn it on or off, it can start again. Servers need QuMine Server 0.10.0 or newer, and older ones ignore the setting. The strict settings below win where they apply.

### Runtime mirrors

Install the [Server mirror chart](https://server.qumine.io/docs/mirror/) in a private namespace, then set the operator values you need.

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
3. Other downloads use the global `downloadProxy`, if it is set.
4. Servers of a class with `spec.downloads.cache: Prefer` ask the [download cache](#download-cache) first.
5. Everything else is downloaded directly.

The operator selects one route before the download. If a mirror or proxy fails, the server does not fall back to the publisher. Only the download cache has that fallback.

To share one cache across all servers, set `--set-string downloadProxy=https://cache.example.net/minecraft` on the operator release. Game Pods receive it as `QUMINE_DOWNLOAD_PROXY`, and changes follow the server's normal update policy. The cache must serve [verified public game artifacts](https://server.qumine.io/docs/helm/#download-proxy). Keep credentials out of this value.

The default egress policy excludes private ranges. For a private cache, allow only its address through an additional NetworkPolicy or the operator's `--egress-allow-cidrs` flag, which applies to all managed servers.

## Choose how servers connect

Install the digest-pinned catalog named `default` from the [quickstart](quickstart.md#2-choose-the-server-images), or [build a custom catalog](https://server.qumine.io/docs/images/#catalog).

For one node port per server, save the following as `direct.yaml` and run `kubectl apply -f direct.yaml`. It makes the class the cluster default, so check for an existing default first.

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

Omit `exposure` for access from the namespace only. Use Always or Stopped with both kinds of class. OnDemand needs Gateway exposure. Without it the server runs as Always and reports `Accepted=False` with reason `SleepRequiresGateway`.

## Pair with QuMine Gateway

Follow [Publish a world and wake it on join](gateway.md) for the full setup. The operator writes routes and observes activity, and Gateway handles player traffic.

- If the route CRD is missing at startup, the operator still manages direct and private servers. Servers that request gateway exposure report GatewayUnavailable. Install the CRD, then restart the operator deployment to discover it.
- If the gateway stops reporting, automatic idle sleep pauses. Players can join through that gateway only while its proxy is serving. Direct Services still work.
- If the operator stops, ready backends remain routable. Provisioning and wake requests wait for reconciliation.
- Before you disable integration, move gateway classes to direct or private exposure while the operator still manages their routes, and confirm that the routes are gone. Disabling it revokes route access and leaves existing routes unmanaged.

## Choosing a release

Without `--version`, Helm selects the newest stable chart. Each chart names the image built for that release, so a Pod restart keeps the same version. To repeat an installation, pass the recorded chart version with `--version`. Review the changelog before upgrading.

For a disposable test, you can set `--set image.tag=latest --set image.pullPolicy=Always`. Kubernetes resolves this tag when a container starts, so a new image in the registry does not restart existing Pods.

## Registry access

Public packages need no login. For private packages, [sign Helm in to ghcr.io](https://helm.sh/docs/topics/registries/). That login applies to your workstation only, so also make sure your cluster can pull the image.

To use an existing pull Secret in the release namespace, add `--set 'imagePullSecrets[0].name=ghcr-pull'` to the install command. For custom images, set `image.repository` and `image.tag`. See [all values](../charts/operator/values.yaml).

The chart's pull Secret applies to the controller Pods. For private runtime images, set `spec.imagePullSecretRef.name` on the catalog to a dedicated read-only pull Secret in the operator namespace. The operator copies it to each server namespace that uses the catalog. Verification Jobs also need pull access to the operator image in the operator namespace.
