# Server lifecycle

`MinecraftServer.status.phase` is a short label for display. For decisions, read the conditions. Their messages explain a transition that takes time. A client that polls can miss short phases, and a new object has no status until the operator observes it.

| Request | Normal sequence |
|---|---|
| Create a server with a valid configuration | Provisioning → Starting → Running |
| Join an idle server or request a wake | Sleeping → Provisioning → Starting → Running |
| Start a stopped server | Stopped → Provisioning → Starting → Running |

## Control a world

These commands use the [quickstart](quickstart.md) server. Each one works on its own. **Stopping keeps the PVC. Deleting `survival` on the original `local` class can delete the PVC without a final backup.** Read [how to retire a world](uninstall.md) before you delete a server or namespace.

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

[Gateway-backed servers](gateway.md) can also sleep. Replace `public-world` with your server's name. `idleTimeout` is 5m–168h (default 15m).

Idle sleep needs fresh Gateway activity reports. A positive player count from the current game session also keeps the server awake for two minutes after each successful poll, which protects players who connect directly. A zero, missing or stale count leaves the decision to the Gateway idle timer, so sleep can start as soon as the count drops if the timer has already expired.

If Gateway reports a join while the server drains for idle sleep and it is still ready and scaled up, the operator cancels the drain and restarts the idle timeout. Joins cannot cancel a requested sleep or an in-game `/stop`. A requested sleep can disconnect players, and it waits for a backup the agent is capturing.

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

Use a different token on each request. The examples change once per second. To see whether the operator acted, check the phase and `status.observedStartRequest`, `observedRestartRequest` or `observedSleepRequest`.

- A wake token does not start a Stopped world. Change its `runStrategy`.
- A restart token has no effect while the server is stopped or asleep.
- An in-game `/stop` with a clean exit restarts an Always world and puts an OnDemand world to sleep.

```sh
kubectl -n default get minecraftserver survival -o yaml
kubectl -n default describe minecraftserver survival
```

On a private or direct class, OnDemand runs as `Always`. The server reports `Accepted=False` with reason `SleepRequiresGateway`, and `status.unappliedFields` shows `effectiveValue: Always`. `status.appliedClass` names the class in effect.

For a failed start, read `Ready`, `status.lastTermination` and the [events and logs](troubleshooting.md). Fix the cause, then use a fresh restart token to reset the backoff.

## Wake only by request

Anyone who knows the address of a sleeping server can wake it by joining, including bots that scan for servers. To refuse that, set `wakePolicy`.

```sh
kubectl -n default patch minecraftserver public-world --type=merge -p '{"spec":{"wakePolicy":"OnRequest"}}'
```

Only a fresh `startRequest` then wakes the server, also while it goes to sleep. Anyone who joins while it sleeps or goes to sleep gets the [`sleeping` message](gateway.md#customize-lifecycle-messages) at once and is not held on a loading screen. Use that message to say how to wake the server. If the class's message asks players to join, override it on the server.

The setting applies at once and does not affect the running game. It covers Java and Bedrock, whatever the class's `bedrockWakePolicy`. After a change back to `OnJoin`, joins that were refused earlier do not wake the server.

## When the game asks about the world

Forge before Minecraft 1.14 asks before it opens a world that would lose something, such as the blocks of a mod that is gone. The runtime answers "cancel", which leaves the world as it is. The operator then keeps the server stopped, with phase `Failed`, reason `WorldQuestion` and the question in `status.question`. This also holds after an operator restart. Joins, sleep requests and other settings don't start the server.

```sh
kubectl -n default get minecraftserver survival -o jsonpath='{.status.question.id}{"\n"}{.status.question.message}{"\n"}'
```

You have these ways out:

- **Bring back what is missing:** change the modpack, the addons or the software. If you changed files on the volume instead, set a new `startRequest` or `restartRequest`.
- **Go back:** [restore a backup](restore.md), or start a new world.
- **Accept the loss:** make a backup, then set `confirmQuestion` to the question's ID and the volume it is about.

```sh
kubectl -n default patch minecraftserver survival --type=merge -p '{"spec":{"confirmQuestion":{"id":"<status.question.id>","claimName":"<status.question.claimName>"}}}'
```

**The operator takes no backup for this,** not even with `requireBeforeUpdate`. Make one while the server waits, and check that it is `Completed`.

An answer covers exactly what was asked, for the files as they were, and one start uses it up. If the game asks more, if that start fails or if someone changes files before it, the server stops again with a new question. A restore brings another volume, for which the answer doesn't count. With `until`, it lapses at a time if no start used it by then.

If the question has no ID, nobody can accept it: it was too long to read, or may not have come from the game. A new `startRequest` asks again. All of this needs a runtime from the Server release that adds `confirmQuestion`. With an older one, the server waits for an answer in its console.

## What the phases mean

- **Pending** means the initial configuration is blocked or a bootstrap restore has not finished. Check Accepted and DataInitialized.
- **Provisioning** begins when the operator prepares an accepted start. It covers storage, configuration, waiting for a node and pulling the image. A backup, the file manager or a required Bedrock load balancer address can also delay a start here. Ready is false, and the Progressing message explains the wait.
- **Starting** begins when the server container runs. The agent may still be installing addons or starting Java.
- **Running** means the Pod is ready. The agent checks Minecraft with a local status ping. Check Routable for the public address and BedrockPublished for Bedrock.
- **Stopping** lasts from scaling down until the Pod is gone. A server draining for sleep first reports Progressing with reason GoingToSleep.
- **Sleeping** has no game Pod and permits wake-on-join, unless [only a request wakes it](#wake-only-by-request). **Stopped** has no game Pod and requires a start.
- **Restoring** takes precedence over the other phases during a restore.
- **Failed** means repeated startup crashes, or that the game [asks something only you can answer](#when-the-game-asks-about-the-world). Check Ready and lastTermination for the cause.

A server can be Routable before it is ready, because Gateway can already show its startup message.

## Volume use

`VolumeHeld` is independent of the phase. Opening files on a sleeping server keeps it asleep. If a player joins meanwhile, the phase changes to Provisioning while the operator removes the files Pod. A terminating files Pod still holds the volume.

| VolumeHeld | Reason | Meaning |
|---|---|---|
| True | FileManager | The file manager's dedicated Pod has the volume. |
| True | Backup | A backup is capturing the stopped volume. An online agent backup does not claim it. A snapshot releases it at the cut. |
| True | Restore | A restore has reserved the server's data. |
| False | Released | No auxiliary operation currently claims the volume. Minecraft itself may be using it. |

A restore or offline backup takes precedence while a files Pod is being removed. If the condition is absent, for example with an older operator, the state is unknown. Reading the status does not lock the volume, so use the operator's file and backup APIs for access.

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
