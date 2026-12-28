# Publish a world and wake it on join

Finish the [quickstart](quickstart.md) and install jq first. `survival` stays private, and this guide creates `public-world` beside it in `default`. It uses a public load balancer, which can cost money, and DNS you control. Restrict who can create or change routes. Anyone who knows the hostname can start the server, because Minecraft checks the allowlist only after startup.

## Install Gateway and enable integration

Check the context and the upstream Gateway API v1 definitions. If they are missing, follow the [Gateway prerequisites](https://gateway.qumine.io/docs/#1-install-the-gateway). Your network plugin must enforce NetworkPolicy. If you already run a QuMine Gateway, reuse its listener, namespace policy and address.

```sh
kubectl config current-context
kubectl get crd gatewayclasses.gateway.networking.k8s.io gateways.gateway.networking.k8s.io
```

For a fresh install, save this as `edge.yaml`. It lets only `default` attach routes. On a shared cluster, choose a dedicated namespace and substitute it throughout.

```yaml
gateway:
  allowedNamespaces:
    from: Selector
    selector:
      matchLabels:
        kubernetes.io/metadata.name: default
```

```sh
helm install edge oci://ghcr.io/qumine/charts/qumine-gateway \
  -n qumine-system -f edge.yaml --set service.type=LoadBalancer --wait
kubectl -n qumine-system describe gateway minecraft
kubectl -n qumine-system get service edge-gateway
kubectl get crd minecraftroutes.gateway.qumine.io
```

Check the `java` listener and its port. Point your hostname at the external IP (A or AAAA) or load balancer hostname (CNAME) and allow TCP 25565. Then enable integration on the quickstart release at its installed chart version. To change the version too, follow [coordinated upgrades](upgrades.md) first.

```sh
chart_version=$(helm list -n qumine-system --filter '^manager$' -o json | jq -er '.[0].chart | ltrimstr("qumine-operator-")')
helm upgrade manager oci://ghcr.io/qumine/charts/qumine-operator \
  --version "${chart_version:?Check the manager release}" -n qumine-system \
  --reuse-values --set gateway.enabled=true --wait
```

This lets the operator write routes. If the MinecraftRoute CRD was missing when the operator started, restart its deployment after installing the CRD.

## Create a routed class and world

[Set up and verify the `worlds` backup location](backups.md) first. Confirm that the `default` catalog includes Paper 26.3. The manifest accepts the [Minecraft EULA](https://aka.ms/MinecraftEULA), so create the server only if you agree. Replace `play.example.org` with your DNS name. Without backups, omit **both** `backups` sections. Deleting the server can then erase the world without a final copy.

Save as `public.yaml` and check that the names are free. The operator creates and maintains `MinecraftRoute/public-world`, so don't apply one yourself.

```yaml
apiVersion: qumine.io/v1alpha1
kind: MinecraftServerClass
metadata: {name: shared}
spec:
  catalogName: default
  backups: {locationName: worlds}
  exposure:
    gateway:
      parentRef: {namespace: qumine-system, name: minecraft, sectionName: java}
---
apiVersion: qumine.io/v1alpha1
kind: MinecraftServer
metadata: {namespace: default, name: public-world}
spec:
  className: shared
  eula: {accepted: true}
  software: {type: Paper, version: "26.3"}
  runStrategy: OnDemand
  idleTimeout: 10m
  hostnames: [play.example.org]
  backups: {schedule: "@daily", keep: 7, requireBeforeUpdate: true}
```

```sh
kubectl create -f public.yaml
kubectl wait --for=condition=Ready minecraftserverclass/shared --timeout=2m
kubectl -n default wait --for=condition=Routable minecraftserver/public-world --timeout=5m
kubectl -n default describe minecraftserver public-world
kubectl -n default get minecraftroute public-world -o yaml
```

## Test routing, sleep and wake

1. Check `Accepted`, `Ready` and `Routable` on the server. The route's parent should be `minecraft/java`. On the route, check that `Accepted`, `ResolvedRefs` and `Programmed` are current for its generation and that no hostname conflicts. Check that the Service has endpoints. If another port fails, see [publication by listener](bedrock.md#publication-conditions). Then join by your DNS name with a matching Java client.
2. Disconnect and watch `kubectl -n default get minecraftserver public-world -w`. After ten idle minutes with fresh activity reports, expect `Sleeping` and no game Pod. You can also [request sleep](lifecycle.md#control-a-world). The route stays. A server without hostnames cannot wake on join, so it does not idle-sleep.
3. Join again. A Java server-list ping alone does not wake it. Watch `status.wakeRequests` on the route, then Provisioning, Starting and Running on the server.

Gateway can hold a Java join until the server is ready, for the class startup timeout but at most five minutes. This works for [supported protocol profiles](https://gateway.qumine.io/docs/hold/#who-is-held) within [Gateway limits](https://gateway.qumine.io/docs/hold/#limits). Java players have to reconnect after startup if their client is unsupported, Gateway is at capacity or the hold expires. Bedrock players have to retry unless the [optional join wait](bedrock.md#connecting-through-gateway) lasts long enough. A Stopped server needs an explicit start.

If `Accepted=False` reports `SleepRequiresGateway`, the class has private or Service exposure and the server [runs as Always](lifecycle.md#control-a-world). For `GatewayUnavailable`, check the integration and CRDs.

## Customize lifecycle messages

These settings need Operator v0.3.0 or later with its CRDs. Set `spec.messages` on a MinecraftServerClass for shared text or on a MinecraftServer for one world. A world overrides the class field by field, and missing fields use built-in text. This example sets the restore and maintenance messages on either resource.

```yaml
spec:
  messages:
    restoring:
      motd: "Restoring survival"
      disconnectMessage: "Try again after the restore finishes."
    stopped:
      motd: "Scheduled maintenance"
      disconnectMessage: "Back at 18:00 UTC."
```

| Message | When Gateway uses it for an unavailable backend |
| --- | --- |
| `provisioning` | Waiting for the Pod or its first server container |
| `starting` | The game is loading or retrying |
| `updating` | Checking an update, taking its backup or rolling out the replacement |
| `restoring` | A restore holds the world |
| `stopped` | The owner stopped the server for maintenance |
| `sleeping` | An OnDemand world is draining for sleep or asleep |
| `failed` | Startup failed, for example during a crash loop or an image pull failure |

A stopped, restoring or failed route asks Gateway to release held joins. Anyone who can reach the hostname can read this text, so keep private details out. The server conditions have the diagnostics.

The older `spec.stoppedMessage` on a world still replaces the class's entire stopped message. The world's `spec.messages.stopped` fields apply last. None of these settings change the running game's MOTD.

## Customize the server list

`spec.serverList` sets what Gateway shows while the game is unavailable. It needs Operator v0.3.0 or later with its CRDs, and Gateway v0.3.1 or later with its MinecraftRoute CRD.

This example sets defaults on a MinecraftServerClass with Java and Bedrock listeners. Choose a Bedrock version and protocol that match your server.

```yaml
spec:
  serverList:
    javaMaxPlayers: 20
    bedrockVersion: "26.60"
    bedrockProtocol: 944
```

To show 40 slots for one world, add this to its MinecraftServer. It still inherits the class's Bedrock hints and any class icon.

```yaml
spec:
  serverList:
    javaMaxPlayers: 40
```

- Modern Java clients see the configured capacity while the game is unavailable. Zero overrides an inherited capacity. The game's own player limit is unchanged.
- Set `javaIcon` on either resource to a 64×64 PNG encoded as a `data:image/png;base64,` URI of at most 24,598 characters including the prefix. Gateway omits invalid images.
- Set `bedrockVersion` and `bedrockProtocol` together. Each Gateway replica uses the hints until it receives status from the Bedrock backend.

Remove a world's setting to inherit the class again. Before you downgrade the route CRD, remove the settings from both resources. Private and direct Service worlds ignore them.
