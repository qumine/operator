# Use the management proxy

The proxy serves one server's console, logs, stats, files and HTTP ports, and backup downloads, over HTTPS. It checks your Kubernetes bearer token with TokenReview and each namespace, object name, subresource and verb with SubjectAccessReview.

## Read one server’s stats

This example grants a ServiceAccount permission to read the stats of the running [quickstart](quickstart.md) server, `default/survival`. A Role only adds permissions, so [check what else the account can do](#effective-access). You need permission to read the CA, forward the Service, issue a token and create and bind this Role. Save it as `stats-reader.yaml` and check that the names are free.

```yaml
apiVersion: v1
kind: ServiceAccount
metadata: {name: survival-reader, namespace: default}
automountServiceAccountToken: false
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata: {name: survival-stats, namespace: default}
rules:
  - apiGroups: [qumine.io]
    resources: [minecraftservers/stats]
    resourceNames: [survival]
    verbs: [get]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: {name: survival-stats, namespace: default}
subjects:
  - {kind: ServiceAccount, name: survival-reader, namespace: default}
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: survival-stats
```

Leave the forward running in one terminal.

```sh
kubectl create -f stats-reader.yaml
kubectl -n qumine-system port-forward --address 127.0.0.1 service/qumine-operator-proxy 8443:8443
```

In another terminal, use a private temporary directory, a current curl and the same cluster context. Keep the Service DNS name in the URL, because the certificate is issued for it. `--resolve` sends the connection to your port forward without weakening TLS verification. The token goes straight into curl's header input, so don't turn on shell tracing or verbose HTTP logs.

```sh
host=qumine-operator-proxy.qumine-system.svc
base="https://$host:8443/v1/namespaces/default"
kubectl -n qumine-system get configmap qumine-operator-proxy-ca \
  -o jsonpath='{.data.ca\.crt}' > proxy-ca.crt
kubectl -n default create token survival-reader --duration=10m |
  awk 'NF {print "Authorization: Bearer " $0}' |
  curl --disable --silent --show-error --fail-with-body --noproxy "$host" \
    --cacert proxy-ca.crt --resolve "$host:8443:127.0.0.1" \
    --header @- "$base/servers/survival/stats"
```

Expect HTTP 200 with JSON such as `{"state":"Running","players":{"online":1,"max":20}}` (excerpt). See [stats responses](stats.md#responses) for the other fields and status codes. Stop the forward with Ctrl+C and remove the access with `kubectl delete -f stats-reader.yaml`.

## Effective access

**The built-in `view` role can read more than `kubectl top`.** `qumine-view` aggregates into it and includes stats and forwarded HTTP content. Stats can include player names, roster samples, ticks, installation progress and voice diagnostics, and HTTP applications may expose private data. `qumine-edit` and `qumine-proxy` aggregate into `edit` and `admin`, with console, file and download access.

RBAC grants add up, so a narrow Role cannot take away inherited permissions. If you may impersonate users, check what an identity can do.

```sh
kubectl auth can-i get minecraftservers.qumine.io/survival --subresource=stats \
  -n default --as=system:serviceaccount:default:survival-reader
```

## Endpoint reference

Append each path to `/v1/namespaces/{ns}/`. Permissions are in group `qumine.io`. Grant each action separately and limit resource names. Console and file writes can change running code.

| Method and path | Required permission | Request or result |
| --- | --- | --- |
| `POST servers/{name}/console` | `create minecraftservers/console` | JSON `{"command":"list"}` returns 204 once written. Read output in logs. |
| `GET servers/{name}/logs?tail=50` | `get minecraftservers/logs` | Plain text, optional `follow=true` |
| `GET servers/{name}/stats` | `get minecraftservers/stats` | Live JSON from the running container |
| `GET servers/{name}/files/{path}` | `get minecraftservers/files` | Directory JSON or file bytes. Use `files/` for root or `?archive=zip` for ZIP. |
| `PUT servers/{name}/files/{path}` | `update minecraftservers/files` | Raw bytes. Use `?ifNoneMatch=*` to avoid overwrite or `?ifMatch=<hex>` with a known file version. |
| `POST servers/{name}/files/{path}?op=mkdir` | `update minecraftservers/files` | Create directory and parents |
| `POST servers/{name}/files/{path}?op=rename&to=newname` | `update` and `delete minecraftservers/files` | Move without replacing destination |
| `DELETE servers/{name}/files/{path}` | `delete minecraftservers/files` | Remove file or empty directory. Recursive deletion requires `?recursive=true`. |
| `GET` or `HEAD servers/{name}/http/{port}/{path}` | `get minecraftservers/http` | Named or numeric HTTP port on the running Pod |
| `GET backups/{name}/download` | `get minecraftbackups/download` | Completed object-store backups only. JSON `url` and `expiresAt`. Treat the signed URL as a secret for its 15-minute lifetime. |

Use relative file paths. For a stopped or sleeping world, the proxy mounts the volume on a temporary files Pod. After a 409 during a transition, backup or restore, wait for the [volume release](lifecycle.md#volume-use). Console and logs need the running game Pod. Never forward your Kubernetes token to the object store.

## HTTP forwarding and TLS

The proxy connects to the running Pod directly, on ports marked `appProtocol: http`. Connecting and waiting for response headers time out after ten seconds each. Responses over 64 MiB are rejected or cut off.

| Status | Cause |
| --- | --- |
| 404 | No such port |
| 502 | The connection was refused |
| 503, reason `NotRunning` | The backend is stopped |
| 504 | Timeout |

Paths and queries pass through. Of the request headers, only encoding, cache validators and range pass. The proxy strips bearer tokens, cookies and response cookies. It does not follow redirects, and passes back only safe path redirects. Treat all forwarded content as tenant-controlled.

The default certificate covers `<service>.<namespace>.svc` and its `.cluster.local` form, and all replicas share it. It lasts 90 days. The operator checks hourly and renews it with less than 30 days remaining. After a CA rotation, refresh clients' trust from the CA ConfigMap.

To manage TLS yourself, mount `tls.crt` and `tls.key` and set `--proxy-cert-dir`. Use the matching hostname and your own trusted CA in the example.
