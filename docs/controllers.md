# Controllers and storage

## Controllers

| Controller | Does |
|---|---|
| `MinecraftServer` | Resolves its class (named, or the one annotated `qumine.io/is-default-class: "true"`); provisions and runs the server; sleep and wake; scheduled and before-update backups; usage and player counts; [conditional final backup and volume deletion](uninstall.md) |
| `MinecraftBackup` | Pins `spec.serverUID` when it is empty; captures (agent or Job), uploads, verifies and stores backups; expiry; deletes archives or records their expiry |
| `MinecraftRestore` | Pins `spec.serverUID` when it is empty; stops the server, takes the requested safety backup, fills a new volume, checks the software, commits by switching volumes |
| `MinecraftBackupLocation` | `Ready` (bucket reachable, snapshot class exists), finalizer while backups reference it, daily sweep for orphaned archives. The operator keeps a location's bucket open for 5 minutes, so rotated credentials and CA certificates apply within 5 minutes and a spec change at once |
| `MinecraftServerClass` | `Ready` (catalog and backup location exist) |

### Order and concurrency

Several servers are reconciled at once, up to 4 [by default](flags.md#load-and-concurrency) and fewer while the API server is slow, and up to 4 backups. Restores, locations and classes are reconciled one at a time. One object never has two passes at once. The backups and restores of a server also [run one at a time](maintainers/transactions.md#queue-and-lease), whatever else happens.

A changed spec, a deletion and a join that wakes a server go before follow-up work, such as Pod events or a changed class. What waited for more than 5 seconds gets every third turn. This decides only which server is next. Within a server, a start still waits for a restore or for the backup before an update.

### Controller identity

Reserve the `qumine-operator` ServiceAccount for the controller. The controller Deployment opts in to its Kubernetes API token. Other Pods using the account inherit `automountServiceAccountToken: false` unless they override it.

### Objects of a server

| Object | Name | Notes |
|---|---|---|
| PersistentVolumeClaim | `<server>-data` (after a restore `<server>-data-<restore UID>`) | No owner reference; grows, never shrinks; carries the world record. The StatefulSet annotation `qumine.io/volume` names the active one, or without it the claim its Pod template mounts. |
| ConfigMap | `<server>-config-<hash>` | [Runtime configuration](https://server.qumine.io/docs/runtime/) and Pod settings, named after its hash |
| ConfigMap | `<server>-access` | Operators and allowlist, applied live by the agent |
| Secret | `<server>-agent` | The agent's bearer token, derived from `qumine-operator-key` in the operator's namespace |
| StatefulSet | `<server>` | Zero or one game Pod. Non-root with read-only root filesystem, dropped capabilities and no API token. |
| Service | `<server>` | Headless for private or Gateway use. Direct exposure uses the class Service type. Changing between these forms recreates the Service. See [protocols and ports](../api/README.md#exposure-and-ports). |
| Service | `<server>-ports` | [Published extra ports](updates.md#ports-and-plugin-settings) for a Gateway class. Removed when no longer needed. |
| NetworkPolicies | `<server>-server-<UID>`, `<server>-job-<UID>`, `<server>-files-<UID>`, with the first 13 characters of the UID | Servers from before 0.14.0 keep `<server>`, `<server>-jobs` and `<server>-files`. Game ingress depends on exposure. Jobs have no ingress. Files Pods allow the operator’s agent connection and DNS egress. |
| MinecraftRoute | `<server>` | Gateway exposure only. Tracks messages, drain, wake and activity. Uses the [appropriate listener parents](bedrock.md#publication-conditions) and optional [voice bridge](voice.md). |
| Jobs | `qumine-backup-…`, `qumine-restore-…`, `qumine-verify-…` | Capture and restore use the server namespace and placement. Verification runs in the operator namespace with the operator image. |
| Lease | `<server>-operation` | Reserves one operation by UID. Tracks snapshot save pause and resume. |
| Pod | `<server>-files` | Temporary file manager on a stopped or sleeping volume. Removed after ten idle minutes or when the server or an operation needs the volume. |

## Network boundaries

With Gateway exposure, the game ports admit Gateway Pods selected by namespace and Gateway name. With direct Service exposure they are open to the public, and private games admit their own namespace. This depends on enforced NetworkPolicy and on nobody else setting those labels. The operator needs the agent port. [Game metrics](helm.md#game-pod-metrics) have their own collector selector. The default egress policy permits DNS and public destinations. For private stores or mirrors, see [egress exceptions](flags.md#networking-and-identity).

<a id="contracts-implemented"></a>

## State and recovery

The StatefulSet records the applied configuration, request tokens, sleep state and scheduling checkpoints, and the PVC holds the world record. If the status is lost, the operator rebuilds it from these, but usage counters can reset.
