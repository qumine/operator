# Server updates and extra ports

## When changes take effect

You can change `runStrategy`, `idleTimeout`, `wakePolicy`, `serverList`, hostnames, access, backup policy and [lifecycle messages](gateway.md#customize-lifecycle-messages) live. Volumes grow live if the storage supports it. Shrinking is held back. Withdrawing EULA acceptance stops the game. Changing Geyser settings or its advertised address can restart the Pod.

Software and content changes go through [candidate checks](software.md#content-upgrades) and show in `UpdatePending`. A running world normally keeps its Pod template until the next start or [restart request](lifecycle.md#control-a-world). The class's update policy can roll out platform changes earlier. Keep previous manifests and backups for [versioned recovery](recovery.md).

`Accepted=False` means a blocked first start or a partially applied change. `status.unappliedFields` lists what is held back and the effective value. Incompatible software also holds back the addons and packs changed with it.

- Vanilla worlds can move to other Java runtimes.
- Paper, Purpur, Leaf and Folia can switch among each other if the content is compatible.
- Modded worlds keep their loader family.
- Bedrock and Pumpkin each need their own format.

## Ports and plugin settings

List up to eight extra TCP or UDP listeners of your [plugins or mods](addons.md) in `spec.ports`. Services, NetworkPolicies and HTTP forwarding change at once. Container ports and plugin configuration change at the next start, so a plugin cannot listen on a new port before then. Removing a port cuts off access even if the plugin still listens. Extra traffic neither wakes the world nor counts toward idle time.

| Port configuration | Where clients connect |
| --- | --- |
| TCP with `appProtocol: http` | [Management proxy](proxy.md#endpoint-reference) or the server namespace. No public Service port. See [BlueMap](bluemap.md) for an example. |
| Other ports with Service exposure | The server’s own Service |
| Other ports with Gateway and class `exposure.ports` | The `<server>-ports` LoadBalancer (default) or NodePort Service |
| Other ports without a publishing rule | Server namespace only |

Names are unique lowercase DNS labels of up to 15 characters without `--`. Protocol and port pairs are unique and in 1024–65535. 25565 and 8080 are reserved for the game and agent, and 19132 with native Bedrock or `spec.bedrock`. [Voice](voice.md) and [metrics](helm.md#game-pod-metrics) reserve ports too.

Check `PortsExposed` and `status.ports` for the result. An empty address on a NodePort means any reachable node. The operator tries the requested number when it lies in 30000–32767.

| Reason | Meaning |
| --- | --- |
| `NodePortChanged` | Kubernetes allocated another number, so the plugin may advertise the wrong port |
| `AddressPending` | The Service, its node ports or its load balancer address is not ready yet, or another Service has its name |
| `NotExposed` | The class does not publish the port |

## Plugin files

`spec.configs` sets keys in files under `plugins/` or `config/` at every start, after addon installation. The runtime creates missing files, preserves unrelated keys and comments and can re-indent YAML. It supports properties, YAML and top-level HOCON keys. In YAML and HOCON, plain decimals and integers become numbers, and lowercase `true` and `false` become booleans. Everything else stays a string. Properties values are literal.

The limits are eight files, 16 keys and 1024 value characters in total. File extensions must match the format. Paths have up to 128 characters and no hidden or traversal segments. Files the runtime manages, such as `config/paper-global.yml`, are off limits. For `ConfigFailed`, check the named file for symbolic links, a size over 4 MiB, addon or pack ownership and parsing errors.

## Configuration limits

Use the typed settings for properties the operator manages. The API rejects free-form JVM arguments and overrides of authentication, reserved listeners and world paths. Use server-side apply for large specs, so kubectl does not store a second copy in an annotation.
