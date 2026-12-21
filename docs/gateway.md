# Publish a world and wake it on join

Start after the [quickstart](quickstart.md) with jq installed. Keep `survival` private and create `public-world` separately. This example uses the `default` namespace, a public load balancer and DNS you control. Check costs and restrict route writers. Anyone who knows the hostname can trigger startup before Minecraft checks the allowlist.

## Install Gateway and enable integration

Check the context and the upstream Gateway API v1 definitions. If missing, follow [Gateway prerequisites](https://gateway.qumine.io/docs/#1-install-the-gateway). Use a CNI that enforces NetworkPolicy. For an existing Gateway reuse its listener, namespace policy and address.

```sh
kubectl config current-context
kubectl get crd gatewayclasses.gateway.networking.k8s.io gateways.gateway.networking.k8s.io
```

For a fresh install, limit route attachment to `default`. On a shared cluster choose a dedicated namespace instead and substitute it throughout. Save as `edge.yaml`.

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

Verify the `java` listener and port. Point your hostname at the external IP (A or AAAA) or load balancer hostname (CNAME) and allow TCP 25565. Enable integration on the quickstart release at its installed chart version. For a version change follow [coordinated upgrades](upgrades.md) first.

```sh
chart_version=$(helm list -n qumine-system --filter '^manager$' -o json | jq -er '.[0].chart | ltrimstr("qumine-operator-")')
helm upgrade manager oci://ghcr.io/qumine/charts/qumine-operator \
  --version "${chart_version:?Check the manager release}" -n qumine-system \
  --reuse-values --set gateway.enabled=true --wait
```

This grants route access and enables discovery. If the CRD was missing at startup, restart the Operator deployment after installing it. [Standalone operation](helm.md#pair-with-qumine-gateway) needs none of these grants.

## Create a routed class and world

[Configure and verify `worlds`](backups.md) first. Confirm the `default` catalog includes Paper 26.3 and review the [EULA](https://aka.ms/MinecraftEULA). Only create the server if you accept it. Replace `play.example.org` with your DNS name. For a setup without backups omit **both** `backups` sections and remember deletion can erase the world without a final copy.

Save as `public.yaml`. Use unused names. The operator creates and maintains `MinecraftRoute/public-world`. Do not apply a manual route.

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

1. Check `Accepted`, `Ready` and `Routable` on the server. Match the route parent to `minecraft/java`. Check `Accepted`, `ResolvedRefs` and `Programmed` against the route generation, hostname conflicts and the Service endpoints. If another port fails, check [publication by listener](bedrock.md#publication-conditions) for the Java or Bedrock result. Join via your DNS name with a matching Java client.
2. Disconnect and watch `kubectl -n default get minecraftserver public-world -w`. After ten idle minutes with fresh activity reports, expect `Sleeping` and no game Pod. Alternatively [request sleep](lifecycle.md#control-a-world). The route stays present. Without hostnames a Gateway-backed server cannot wake on join and does not idle-sleep.
3. Join again. Java list pings alone do not wake it. Watch `status.wakeRequests` on the route, then Provisioning, Starting and Running on the server. The operator records the wake baseline before draining and acknowledges a wake after applying the run state. Stale reports pause idle sleep.

During startup or sleep the managed Java hold uses the class startup timeout capped at five minutes. Only [supported protocol profiles](https://gateway.qumine.io/docs/hold/#who-is-held) within [Gateway limits](https://gateway.qumine.io/docs/hold/#limits) can wait and transfer. Unsupported clients, exhausted capacity or a timeout mean reconnecting after startup. Bedrock players retry by default and may still need to reconnect if the [optional join wait](bedrock.md#connecting-through-gateway) expires. A Stopped server needs an explicit start.

If `Accepted=False` reports `SleepRequiresGateway`, the class has private or Service exposure and the effective strategy is Always. Check [lifecycle status](lifecycle.md#control-a-world). For `GatewayUnavailable` check integration and CRDs.

## Customize lifecycle messages

Update the Operator CRDs and controller before using the new fields. Set `spec.messages` on a MinecraftServerClass for shared text or on a MinecraftServer for one world. Each nonempty world field overrides the corresponding class field. Missing fields use built-in text. For example, to change the list entry and retry instructions during a restore, add this to either resource.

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

A stopped, restoring or failed route asks Gateway to release held joins. A running retry can accept holds again. Operator keeps Pod errors and logs out of player messages. Treat all configured text as public. Check the server conditions for diagnostics. A world without a route, including a new backup import before initial provisioning, has no Gateway response.

The legacy world `spec.stoppedMessage` still replaces the entire class stopped message. World `spec.messages.stopped` fields apply last. These settings leave the live game's MOTD, server list hints and standalone operation unchanged.

## Customize the server list

Upgrade Gateway and its MinecraftRoute CRD to v0.3.1 and update the Operator CRDs and controller before setting `spec.serverList`. Existing worlds can leave it unset.

For example, add these defaults to a MinecraftServerClass with Java and Bedrock listeners. Choose a Bedrock pair that matches your backend.

```yaml
spec:
  serverList:
    javaMaxPlayers: 20
    bedrockVersion: "26.60"
    bedrockProtocol: 944
```

To show 40 slots for one world, add the following to its MinecraftServer. It inherits the class's Bedrock hints and any class icon.

```yaml
spec:
  serverList:
    javaMaxPlayers: 40
```

- Modern Java clients see the configured capacity while the game is unavailable. Zero overrides an inherited capacity. This leaves the game's player limit unchanged.
- Set `javaIcon` on either resource to a 64×64 PNG encoded as a `data:image/png;base64,` URI of at most 24,598 characters including the prefix. Gateway omits invalid images.
- Set `bedrockVersion` and `bedrockProtocol` together. Each Gateway replica uses the hints until it receives status from the Bedrock backend.

Remove a world override to inherit the class setting again. Remove the settings on both resources before downgrading the route CRD. Private and direct Service worlds ignore these fields.
