# Use the management proxy

The HTTPS proxy checks your Kubernetes bearer token with TokenReview and uses SubjectAccessReview for each namespace, object name, subresource and verb.

## Read one server’s stats

Start with the running [quickstart](quickstart.md) world. An administrator needs permission to read the CA, forward the Service, issue a token and create and bind this Role. Use fresh names and save as `stats-reader.yaml`.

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

In another terminal, use a private temporary directory, a current curl and the same cluster context. Keep the certificate’s Service DNS name in the URL. `--resolve` directs the connection to loopback while preserving TLS verification. Pipe the temporary token directly into curl’s header input. Avoid tracing and verbose HTTP logs.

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

Expect HTTP 200 with JSON such as `{"state":"Running","players":{"online":1,"max":20}}` (excerpt). See [stats responses](stats.md#responses) for optional fields. A missing or expired token gives 401, insufficient permission gives 403 and a stopped server gives 409. Stop the forward with Ctrl+C and remove these temporary grants with `kubectl delete -f stats-reader.yaml`.

## Effective access

**The built-in `view` role can read more than `kubectl top`.** `qumine-view` aggregates into `view` and includes stats and forwarded HTTP content. Stats can include player names, roster samples, ticks, installation progress and voice diagnostics. HTTP applications may expose private data. `qumine-edit` and `qumine-proxy` aggregate into `edit` and `admin`, including powerful console, file and download access. RBAC grants add together. A narrow Role cannot subtract inherited permissions. With impersonation privileges check the intended identity.

```sh
kubectl auth can-i get minecraftservers.qumine.io/survival --subresource=stats \
  -n default --as=system:serviceaccount:default:survival-reader
```

## Endpoint reference

Append each path to `/v1/namespaces/{ns}/`. Permissions are in group `qumine.io`. The example above only grants stats for `default/survival`. Grant other actions separately and limit resource names. Console and file writes can change running code.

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

Use relative file paths. The proxy can mount a stopped or sleeping world on a temporary files Pod. During transitions, capture or restore, wait for [volume release](lifecycle.md#volume-use) after a 409. Console and logs need the running game Pod. Never forward your Kubernetes token to the object store.

## HTTP forwarding and TLS

The proxy dials the running Pod IP directly for ports marked `appProtocol: http`. A missing port gives 404. A stopped backend gives 503 with reason `NotRunning`. Connection and response-header timeouts are ten seconds each. A timeout gives 504 and a refused connection gives 502. Responses over 64 MiB are rejected or cut off.

Paths and queries pass through. Only encoding, cache validators and range request headers pass. The proxy strips bearer tokens, cookies and response cookies. It does not follow redirects. Only safe path redirects can pass back. Treat all forwarded content as tenant-controlled.

The default certificate covers `<service>.<namespace>.svc` and its `.cluster.local` form. All replicas share the managed certificate. The operator renews the 90-day certificate with less than 30 days remaining and checks hourly. Refresh clients’ trust from the CA ConfigMap after CA rotation. To manage TLS yourself mount `tls.crt` and `tls.key` and set `--proxy-cert-dir`. Use the matching hostname and your own trusted CA in the example.
