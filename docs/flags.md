# Controller flags

These are the binary's defaults, which the manifest deployment uses with leader election enabled. The [Helm chart](helm.md) sets Gateway integration to **false** and omits its grants. `gateway.enabled` changes both. Set other flags through the chart [values](../charts/operator/values.yaml) named below, one `extraArgs` entry per argument or a Kustomize overlay. If you change a port, change the Services and probes too.

## Controller and downloads

| Flag | Binary default | Purpose and chart mapping |
| --- | --- | --- |
| `--gateway-integration` | true | Discover MinecraftRoute at startup. Set by `gateway.enabled` in Helm (false). |
| `--leader-elect` | true | Keep enabled for multiple replicas. Helm runs two by default. |
| `--metrics-bind-address` | `:8080` | Controller metrics. Use `0` to disable. |
| `--health-probe-bind-address` | `:8081` | Controller readiness and liveness probes |
| `--server-metrics-namespace` | empty | `serverMetricsNamespace` enables [private game metrics](helm.md#game-pod-metrics) for labelled collectors. |
| `--download-proxy` | empty | `downloadProxy` sets the default cache for game downloads. Empty means direct. |
| `--catalog-mirror-service` | empty | `catalogMirrorService` selects a bundled-artifact mirror as `name.namespace`. |
| `--download-mirror` | no entries | `downloadMirrors` overrides per type. Repeat once per distribution, e.g. `Paper=https://cache.example.net` or `Forge=` for direct. |
| `--kubeconfig` | empty | Kubeconfig file to use outside a cluster. Empty means `$KUBECONFIG`, the Pod's ServiceAccount, then `~/.kube/config`. |
| `--version` | false | Print version and exit |

Download URLs are HTTP(S) base URLs without credentials, queries or fragments. See [mirror precedence](helm.md#runtime-mirrors).

## Load and concurrency

| Flag | Default | Purpose |
| --- | --- | --- |
| `--server-workers` | 4 | How many MinecraftServers are reconciled at once, at most. Operator uses fewer [while the API server is slow](#slow-api-server). One server is never reconciled twice at the same time. 1 is the [way back](#one-server-at-a-time). |
| `--kube-api-qps` | 0 | Requests per second to the Kubernetes API on average, for all controllers and the proxy together. 0 sets no limit and leaves it to the API server's [priority and fairness](https://kubernetes.io/docs/concepts/cluster-administration/flow-control/). Leader election is never limited. |
| `--kube-api-burst` | 0 | Requests that may exceed `--kube-api-qps` for a moment. 0 means twice `--kube-api-qps`. |

The defaults suit several hundred servers and a small control plane. Raise the workers only while [the queue is waiting](monitoring.md#check-that-the-controller-keeps-up) and the API server has CPU to spare. A limit on requests delays starts and stops too, so set one only to protect an API server that others share. In Helm, set these through `extraArgs`.

### Slow API server

More requests at once make a busy API server slower for everyone, so Operator adapts. It starts with 2 servers at once and measures how long its writes take. When half of them take 120 ms or more, two take a second, or the API server refuses or does not answer any request, it halves the number, down to one. While writes take less than 60 ms, it adds one each second, up to `--server-workers`. What someone asked for still goes first. The metric `qumine_operator_paced_workers` shows the current number, and the log says when it slows down.

### One server at a time

`--server-workers=1` reconciles as Operator 0.13 did: one server after the other, in the queue's own order without precedence for requests, and the agent's token applied in every pass. There is nothing left to slow down. These stay, as they don't depend on the number of workers:

- Services and NetworkPolicies are never taken over from another server, and new servers' policies carry a part of the UID in their name.
- Copies of the CA bundle and registry Secrets are made one after the other per namespace.
- Leader election has its own client, and `--kube-api-qps` applies if you set it.

## Networking and identity

The [backup admission policy](https://github.com/qumine/operator/tree/main/config/policy) reserves backup triggers other than Manual for the operator. Its binding refers to the `qumine-operator` ServiceAccount, and without that account every backup create is refused. The [Kustomize configuration](../config/kustomizeconfig.yaml) carries an overlay's `namespace`, `namePrefix` and `nameSuffix` into the binding.

| Flag | Default | Purpose |
|---|---|---|
| `--operator-namespace` | `$POD_NAMESPACE` or `qumine-system` | Backup credentials, pull secrets, the agent token key, verification Jobs |
| `--operator-image` | The operator's own Pod image, found through `POD_NAMESPACE` and `POD_NAME`. Set it when running outside a Pod. | Image of verification Jobs, which get the location's credentials |
| `--proxy-bind-address` | `:8443` | Proxy API; `0` disables it |
| `--proxy-service-name` | `qumine-operator-proxy` | The proxy's Service in the operator namespace. The managed certificate gets its DNS names from it, so set it in an overlay that renames the Service, for example with `namePrefix` |
| `--proxy-cert-dir` | none | Directory with the proxy's `tls.crt` and `tls.key`, reloaded when they change, instead of the certificate the operator manages |
| `--egress-deny-cidrs` | [Built-in CIDRs](#default-deny-list) | Ranges server Pods cannot reach by default under `network.egress: Internet` |
| `--egress-allow-cidrs` | none | Ranges server Pods and Jobs may reach despite the deny list, such as a self-hosted object store |
| `--ca-bundle` | none | ConfigMap in the operator namespace (key `ca.crt`) with extra CAs for object stores with a private CA. The operator, server Pods and Jobs trust them. Add the flag in an overlay together with the ConfigMap. While that ConfigMap is missing, the system roots apply and Jobs start without it |
| `--dns-namespace`, `--dns-pod-labels` | `kube-system`, `k8s-app=kube-dns` | DNS egress rule |
| `--dns-port` | 53 | Port the DNS Pods listen on, over UDP and TCP. Set it when their Service forwards port 53 to another one, since network plugins check the Pod's port |
| `--operator-pod-labels` | `app.kubernetes.io/name=qumine-operator` | Agent-port ingress rule |

### DNS in a vCluster

A [vCluster](https://www.vcluster.com) runs its own CoreDNS with other labels and port 1053. With the defaults, managed servers cannot resolve names, so downloads and player sign-in fail. Check the labels and `targetPort` with `kubectl -n kube-system get service kube-dns -o yaml`, then set these chart values.

```yaml
extraArgs:
  - --dns-pod-labels=k8s-app=vcluster-kube-dns
  - --dns-port=1053
```

The operator updates the NetworkPolicy of existing servers without restarting them.

## Default deny list

```text
0.0.0.0/8,10.0.0.0/8,100.64.0.0/10,127.0.0.0/8,169.254.0.0/16,172.16.0.0/12,192.168.0.0/16,224.0.0.0/4,240.0.0.0/4,::1/128,fc00::/7,fe80::/10,ff00::/8
```

## Logging

| Flag | Default | Options |
| --- | --- | --- |
| `--zap-encoder` | json | `json` or `console` |
| `--zap-log-level` | info | `debug`, `info`, `error`, `panic` or positive verbosity |

Use `--help` for binary usage. The internal `verify` Job command takes no arguments.
