# Controllers and storage

## Controllers

| Controller | Does |
|---|---|
| `MinecraftServer` | Resolves its class (named, or the one annotated `qumine.io/is-default-class: "true"`); provisions and runs the server; sleep and wake; scheduled and before-update backups; usage and player counts; [conditional final backup and volume deletion](uninstall.md) |
| `MinecraftBackup` | Pins `spec.serverUID` when it is empty; captures (agent or Job), uploads, verifies and stores backups; expiry; deletes archives or records their expiry |
| `MinecraftRestore` | Pins `spec.serverUID` when it is empty; stops the server, takes the requested safety backup, fills a new volume, checks the software, commits by switching volumes |
| `MinecraftBackupLocation` | `Ready` (bucket reachable, snapshot class exists), finalizer while backups reference it, daily sweep for orphaned archives. The operator keeps a location's bucket open for 5 minutes, so rotated credentials and CA certificates apply within 5 minutes and a spec change at once |
| `MinecraftServerClass` | `Ready` (catalog and backup location exist) |

### Controller identity

The controller Deployment opts in to the Kubernetes API token on the `qumine-operator` ServiceAccount. Other Pods using that account inherit `automountServiceAccountToken: false` unless they override it. The controller disables namespace Service environment variables with `enableServiceLinks: false`. Kubernetes API discovery and the explicit `POD_NAME` and `POD_NAMESPACE` fields remain available.

For a fresh install, apply the complete manifests. If you stage an upgrade, roll out the Deployment with the explicit token mount first, then disable automatic mounting on the ServiceAccount. To roll back to an older template, restore the previous ServiceAccount default first. The controller Pod template change does not change game Pod templates or world volumes.

### Objects of a server

| Object | Name | Notes |
|---|---|---|
| PersistentVolumeClaim | `<server>-data` (after a restore `<server>-data-<restore UID>`) | No owner reference; grows, never shrinks; carries the world record. The StatefulSet annotation `qumine.io/volume` names the active one, or without it the claim its Pod template mounts. |
| ConfigMap | `<server>-config-<hash>` | [Runtime configuration](https://server.qumine.io/docs/runtime/) and Pod settings, named after its hash |
| ConfigMap | `<server>-access` | Operators and allowlist, applied live by the agent |
| Secret | `<server>-agent` | The agent's bearer token, derived from `qumine-operator-key` in the operator's namespace |
| StatefulSet | `<server>` | Zero or one game Pod. Non-root with read-only root filesystem, dropped capabilities and no API token. |
| Service | `<server>` | Headless for private or Gateway use. Direct exposure uses the class Service type. Changing between these forms recreates the Service. See [protocols and ports](../api/README.md#who-writes-what). |
| Service | `<server>-ports` | [Published extra ports](updates.md#ports-and-plugin-settings) for a Gateway class. Removed when no longer needed. |
| NetworkPolicies | `<server>`, `<server>-jobs`, `<server>-files` | Game ingress depends on exposure. Jobs have no ingress. Files Pods allow the operator’s agent connection and DNS egress. |
| MinecraftRoute | `<server>` | Gateway exposure only. Tracks messages, drain, wake and activity. Uses the [appropriate listener parents](bedrock.md#publication-conditions) and optional [voice bridge](voice.md). |
| Jobs | `qumine-backup-…`, `qumine-restore-…`, `qumine-verify-…` | Capture and restore use the server namespace and placement. Verification runs in the operator namespace with the operator image. |
| Lease | `<server>-operation` | Reserves one operation by UID. Tracks snapshot save pause and resume. |
| Pod | `<server>-files` | Temporary file manager on a stopped or sleeping volume. Removed after ten idle minutes or when the server or an operation needs the volume. |

## Network boundaries

For Gateway exposure, the game ports admit Gateway Pods selected by namespace and Gateway name. Direct Service exposure allows public game ingress. Private games admit their own namespace. Reserve control of those labels and enforce NetworkPolicy. The operator needs the agent port. [Game metrics](helm.md#game-pod-metrics) have a separate collector selector. The default egress policy permits DNS and public destinations. Review [egress exceptions](flags.md#networking-and-identity) before using private stores or mirrors.

## Contracts implemented

See [update behavior and ports](updates.md), [sleep and wake](gateway.md#test-routing-sleep-and-wake) and [volume ownership](lifecycle.md#volume-use). The operator pins a missing server UID on operations. Clients should supply it to avoid targeting a recreated server.

## State and recovery

The StatefulSet records applied configuration, request tokens, sleep state and scheduling checkpoints. The PVC holds the world record. Reconciliation can reconstruct these after loss of status. Usage counters can reset. A restore stages data separately and commits by switching the active claim. The controller normally deletes the replaced claim after confirming the switch. [Plan recovery first](restore.md).
