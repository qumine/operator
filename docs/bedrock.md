# Bedrock and Java cross-play

## Bedrock players on Java

Set `spec.bedrock: {}` on a compatible Java server to run Geyser Standalone in the same Pod. Use an updated Java 21+ QuMine runtime image with the `geyser` command. The translator connects to Java at `127.0.0.1:25565`. Without Floodgate it uses online authentication. Each Bedrock player needs a Java account. Vanilla 26.3 works in this mode with the bundled Geyser pin.

The managed plugin `geysermc-floodgate` or mod `mr-bwrnnfkb` switches authentication to Floodgate. Access lists accept Floodgate names with a leading dot, which counts toward the 16-character limit. Only the world's Floodgate directory is mounted read-only alongside the sidecar's own scratch volume. Keep the key private to the world. The sidecar requests 100m CPU and 512 MiB of memory. It downloads the runtime image's verified Standalone build, or a matching pair of `spec.bedrock.geyserURL` and `geyserChecksum` pins. Remove manually installed Geyser plugins and mods. The old managed Modrinth Geyser addon is retired through the regular content update.

## Native Bedrock

Use `spec.software.type: Bedrock` with a dedicated world. Leave `spec.bedrock` unset. For routing by hostname, set the class's `spec.exposure.gateway.bedrockSectionName` to the Bedrock listener name and give the server hostnames. The Operator attaches only that listener, serves TCP and UDP 19132, and waits for current Gateway programming before publishing addresses. On-demand worlds can sleep and wake on a join. Bedrock clients must retry after a cold start. A direct LoadBalancer must support TCP and UDP on 19132. The operator waits for a public address, then supplies its first IP through `QUMINE_BEDROCK_PUBLIC_IP`. With a hostname-only provider set the `server-public-ip` property to a reachable IP. Private backends do not need an external address. `BedrockPublished` describes configured exposure. Follow the [public two-player test](https://github.com/qumine/server/blob/main/docs/bedrock-testing.md#public-acceptance-test) before advertising a provider.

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

For [Gateway routing](https://gateway.qumine.io/docs/bedrock/), configure a Bedrock listener on the same Gateway as your server class. Check `BedrockPublished` before sharing the address. By default a join can wake an eligible sleeping server. A server-list refresh wakes it only with `OnDiscovery`. If the first join returns 503, try again after startup.

### Translator network settings
  - The sidecar gets Geyser's network settings as environment overrides: `GEYSER_BEDROCK_PORT=19132`, `GEYSER_BEDROCK_SIGNALING_MODE=builtin` (never Mojang's NXS service, which registers with an outside service) and `GEYSER_BEDROCK_SIGNALING_STUN_DISCOVERY=false`. Behind a gateway, Geyser trusts the forwarded client address (`GEYSER_ADVANCED_BEDROCK_SIGNALING_TRUSTED_PROXIES=0.0.0.0/0,::/0`, `GEYSER_ADVANCED_BEDROCK_PREFER_SIGNALING_PROXY_ADDRESS=true`), safe only because the NetworkPolicy admits 19132 from the gateway's Pods alone, and the gateway rewrites the advertised candidates. Behind a LoadBalancer Service, Geyser advertises the load balancer's first IP address (`GEYSER_BEDROCK_SIGNALING_ADVERTISE_ADDRESSES`); a server that does not run yet waits for it.
  - Changing the translator environment updates the Pod template. A pending content change can delay this until the corresponding backend and authentication configuration can roll together.
  - `BedrockPublished` (for native Bedrock or while `spec.bedrock` is set) and `status.bedrockAddresses`: with gateway exposure True once the Bedrock listener accepted the route and resolved its backend, with each of the route's hostnames not lost to a conflict and the listener's port; with a LoadBalancer Service True with each load balancer address and 19132. False with `NoBedrockListener` (the class has no `bedrockSectionName`, or the listener has not accepted the route; its message is passed on), `NoHostnames`, `UnsupportedExposure` (a NodePort Service gives TCP and UDP different node ports; no exposure at all) or `NoAddress` (no load balancer address yet, or only a hostname, which Geyser can't advertise).
  - `Routable` follows the Java parent for Java runtimes and the Bedrock parent for native Bedrock.
