# Controller flags

`config/policy` reserves backup triggers other than Manual for the operator. Its binding passes the `qumine-operator` ServiceAccount to the policy as its parameter, and `config/kustomizeconfig.yaml` carries an overlay's `namespace`, `namePrefix` and `nameSuffix` into the binding. Without that ServiceAccount, every backup create is refused.

The Kustomize Deployment uses the defaults below with leader election enabled. Set controller flags in your Kustomize overlay or use the Helm chart’s [`extraArgs` setting](../charts/operator/values.yaml).

| Flag | Default | Purpose |
|---|---|---|
| `--operator-namespace` | `$POD_NAMESPACE` or `qumine-system` | Backup credentials, pull secrets, the agent token key, verification Jobs |
| `--operator-image` | the image of the operator's own Pod, found through `$POD_NAMESPACE` and `$POD_NAME`; required outside a Pod (`make operator-run` passes `$(OPERATOR_IMAGE)`) | Image of verification Jobs, which get the location's credentials |
| `--proxy-bind-address` | `:8443` | Proxy API; `0` disables it |
| `--proxy-service-name` | `qumine-operator-proxy` | The proxy's Service in the operator namespace, which the managed certificate's DNS names come from. Set it in an overlay that renames the Service, with `namePrefix` say |
| `--proxy-cert-dir` | none | Directory with the proxy's `tls.crt` and `tls.key`, reloaded when they change, instead of the certificate the operator manages |
| `--egress-deny-cidrs` | private, shared, loopback, link-local and multicast ranges | Ranges server Pods can never reach under `network.egress: Internet` |
| `--egress-allow-cidrs` | none | Ranges server Pods and Jobs may reach despite the deny list, such as a self-hosted object store |
| `--ca-bundle` | none | ConfigMap in the operator namespace (key `ca.crt`) with extra CAs for object stores with a private CA, trusted by the operator, server Pods and Jobs. The stock deployment does not set it; add it in an overlay together with the ConfigMap. While a configured ConfigMap is missing, the system roots apply and Jobs start without it |
| `--dns-namespace`, `--dns-pod-labels` | `kube-system`, `k8s-app=kube-dns` | DNS egress rule |
| `--operator-pod-labels` | `app.kubernetes.io/name=qumine-operator` | Agent-port ingress rule |

See [runtime mirrors](helm.md#runtime-mirrors) for `--catalog-mirror-service=name.namespace` and repeatable `--download-mirror=Paper=https://cache.example.net`.
