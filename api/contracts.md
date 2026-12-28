# API ownership

The operator owns the six qumine.io resources under `api/qumine`. Its Helm chart ships only these CRDs. An operator build works from this checkout alone.

| Source repository | Contract the operator consumes | Local copy |
|---|---|---|
| qumine/gateway | MinecraftRoute Go types and status | api/gateway/v1alpha1 |
| qumine/gateway | Route schema for integration tests only | api/testdata |
| qumine/server | Agent HTTP and job messages | api/agent/v1 |
| qumine/server | Runtime config and access files | api/runtime/v1 |

The copies come from the Gateway and Server releases pinned in [contracts.sh](../hack/contracts.sh). Change a contract in its owning repository first and release it. To adopt the change, check out the released gateway and server tags beside this repository and run these from the operator root.

```sh
# List every difference from the checkouts
hack/contracts.sh check
# To import reviewed changes, then inspect and test them
hack/contracts.sh sync
git diff -- api
make generate manifests vet test
```

`GATEWAY_DIR` and `SERVER_DIR` override the sibling checkout paths. After a sync, update the two versions in the script. Installed route schemas and existing runtime images must keep working during rolling upgrades.

CI runs two checks that need no checkouts. You can run them locally too.

| Command | Compares with | Runs in |
|---|---|---|
| `hack/contracts.sh pinned` | The pinned releases | `Lint`, on every pull request and on `main` |
| `hack/contracts.sh latest` | The latest releases | [Contracts](../.github/workflows/contracts.yml), daily and on request |

If Contracts fails, a newer release changed a contract. Review the differences in its log and sync them.
