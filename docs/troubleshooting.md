# Troubleshooting

Use the server name and namespace from the [quickstart](quickstart.md) or substitute your own.

```sh
kubectl -n default get minecraftserver survival
kubectl -n default describe minecraftserver survival
kubectl -n default get pods,pvc,services
```

## Server stays Pending

Read the `Accepted` condition. Check that the class exists and points to a catalog containing the selected software. If the reason is `EULANotAccepted`, review the [Minecraft EULA](https://aka.ms/MinecraftEULA) before deciding whether to accept it.

```sh
kubectl get minecraftserverclass local
kubectl get minecraftruntimecatalog default
```

## Provisioning takes longer than expected

Read `Progressing` and [VolumeHeld](lifecycle.md#volume-use). If a backup, restore or file manager has the world open, let it finish before starting the game. For an unbound volume claim, check the StorageClass and the claim’s events. For an unscheduled Pod or a failed image pull, inspect the Pod events and [registry access](helm.md#registry-access).

```sh
kubectl get storageclass
kubectl -n default describe pod survival-0
```

## Game starts but never becomes ready

Check [installation progress](stats.md#installation-progress) and [game logs](monitoring.md#read-the-logs). A first boot can take longer while the agent downloads software. If a mirror is configured, check that Pods can reach it. The agent does not switch to a different source when the selected mirror fails.

For a rejected update, inspect [UpdatePending](software.md#content-upgrades) before requesting a restart. Verify an independent copy before recovery. A successful switch normally deletes the replaced volume.

## Server is running but players cannot join

Try the [local connection](quickstart.md#3-create-a-world-and-join) with a matching client version. The quickstart class has no public address. For shared hostnames, check the server’s `Routable` condition, the [Gateway integration](gateway.md) and the route’s listener and backend status. For Bedrock, also check `BedrockPublished` and, with Geyser, [`BedrockReady`](bedrock.md#check-geyser).

## An idle server never sleeps

Check that `spec.runStrategy` is `OnDemand` and the class uses Gateway exposure. With private exposure or a direct Service the server stays running and reports `SleepRequiresGateway`. Stale activity reports also pause automatic sleep. See the [lifecycle guide](lifecycle.md).
