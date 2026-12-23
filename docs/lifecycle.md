# Server lifecycle

Read `MinecraftServer.status.phase` for a short label. Read the conditions for decisions and show their messages when a transition takes time. A client that polls can miss short phases. A new object can have no status until the operator observes it.

| Request | Normal sequence |
|---|---|
| Create a server with a valid configuration | Provisioning → Starting → Running |
| Join an idle server or request a wake | Sleeping → Provisioning → Starting → Running |
| Start a stopped server | Stopped → Provisioning → Starting → Running |

See [how to stop and restart a server](quickstart.md#stop-and-restart-the-world) or [recover a saved world](restore.md).

## Control a world

Use the [quickstart](quickstart.md) server. Run each command separately when needed. **Stopping keeps the PVC. Deleting `survival` on the original `local` class can delete the PVC without a final backup.** An initialized world with [storage](backups.md) and final capture enabled normally waits for a completed backup during deletion. Deleting the namespace can bypass capture. [Retire worlds before uninstalling](uninstall.md).

```sh
# Stop and keep data
kubectl -n default patch minecraftserver survival --type=merge -p '{"spec":{"runStrategy":"Stopped"}}'
```

```sh
# Start and stay online
kubectl -n default patch minecraftserver survival --type=merge -p '{"spec":{"runStrategy":"Always"}}'
```

```sh
# Restart a running game or retry a failed start
kubectl -n default patch minecraftserver survival --type=merge -p "{\"spec\":{\"restartRequest\":\"$(date +%s)\"}}"
```

For [Gateway-backed servers](gateway.md), substitute the routed name below. `idleTimeout` is 5m–168h (default 15m). Automatic idle sleep needs fresh Gateway activity reports. A positive agent player count from the current game session blocks idle sleep for two minutes after each successful poll. This protects players who connect directly. A zero, missing or stale count leaves the Gateway idle timer in control, so sleep can start as soon as the count drops if the timer has already expired.

If Gateway reports a join during an idle drain while the server is still ready and scaled up, the operator cancels the drain and restarts the idle timeout. Joins cannot cancel forced sleep or an in-game `/stop`. Forced sleep can disconnect players and waits for active agent capture.

```sh
kubectl -n default patch minecraftserver public-world --type=merge -p '{"spec":{"runStrategy":"OnDemand","idleTimeout":"10m"}}'
```

```sh
# Force sleep while awake
kubectl -n default patch minecraftserver public-world --type=merge -p "{\"spec\":{\"sleepRequest\":\"$(date +%s)\"}}"
```

```sh
# Wake after Sleeping
kubectl -n default patch minecraftserver public-world --type=merge -p "{\"spec\":{\"startRequest\":\"$(date +%s)\"}}"
```

Use a different token on each request (the examples change once per second). Check `status.observedStartRequest`, `observedRestartRequest` or `observedSleepRequest` and phase. A wake token does not start a Stopped world. Change its strategy. A restart token while stopped or asleep has no effect. An in-game `/stop` with a clean exit restarts an Always world and puts an OnDemand world to sleep.

```sh
kubectl -n default get minecraftserver survival -o yaml
kubectl -n default describe minecraftserver survival
```

Compare `spec.runStrategy` with `status.unappliedFields`. On a private or direct class, OnDemand falls back to `Always` with `Accepted=False`, reason `SleepRequiresGateway` and `effectiveValue: Always`. Check `status.appliedClass`. For a failed start read `Ready`, `status.lastTermination`, [events and logs](troubleshooting.md), fix the cause and use a fresh restart token to reset backoff.

## Wake only by request

Anyone who knows the address of a sleeping server can wake it by joining, including bots that scan for servers. To refuse that, set `wakePolicy`.

```sh
kubectl -n default patch minecraftserver public-world --type=merge -p '{"spec":{"wakePolicy":"OnRequest"}}'
```

Only a fresh `startRequest` then wakes the server, also while it goes to sleep. Someone who joins while it sleeps, or while it goes to sleep, gets the [`sleeping` message](gateway.md#customize-lifecycle-messages) at once and is not held on a loading screen. Say there how to wake the server. A class message that asks players to join needs an override on the server.

The setting applies at once and changes nothing about the running game. It covers Java and Bedrock, whatever the class's `bedrockWakePolicy`. Joins that were refused do not wake the server after a change back to `OnJoin`.

## What the phases mean

- **Pending** covers a blocked initial configuration or a pending bootstrap restore. Check Accepted and DataInitialized. A valid creation can go straight to Provisioning.
- **Provisioning** begins when the operator prepares an accepted start. It covers allocating or reusing storage, preparing configuration, waiting for a node and pulling the image. The operator also uses it when a backup, the file manager or a required Bedrock load balancer address delays a start at zero replicas. Ready is false. Progressing is true and its message explains the wait.
- **Starting** begins when the server container runs. The agent may still be installing addons or starting Java. A retry in the same Pod retains the startup diagnostics.
- **Running** means the Pod is ready. The agent checks Minecraft with a local status ping. Check Routable separately for the public address and BedrockPublished for Bedrock.
- **Stopping** covers the interval between scaling down and the Pod disappearing. A server draining for sleep first reports Progressing with reason GoingToSleep.
- **Sleeping** has no game Pod and permits wake-on-join, unless [only a request wakes it](#wake-only-by-request). **Stopped** has no game Pod and requires a start.
- **Restoring** takes precedence during a restore. **Failed** reports repeated startup crashes. Inspect Ready and lastTermination for the cause.

A provisioning update is visible before the volume and workload are applied. It does not advance the applied generation or consume a wake request. A server can be Routable before it is ready, as the gateway can already display its startup message. Routes use separate [lifecycle messages](gateway.md#customize-lifecycle-messages) for Provisioning and Starting.

## Volume use

`VolumeHeld` is independent of the phase. Opening files on a sleeping server keeps it asleep. A join during file access changes the phase to Provisioning while the operator removes the files Pod. A terminating files Pod still holds the volume.

| VolumeHeld | Reason | Meaning |
|---|---|---|
| True | FileManager | The file manager's dedicated Pod has the volume. |
| True | Backup | A backup is capturing the stopped volume. An online agent backup does not claim it. A snapshot releases it at the cut. |
| True | Restore | A restore has reserved the server's data. |
| False | Released | No auxiliary operation currently claims the volume. Minecraft itself may be using it. |

A restore or offline backup takes precedence while a files Pod is being removed. If an older operator has not reported the condition, its value is unknown. Always use the operator's file and backup APIs for access. A status read cannot grant a lock.

## Require the saved world

By default a server with an empty or wrong volume starts and generates a new world. To make it refuse instead, set `worldPolicy` on the MinecraftServer.

```sh
kubectl -n default patch minecraftserver survival --type=merge -p '{"spec":{"worldPolicy":"RequireExisting"}}'
```

Before writing anything, the agent then checks that the volume holds a nonempty world save. If the check fails, the game does not start and the [logs](monitoring.md#read-the-logs) name the missing file. Check the claim or [restore a backup](restore.md).

- The setting applies from the next start. On a running server `UpdatePending` stays true until then.
- A new server can still create its first world. The check begins with the next start after that world is saved. Restored backups are checked on their first start. A recovery with `newWorld` can create a world again.
- If you delete the world files to generate a new world, set `worldPolicy: Auto` first.
- The check needs a runtime from Server v0.3.0 or later. Older agents ignore the setting.

## Versioned recovery

To undo a game or pack upgrade, [recover the matching software and world together](recovery.md). For a compatible data-only replacement, [restore a backup](restore.md).

## Upgrade

Update clients to recognize Provisioning alongside Starting. [Upgrade CRDs and the controller together](upgrades.md#upgrade-the-helm-release). Keep the expanded schemas through rollback while any stored object uses the new phase or recovery fields.
