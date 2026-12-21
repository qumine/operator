# Logs and metrics

Start with the [server phase and conditions](lifecycle.md) to see whether the controller is preparing resources or Minecraft itself is starting. These commands use the names from the [quickstart](quickstart.md).

## Read the logs

```sh
kubectl -n default describe minecraftserver survival
kubectl -n qumine-system logs -l app.kubernetes.io/name=qumine-operator --prefix --since=10m
```

The chart runs two controller replicas by default. Include both when investigating a leader change. For game startup errors, read the server Pod logs while the Pod exists.

```sh
kubectl -n default logs survival-0 --all-containers --prefix --tail=100
```

Remove player names, addresses, access tokens and signed download URLs before sharing output.

## Scrape the controller

The controller exposes Prometheus metrics on its `metrics` port, TCP 8080 by default. Select Pods in the operator namespace with `app.kubernetes.io/name=qumine-operator`. Scrape each replica separately at `/metrics`. To inspect a single replica, leave this port forward open and visit [the local endpoint](http://localhost:8080/metrics).

```sh
kubectl -n qumine-system port-forward deployment/qumine-operator 8080:8080
```

## Scrape game servers

For historical charts, configure Prometheus or VictoriaMetrics to collect the game agent’s readings. Follow the [Helm metrics setup](helm.md#game-pod-metrics) to allow a collector namespace. Label collector Pods `qumine.io/scrape=true`, discover the game Pods’ named `metrics` port (TCP 9090) and scrape `/metrics`. The game Service does not expose that port.

A sleeping or stopped world has no running game Pod. Use its phase to distinguish planned downtime from a failed scrape. For current player counts, tick times and installation progress, use the [authenticated stats proxy](stats.md).
