# End-to-end test

`hack/e2e.sh` checks that Operator, Gateway and Server work together. It creates a disposable [kind](https://kind.sigs.k8s.io/) cluster, installs the released Gateway chart and Server catalog, and deploys Operator from this checkout. It keeps its kubeconfig in `bin/e2e` and never uses your current context.

Install Docker, kind 0.33, Helm 3.8+, kubectl, OpenSSL and Go. Allow about 8 GiB of memory for Docker.

```sh
hack/e2e.sh setup      # create the cluster and install everything
hack/e2e.sh check      # verify the installation, no game starts
hack/e2e.sh run        # the scenarios below, about 15 minutes
hack/e2e.sh teardown   # delete the cluster and its files
hack/e2e.sh            # setup, run and teardown
```

`run` starts real Minecraft servers. Read the [Minecraft EULA](https://aka.ms/MinecraftEULA) and set `ACCEPT_MINECRAFT_EULA=true` only if you accept it. A failed run leaves the cluster in place for inspection. In GitHub Actions, dispatch **Dev Release** on `main` and accept the EULA there.

## Scenarios

One Paper world with Geyser uses separate Java and Bedrock Gateways, the shortest idle timeout and `worldPolicy: RequireExisting`.

1. **First start.** The world starts, Java players see it through Gateway, and saving it does not restart the server.
2. **Live backup.** The running agent uploads a verified backup under the class’s `liveBackupTimeout`.
3. **Silent Gateway.** With the Bedrock Gateway gone, the idle world stays awake.
4. **Idle sleep.** Once both Gateways report again, the world sleeps.
5. **Wake.** A server-list ping leaves it asleep. A join wakes it with the same world.
6. **Missing world.** After its files are removed, the server refuses to start and writes no new world.
7. **Restore.** The backup brings back the world as it was saved.

A second world gets a Geyser download that fails its checksum. Java players must still see it while `BedrockReady` reports the failure. This needs Server runtime v0.3.2 or newer.

A Vanilla world draws a [map](bluemap.md#add-a-map-to-vanilla) of new terrain. This needs Server runtime v0.4.0 or newer and is skipped unless you also set `ACCEPT_BLUEMAP_DOWNLOAD=true`. Set it only if you accept Mojang’s EULA for the Minecraft client download and own Minecraft: Java Edition. The workflow has a separate checkbox for it.

## What it does not cover

- The client never authenticates or plays. Test Java holds and transfers, and all Bedrock joins, with real clients.
- Nothing connects over Bedrock. Follow the [public connection test](https://server.qumine.io/docs/bedrock/#check-a-player-connection).
- The backup finishes well within its limit, so the test does not exercise the deadline itself.
- Game Pods may reach the whole cluster network, because the test’s object store runs there. The test says nothing about egress isolation.

Set `GATEWAY_VERSION`, `SERVER_VERSION`, `NODE_IMAGE` or `CLUSTER` to test other combinations. To try an unreleased Java 25 runtime, build it in the Server checkout and pass its local name, for example `SERVER_IMAGE=qumine/server:java25`.
