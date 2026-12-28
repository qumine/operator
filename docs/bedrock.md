# Bedrock and Java cross-play

## Bedrock players on Java

Set `spec.bedrock: {}` on a Java server to run Geyser Standalone in the same Pod. You need a Java 21+ QuMine runtime image with the `geyser` command. Vanilla 26.3 works with the bundled Geyser version.

Without Floodgate, each Bedrock player needs a Java account. Install the managed plugin `geysermc-floodgate` or mod `mr-bwrnnfkb` to let them join with their Bedrock account. Access lists accept Floodgate names with a leading dot, which counts toward the 16-character limit.

The sidecar requests 100m CPU and 512 MiB of memory. Don't share the Floodgate key with other worlds. The sidecar downloads the runtime image's verified Standalone build, or your own `spec.bedrock.geyserURL` and matching `geyserChecksum`.

Remove Geyser plugins and mods you installed by hand.

## Check Geyser

```sh
kubectl -n default get minecraftserver survival -o jsonpath='{.status.conditions[?(@.type=="BedrockReady")]}'
```

`BedrockReady=True` means Geyser answers Bedrock clients in the running Pod. The operator checks about once a minute. It does not test sign-in, UDP or gameplay. `BedrockPublished` covers the address.

If Geyser fails, Java players can still join and `BedrockReady` turns `False` with reason `GeyserUnavailable`. Read the cause with `kubectl -n default logs survival-0 -c geyser`. Server runtime v0.3.2 and newer restart Geyser inside its container. With older versions, a Geyser that exits makes the whole Pod unready.

## Native Bedrock

Set `spec.software.type: Bedrock` for a server with its own Bedrock world, and leave `spec.bedrock` unset. The game uses TCP and UDP 19132. Players reach it in one of these ways:

