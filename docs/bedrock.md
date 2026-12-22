# Bedrock and Java cross-play

## Bedrock players on Java

Set `spec.bedrock: {}` on a compatible Java server to run Geyser Standalone in the same Pod. Use an updated Java 21+ QuMine runtime image with the `geyser` command. The translator connects to Java at `127.0.0.1:25565`. Without Floodgate it uses online authentication. Each Bedrock player needs a Java account. Vanilla 26.3 works in this mode with the bundled Geyser pin.

The managed plugin `geysermc-floodgate` or mod `mr-bwrnnfkb` switches authentication to Floodgate. Access lists accept Floodgate names with a leading dot, which counts toward the 16-character limit. Only the world's Floodgate directory is mounted read-only alongside the sidecar's own scratch volume. Keep the key private to the world. The sidecar requests 100m CPU and 512 MiB of memory. It downloads the runtime image's verified Standalone build, or a matching pair of `spec.bedrock.geyserURL` and `geyserChecksum` pins. Remove manually installed Geyser plugins and mods. The old managed Modrinth Geyser addon is retired through the regular content update.

## Check Geyser

```sh
kubectl -n default get minecraftserver survival -o jsonpath='{.status.conditions[?(@.type=="BedrockReady")]}'
```

`BedrockReady=True` means Geyser answers Bedrock clients in the running Pod. The operator checks about once a minute. It does not test sign-in, UDP or gameplay. `BedrockPublished` describes the address separately.

If Geyser fails, Java players can still join and `BedrockReady` turns `False` with reason `GeyserUnavailable`. Read the cause with `kubectl -n default logs survival-0 -c geyser`. Server runtime v0.3.2 and newer restart Geyser inside its container. With older versions, a Geyser that exits still makes the whole Pod unready.

## Native Bedrock

