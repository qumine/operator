# Controller flags

These are binary defaults. The manifest deployment uses them with leader election enabled. The [Helm chart](helm.md) overrides Gateway integration to **false** and omits Gateway grants by default. Use `gateway.enabled` to change both. Set other flags via the indicated [values](../charts/operator/values.yaml), a Kustomize overlay or one argument per `extraArgs` entry. Coordinate port changes with Services and probes.

## Controller and downloads

| Flag | Binary default | Purpose and chart mapping |
| --- | --- | --- |
| `--gateway-integration` | true | Discover MinecraftRoute at startup. Helm sets `gateway.enabled` (false). |
| `--leader-elect` | true | Keep enabled for multiple replicas. Helm runs two by default. |
| `--metrics-bind-address` | `:8080` | Controller metrics. Use `0` to disable. |
| `--health-probe-bind-address` | `:8081` | Controller readiness and liveness probes |
| `--server-metrics-namespace` | empty | `serverMetricsNamespace` enables [private game metrics](helm.md#game-pod-metrics) for labelled collectors. |
| `--download-proxy` | empty | `downloadProxy` sets the default cache for game downloads. Empty means direct. |
| `--catalog-mirror-service` | empty | `catalogMirrorService` selects a bundled-artifact mirror as `name.namespace`. |
| `--download-mirror` | no entries | `downloadMirrors` overrides per type. Repeat once per distribution, e.g. `Paper=https://cache.example.net` or `Forge=` for direct. |
| `--kubeconfig` | empty | Kubeconfig file to use outside a cluster. Empty means `$KUBECONFIG`, the Pod's ServiceAccount, then `~/.kube/config`. |
| `--version` | false | Print version and exit |

Use credential-free HTTP(S) bases without queries or fragments. See [mirror precedence](helm.md#runtime-mirrors).

## Networking and identity

The [backup admission policy](https://github.com/qumine/operator/tree/main/config/policy) reserves backup triggers other than Manual for the operator. Its binding passes the `qumine-operator` ServiceAccount to the policy as its parameter, and the [Kustomize configuration](../config/kustomizeconfig.yaml) carries an overlay's `namespace`, `namePrefix` and `nameSuffix` into the binding. Without that ServiceAccount, every backup create is refused.

| Flag | Default | Purpose |
|---|---|---|
| `--operator-namespace` | `$POD_NAMESPACE` or `qumine-system` | Backup credentials, pull secrets, the agent token key, verification Jobs |
| `--operator-image` | Own Pod image via `POD_NAMESPACE` and `POD_NAME`. Set explicitly outside a Pod. | Image of verification Jobs, which get the location's credentials |
| `--proxy-bind-address` | `:8443` | Proxy API; `0` disables it |
| `--proxy-service-name` | `qumine-operator-proxy` | The proxy's Service in the operator namespace, which the managed certificate's DNS names come from. Set it in an overlay that renames the Service, with `namePrefix` say |
| `--proxy-cert-dir` | none | Directory with the proxy's `tls.crt` and `tls.key`, reloaded when they change, instead of the certificate the operator manages |
| `--egress-deny-cidrs` | [Built-in CIDRs](#default-deny-list) | Ranges server Pods cannot reach by default under `network.egress: Internet` |
| `--egress-allow-cidrs` | none | Ranges server Pods and Jobs may reach despite the deny list, such as a self-hosted object store |
| `--ca-bundle` | none | ConfigMap in the operator namespace (key `ca.crt`) with extra CAs for object stores with a private CA, trusted by the operator, server Pods and Jobs. The stock deployment does not set it; add it in an overlay together with the ConfigMap. While a configured ConfigMap is missing, the system roots apply and Jobs start without it |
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
| `--zap-devel` | false | Development defaults to console output, debug level and stacks from warning. |
| `--zap-encoder` | json | `json` or `console` |
| `--zap-log-level` | info | `debug`, `info`, `error`, `panic` or positive verbosity |
| `--zap-stacktrace-level` | error | `info`, `error` or `panic` |
| `--zap-time-encoding` | RFC 3339 | `epoch`, `millis`, `nanos`, `iso8601`, `rfc3339` or `rfc3339nano` |

Use `--help` for binary usage. The internal `verify` Job command takes no arguments.
