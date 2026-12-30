# Logs and metrics

The [server phase and conditions](lifecycle.md) show whether the controller is preparing resources or Minecraft itself is starting. These commands use the names from the [quickstart](quickstart.md).

## Read the logs

```sh
kubectl -n default describe minecraftserver survival
kubectl -n qumine-system logs -l app.kubernetes.io/name=qumine-operator --prefix --since=10m
```

The chart runs two controller replicas, and `-l` reads both. For game startup errors, read the server Pod's logs while the Pod exists.

```sh
kubectl -n default logs survival-0 --all-containers --prefix --tail=100
```

Remove player names, addresses, access tokens and signed download URLs before sharing output.

## Scrape the controller

The controller exposes Prometheus metrics on its `metrics` port, TCP 8080 by default. Select Pods in the operator namespace with `app.kubernetes.io/name=qumine-operator` and scrape each replica at `/metrics`. To look at one replica, leave this port forward open and visit [the local endpoint](http://localhost:8080/metrics).

```sh
kubectl -n qumine-system port-forward deployment/qumine-operator 8080:8080
```

### Check that the controller keeps up

Only the leading replica reconciles, so look at its values. These show whether servers wait for each other.

| Metric with `controller="minecraftserver"` | Meaning |
|---|---|
| `workqueue_queue_duration_seconds` | How long servers waited for a worker. Its 99th percentile should stay below 2 seconds, except after many changes at once or a change of the leader or of a class. |
| `workqueue_depth` | Servers waiting now, by `priority`: 10 is what someone asked for, 0 is follow-up work, and -100 is the first look at every server after a start. |
| `controller_runtime_active_workers` | Workers in use, out of `controller_runtime_max_concurrent_reconciles`. |
| `controller_runtime_reconcile_time_seconds` | How long a pass took. It grows with the API server's response time and with waiting for `--kube-api-qps`. |

Many waiting servers with priority 0 are normal for a minute after many changes at once. When they stay, look at the API server first: its CPU, its CPU limit and its storage. Only when it has room, raise [`--kube-api-qps`](flags.md#load-and-concurrency), then `--server-workers`.

## Scrape game servers

Prometheus or VictoriaMetrics can collect the game agent's readings for charts over time. [Enable game Pod metrics](helm.md#game-pod-metrics) for your collector's namespace, label the collector Pods `qumine.io/scrape=true`, discover the game Pods' named `metrics` port (TCP 9090) and scrape `/metrics`.

A sleeping or stopped world has no game Pod to scrape. Use its phase to tell planned downtime from a failed scrape. For current values, use the [stats proxy](stats.md).
