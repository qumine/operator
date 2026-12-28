# Server updates and extra ports

## When changes take effect

Change `runStrategy`, `idleTimeout`, `wakePolicy`, `serverList`, hostnames, access, backup policy and [lifecycle messages](gateway.md#customize-lifecycle-messages) live. Volume growth requires storage support. Shrinking is held back. Withdrawing EULA acceptance stops the game. Changing Geyser settings or its advertised address can restart the Pod.

For software and content, inspect [candidate checks](software.md#content-upgrades) and `UpdatePending`. A running world normally keeps its Pod template until the next start or [restart request](lifecycle.md#control-a-world). Class platform update policy can request an earlier rollout. Keep previous manifests and backups for [versioned recovery](recovery.md).

`Accepted=False` can indicate a blocked first start or a partially applied change. Read `status.unappliedFields` for the effective value. Incompatible software holds associated addons and packs together. Vanilla worlds can move to other Java runtimes. Paper, Purpur, Leaf and Folia can switch within the family if content is compatible. Modded worlds retain their loader family. Bedrock and Pumpkin each require their own format.

## Ports and plugin settings

Use [addons](addons.md) to install plugins. List at most eight extra TCP or UDP listeners in `spec.ports`. Container ports and plugin configuration change at the next start. Services, NetworkPolicies and HTTP forwarding change immediately. Removing a port cuts off access even if the plugin still listens. Adding a port cannot make a plugin listen before it starts. Extra traffic neither wakes the world nor counts toward idle time.

| Port configuration | Where clients connect |
| --- | --- |
| TCP with `appProtocol: http` | [Management proxy](proxy.md#endpoint-reference) or the server namespace. No public Service port. See [BlueMap](bluemap.md) for an example. |
| Other ports with Service exposure | The server’s own Service |
| Other ports with Gateway and class `exposure.ports` | The `<server>-ports` LoadBalancer (default) or NodePort Service |
| Other ports without a publishing rule | Server namespace only |

Use unique names (lowercase DNS labels up to 15 characters, no `--`) and unique protocol/port pairs in 1024–65535. Reserve the game and agent ports 25565 and 8080, plus 19132 for native Bedrock or with `spec.bedrock` set. Check [voice](voice.md) and [metrics](helm.md#game-pod-metrics) reservations before enabling those features.

With extra ports, check `PortsExposed` and `status.ports`. An empty NodePort address means any reachable node. The operator tries the requested number when it lies in 30000–32767. If Kubernetes allocates another number, `NodePortChanged` warns that the plugin may advertise the wrong port. `AddressPending` means provisioning is incomplete. `NotExposed` means the class does not publish the port.

## Plugin files

`spec.configs` sets keys under `plugins/` or `config/` after addon installation at every start. The runtime creates missing files, preserves unrelated keys and comments and can re-indent YAML. Use properties, YAML or top-level HOCON keys. In YAML and HOCON, plain decimals and integers become numbers, and lowercase `true` and `false` become booleans. Values like `yes`, `on` and `007` stay strings. Properties values are literal.

Allow up to eight files, 16 keys and 1024 value characters in total. Use matching extensions and paths up to 128 characters without hidden or traversal segments. Avoid managed files such as `config/paper-global.yml`. For `ConfigFailed`, inspect the named file for symbolic links, size over 4 MiB, addon or pack ownership and parsing errors.

## Configuration limits

Use typed settings for managed properties. Free-form JVM arguments and overrides to authentication, reserved listeners and world paths are rejected. Use server-side apply to avoid duplicating large specs in annotations. Large labels, annotations or many field managers can still exceed Kubernetes object size limits.
