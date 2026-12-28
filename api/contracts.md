# API ownership

The operator owns the six qumine.io resources under `api/qumine`. Its Helm chart ships only these CRDs. An operator build works from this checkout alone.

| Source repository | Contract the operator consumes | Local copy |
|---|---|---|
| qumine/gateway | MinecraftRoute Go types and status | api/gateway/v1alpha1 |
| qumine/gateway | Route schema for integration tests only | api/testdata |
| qumine/server | Agent HTTP and job messages | api/agent/v1 |
| qumine/server | Runtime config and access files | api/runtime/v1 |

The pinned snapshots come from [Gateway v0.6.0](https://github.com/qumine/gateway/tree/v0.6.0) and [Server v0.9.0](https://github.com/qumine/server/tree/v0.9.0). Change a contract in its owning repository first. To adopt the change, check out the intended gateway and server revisions and run these from the operator root.

```sh
# List every difference
hack/contracts.sh check
# To import reviewed changes, then inspect and test them
hack/contracts.sh sync
git diff -- api
make generate manifests vet test
```

`GATEWAY_DIR` and `SERVER_DIR` override the sibling checkout paths. Update the source revisions above when you sync. Installed route schemas and existing runtime images must keep working during rolling upgrades.
