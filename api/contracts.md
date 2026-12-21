# API ownership

The operator owns the six qumine.io resources under `api/qumine`. Its Helm chart ships only these CRDs. An operator build works from this checkout alone.

| Source repository | Contract the operator consumes | Local copy |
|---|---|---|
| qumine/gateway | MinecraftRoute Go types and status | api/gateway/v1alpha1 |
| qumine/gateway | Route schema for integration tests only | api/testdata |
| qumine/server | Agent HTTP and job messages | api/agent/v1 |
| qumine/server | Runtime config and access files | api/runtime/v1 |

The pinned snapshots come from [Gateway v0.3.1 (2231c3b)](https://github.com/qumine/gateway/tree/2231c3bb86aef8ee79d3e07debfe62b82f3d6b31) and [Server 35c9a92](https://github.com/qumine/server/tree/35c9a924ea70525213dbddba621b85d05f5225a3). Builds and ordinary tests require no sibling checkout. Edit the source in its owning repository. To adopt a change, check out the intended gateway and server revisions and run the following from the operator root.

```sh
hack/contracts.sh check
# To import reviewed changes, then inspect and test them
hack/contracts.sh sync
git diff -- api
make generate manifests vet test
```

Set `GATEWAY_DIR` and `SERVER_DIR` to override the sibling checkout paths. Update the source revisions above when syncing. Keep compatibility with installed route schemas and existing runtime images during rolling upgrades.