- **Gateway hostname:** [select a Bedrock listener](#connecting-through-gateway) on the class and give the server hostnames. The operator attaches only that listener and publishes the addresses once Gateway has programmed it. OnDemand worlds sleep and wake on a join. Players may have to retry after a cold start.
- **LoadBalancer:** it must support TCP and UDP on 19132. The operator waits for a public address and passes its first IP to the game as `QUMINE_BEDROCK_PUBLIC_IP`. If your provider gives only a hostname, set the `server-public-ip` property to a reachable IP.
- **Private Service:** no external address is needed.

`BedrockPublished` describes the configured exposure, not a real connection. Run the [public connection test](https://server.qumine.io/docs/bedrock/#check-a-player-connection) before you share an address.

```yaml
# MinecraftServer.spec
software:
  type: Bedrock
  version: "1.26.71.1"
bedrockPacks:
  - url: https://packs.example.org/survival.mcaddon
    checksum: "sha256:<64 lowercase hex digits>"
```

Set operators and the allowlist in [`spec.bedrockAccess`](access.md#bedrock-dedicated-server). The operator refuses a version older than the one that last ran the world with `DowngradeRejected`. [Recover a matching backup](recovery.md) instead.

Back up Bedrock offline. Include the activation files in the world and the agent's archived pack bytes under `.qumine`.

## Pumpkin

Set `spec.bedrock: {}` on a Pumpkin server to open its own Bedrock listener at the next start. No Geyser runs, and `geyserURL` is refused. Routing, `BedrockPublished` and `BedrockReady` work as for Geyser, and one hostname serves both editions. Names of Bedrock players start with a dot. Behind a gateway, all Bedrock players share the gateway's address, so don't ban one by IP.

## Connecting through Gateway

For [Gateway routing](https://gateway.qumine.io/docs/bedrock/), set `spec.exposure.gateway.bedrockSectionName` to a listener on the Java Gateway. To scale Java separately, use `bedrockParentRef` instead, which needs Operator v0.3.0 or later with its CRDs. Both listeners must allow routes from the world's namespace.

```yaml
# MinecraftServerClass.spec
exposure:
  gateway:
    parentRef:
      namespace: java-edge
      name: minecraft
      sectionName: java
    bedrockParentRef:
      namespace: bedrock-edge
      name: mobile
      sectionName: bedrock
```

Use one GatewayClass for both releases. On the Bedrock-only Gateway Helm release, set `gateway.javaEnabled=false` and run one replica.

Cross-play uses one MinecraftRoute with one hostname list. For a name to work in both editions, its public address must send Java TCP to the Java Gateway and Bedrock TCP and UDP to the Bedrock Gateway. With separate public addresses, list both names in the route, point each at its own address and tell players which one to use. The operator checks each listener's status and port, but it cannot verify DNS or load balancer forwarding.

With two Gateways, an OnDemand world only goes to sleep on its own while both send fresh reports. Check `status.activity.gatewayReports` on the MinecraftRoute. Each Gateway's sequence must advance within two reporting intervals. Missing or stale reports keep the world running, and so do Gateways older than v0.4.0. You can still [request sleep](lifecycle.md#control-a-world).

These optional fields sit beside the listener under `MinecraftServerClass.spec.exposure.gateway`. They work for native Bedrock and cross-play once Gateway and its MinecraftRoute CRD are at v0.4.0.

- `bedrockWakePolicy` is `Disabled`, `OnJoin` or `OnDiscovery`. It can restrict the Gateway policy, and omitting it inherits that policy. Wakes also require the route to allow wake-on-join.
- `bedrockJoinWaitTimeout` lets a join wait. It takes a positive duration of up to 30 seconds, for example `8s`. The Gateway administrator caps it with the Helm setting `bedrock.joinWaitTimeout`, which defaults to `0s` and disables waiting, so set both to positive durations. Omit the class timeout for an immediate unavailable response. Stopping, restoring or a startup failure releases waiting joins.

Check `BedrockPublished` before you share the address. By default a join wakes a sleeping server, and a server-list refresh wakes it only with `OnDiscovery`. If the first join returns 503, try again after startup.

## Publication conditions

**Run one [Bedrock Gateway replica](https://gateway.qumine.io/docs/bedrock/#replicas).** TCP signaling and UDP media must reach that replica on the same address and port, and Service affinity cannot guarantee this across protocols. The chart uses Recreate for Bedrock, so upgrades interrupt sessions. Java-only deployments can have more replicas.

Check `kubectl -n default get minecraftserver public-world -o yaml` and the corresponding `minecraftroute`. Compare the `observedGeneration` of each parent's conditions with the route's `metadata.generation`.

| Gateway backend | Routable | BedrockPublished |
| --- | --- | --- |
| Java alone | Java parent accepted and references resolved, no hostname conflicts | Absent |
| Java with Geyser, or Pumpkin with `spec.bedrock` | Same Java test, independent of Bedrock and voice | Matching Bedrock parent with at least one usable hostname |
| Native Bedrock | Only the Bedrock parent, no hostname conflicts | Same parent, at least one usable hostname |

For each listener, the operator needs a known port, the matching QuMine Gateway parent and current `Accepted=True`, `Programmed=True` and `ResolvedRefs=True`. It leaves conflicting names out of `status.addresses` and `status.bedrockAddresses`. After `Ready=True`, test a real join.

`ResolvedRefs` covers all ports. When it is current and false, Gateway v0.2 or later can still confirm that one port resolves. Look for `Ready` or `NoReadyEndpoints` on the matching parent's current `JavaBackendAvailable` or `BedrockBackendAvailable` condition. A broken voice port can then leave both game addresses available. A sleeping world keeps its addresses when `ResolvedRefs=True`. Gateway reports `Drained` before it checks ports, so a drained route needs `ResolvedRefs=True`, as do older Gateways.

Private and NodePort exposure do not publish Bedrock. LoadBalancer publication needs a usable address. Geyser and Pumpkin advertise the load balancer's first IP address, so they need an IP and wait for it before they start. Behind Gateway, Geyser trusts the forwarded client address, so the cluster must enforce NetworkPolicy.

When `BedrockPublished` is false, look for `NoAddress`, `NoBedrockListener`, `NoHostnames` or `HostnameConflict`.
