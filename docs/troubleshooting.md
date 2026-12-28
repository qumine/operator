# Troubleshooting

These commands use the [quickstart](quickstart.md) names. Replace them with your own.

```sh
kubectl -n default get minecraftserver survival
kubectl -n default describe minecraftserver survival
kubectl -n default get pods,pvc,services
```

## Server stays Pending

Read the `Accepted` condition. Check that the class exists and points to a catalog containing the selected software. For `EULANotAccepted`, read the [Minecraft EULA](https://aka.ms/MinecraftEULA) and set `spec.eula.accepted: true` only if you agree.

```sh
kubectl get minecraftserverclass local
kubectl get minecraftruntimecatalog default
```

## Provisioning takes longer than expected

Read `Progressing` and [VolumeHeld](lifecycle.md#volume-use). If a backup, restore or file manager has the world open, let it finish. For an unbound volume claim, check the StorageClass and the claim's events. For an unscheduled Pod or a failed image pull, check the Pod events and [registry access](helm.md#registry-access).

```sh
kubectl get storageclass
kubectl -n default describe pod survival-0
```

## Game starts but never becomes ready

Check [installation progress](stats.md#installation-progress) and the [game logs](monitoring.md#read-the-logs). A first boot takes longer while the agent downloads software. If you configured a mirror, check that Pods can reach it, because the agent does not switch to another source.

For a rejected update, read [UpdatePending](software.md#content-upgrades) before you request a restart. Before you [recover an earlier version](recovery.md), verify an independent copy. A successful switch normally deletes the replaced volume.

## Server is running but players cannot join

Try the [local connection](quickstart.md#3-create-a-world-and-join) with a matching client version. The quickstart class has no public address. For shared hostnames, check the server's `Routable` condition, the [Gateway integration](gateway.md) and the route's listener and backend status. For Bedrock, check `BedrockPublished`. With Geyser or Pumpkin, also check [`BedrockReady`](bedrock.md#check-geyser).

## An idle server never sleeps

Check that `spec.runStrategy` is `OnDemand`, the class uses Gateway exposure and the server has hostnames. With private exposure or a direct Service the server stays running and reports `SleepRequiresGateway`. Stale activity reports also pause automatic sleep. See the [lifecycle guide](lifecycle.md#control-a-world).