Use `spec.software.type: Bedrock` with a dedicated world. Leave `spec.bedrock` unset. For routing by hostname, [select a Bedrock listener](#connecting-through-gateway) on the class and give the server hostnames. The Operator attaches only that listener, serves TCP and UDP 19132, and waits for current Gateway programming before publishing addresses. On-demand worlds can sleep and wake on a join. By default, Bedrock players retry after a cold start. Even with an optional join wait, players may need to retry if startup takes longer. A direct LoadBalancer must support TCP and UDP on 19132. The operator waits for a public address, then supplies its first IP through `QUMINE_BEDROCK_PUBLIC_IP`. With a hostname-only provider set the `server-public-ip` property to a reachable IP. Private backends do not need an external address. `BedrockPublished` describes configured exposure. Follow the [public connection test](https://server.qumine.io/docs/bedrock/#check-a-player-connection) before advertising a provider.

```yaml
# MinecraftServer.spec
software:
  type: Bedrock
  version: "1.26.71.1"
bedrockPacks:
  - url: https://packs.example.org/survival.mcaddon
    checksum: "sha256:<64 lowercase hex digits>"
```

Back up Bedrock offline. Include the activation files in the world and the agent's archived pack bytes under `.qumine`. For Geyser on a Java server use `spec.bedrock` instead.

## Connecting through Gateway

For [Gateway routing](https://gateway.qumine.io/docs/bedrock/), set `spec.exposure.gateway.bedrockSectionName` to use a listener on the Java Gateway. To scale Java separately, use `bedrockParentRef` instead. Update the MinecraftServerClass CRD and Operator before using the new field. Both listeners must allow routes from the world’s namespace.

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

Use one shared GatewayClass for both releases. Set `gateway.javaEnabled=false` on the Bedrock-only Gateway Helm release and run one replica. Java can scale independently.

Cross-play uses one MinecraftRoute with one shared hostname list. To share a name, the public address must send Java TCP to the Java Gateway and Bedrock TCP and UDP to the Bedrock Gateway. With separate public addresses, include both names in the route, point each DNS name at its own address and tell players which name to use. The Operator checks listener status and ports independently. It cannot verify DNS or load balancer forwarding.

For OnDemand cross-play across two Gateways, check `status.activity.gatewayReports` on the MinecraftRoute. Each Gateway’s sequence must advance within two reporting intervals before automatic idle sleep can start. Missing, stale or reset reports keep the world running. This includes older Gateways that publish only a route-wide sequence. After route replacement or a parent change, the Operator waits for fresh progress again. Multiple listeners on one Gateway share the route-wide sequence. A recent positive player count still blocks idle sleep. Explicit sleep remains available.

For native Bedrock and cross-play, set these optional fields alongside the listener under `MinecraftServerClass.spec.exposure.gateway` after upgrading Gateway and its MinecraftRoute CRD to v0.4.0.

- `bedrockWakePolicy` accepts `Disabled`, `OnJoin` or `OnDiscovery`. Omit it to inherit Gateway policy. The class can restrict the Gateway policy. Wakes also require the route to allow wake-on-join.
- `bedrockJoinWaitTimeout` requests a wait longer than zero and at most 30 seconds (for example `8s`), subject to the Gateway administrator’s Helm setting `bedrock.joinWaitTimeout`. This cap defaults to `0s`, which disables waiting. Set both the cap and the class timeout to positive durations to enable waiting. Omit the class timeout for an immediate unavailable response. The wait remains configured during startup even after wake requests turn off. Stopping, restoring or startup failure releases waiting joins.

Check `BedrockPublished` before sharing the address. By default a join can wake an eligible sleeping server. A server-list refresh wakes it only with `OnDiscovery`. If the first join returns 503, try again after startup.

### Translator network settings
  - The sidecar gets Geyser's network settings as environment overrides: `GEYSER_BEDROCK_PORT=19132`, `GEYSER_BEDROCK_SIGNALING_MODE=builtin` (never Mojang's NXS service, which registers with an outside service) and `GEYSER_BEDROCK_SIGNALING_STUN_DISCOVERY=false`. Behind a gateway, Geyser trusts the forwarded client address (`GEYSER_ADVANCED_BEDROCK_SIGNALING_TRUSTED_PROXIES=0.0.0.0/0,::/0`, `GEYSER_ADVANCED_BEDROCK_PREFER_SIGNALING_PROXY_ADDRESS=true`), safe only because the NetworkPolicy admits 19132 from the gateway's Pods alone, and the gateway rewrites the advertised candidates. Behind a LoadBalancer Service, Geyser advertises the load balancer's first IP address (`GEYSER_BEDROCK_SIGNALING_ADVERTISE_ADDRESSES`); a server that does not run yet waits for it.
  - Changing the translator environment updates the Pod template. A pending content change can delay this until the corresponding backend and authentication configuration can roll together.

## Publication conditions

**Run one [Bedrock Gateway replica](https://gateway.qumine.io/docs/bedrock/#replicas).** Deliver TCP signaling and UDP media on the same address and port to that replica. The chart uses Recreate for Bedrock, so upgrades interrupt sessions. Service affinity cannot guarantee cross-protocol delivery. Java-only deployments can scale separately.

Check `kubectl -n default get minecraftserver public-world -o yaml` and the corresponding `minecraftroute`. Compare each parent’s conditions and `observedGeneration` with the route’s `metadata.generation`.

| Gateway backend | Routable | BedrockPublished |
| --- | --- | --- |
| Java alone | Java parent accepted and references resolved, no hostname conflicts | Absent |
| Java with Geyser | Same Java test, independent of Bedrock and voice | Matching Bedrock parent with at least one usable hostname |
| Native Bedrock | Only the Bedrock parent, no hostname conflicts | Same parent, at least one usable hostname |

For each listener, the Operator needs a known port and the matching QuMine Gateway parent. Check for current `Accepted=True`, `Programmed=True` and `ResolvedRefs=True`. Conflicting names are excluded from `status.addresses` and `status.bedrockAddresses`. Verify a real join after `Ready=True`.

`ResolvedRefs` covers all ports. When it is current and false, Gateway v0.2 can still confirm that a particular port resolves. Look for `Ready` or `NoReadyEndpoints` on the matching parent’s current `JavaBackendAvailable` or `BedrockBackendAvailable` condition. For example, a broken voice port can leave both game addresses available even with no ready endpoints. A sleeping world keeps its addresses when `ResolvedRefs=True`. Gateway reports `Drained` before checking ports, so a drained route needs `ResolvedRefs=True`, as do older Gateways.

Private and NodePort exposure do not publish Bedrock. LoadBalancer publication needs a usable address. Geyser requires an IP. For hostname-only native deployments set `server-public-ip`. Check `NoAddress`, `NoBedrockListener`, `NoHostnames` and `HostnameConflict` before sharing DNS.
