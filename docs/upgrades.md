# Upgrade QuMine Operator

## Upgrade precautions

Check your context and [back up every world](backups.md). Keep the source catalog, manifests and verified independent copies. Helm does not upgrade CRDs automatically and retains them on uninstall. For a manifest installation use the [two verified bundles from one release](manifests.md). For Helm use the sequence below.

The [stats proxy](stats.md) can expose player names alongside TPS and MSPT. Review `minecraftservers/stats` grants, including the aggregated view role, when upgrading.

For [terrain resets](backups.md#resetting-terrain-in-a-restored-world), upgrade the restore image, the MinecraftRestore CRD and every operator replica before enabling the option. No Gateway is required.

For [adaptive Java heap sizing](software.md#java-heap-sizing), update the MinecraftServer CRD and controller and select a compatible Server image. The old CRD wrote `spec.jvm.heapPercentage: 75` even when the manifest omitted it. Stored percentages stay fixed. To switch an existing server, remove the field from the live resource and any managed manifest after upgrading the CRD. Check the stored spec after applying the change. The next rollout reuses the world volume. Older agents and controllers use 75% when the field is absent.

The `qumine-operator` ServiceAccount disables automatic token mounting. The controller Pod explicitly requests its API token. Reserve this account for the controller. If you reuse it for a custom workload, review that workload’s identity before upgrading.

Upgrading from a release without the explicit token mount restarts the controller Pods. Upgrade or roll back the complete Helm release so the Deployment and ServiceAccount stay together. A Deployment-only rollback to a template that inherits the account default can leave new Pods without API access. For staged manifest updates, see [controller identity](controllers.md#controller-identity).

For an initialized world, enable backups on its class. Set `spec.backups.requireBeforeUpdate: true` on the server to block upgrades if its class has no backup location. The check Job needs network access to the configured sources and temporary disk space. Keep the original catalog digests available for [recovery](lifecycle.md#versioned-recovery). Upgrade the CRDs before the controller and its clients.

## Upgrade the Helm release

Check the [release notes](../CHANGELOG.md). In an empty directory [verify and download the latest stable release](releases.md#verify-a-release) once. Continue in that same shell with its resolved `tag`, verified CRDs and chart archive. Supply your reviewed existing settings as `values.yaml`, including any explicit image overrides. Check those overrides are compatible with this release. Stop on any failure.

```sh
kubectl config current-context
version=${tag#v}
chart="qumine-operator-${version:?Complete release verification first}.tgz"
helm show chart "$chart"
kubectl apply --server-side -f qumine-crds.yaml
kubectl wait --for=condition=Established --timeout=90s -f qumine-crds.yaml
helm upgrade manager "$chart" -n qumine-system -f values.yaml --wait
kubectl -n qumine-system rollout status deployment/qumine-operator
kubectl get minecraftservers -A
```

Compare the server conditions and active claims with your inventory. Check that standalone servers remain private or Service-backed and that Gateway routes are still programmed where enabled. Keep existing PVCs in place. Older clients must tolerate Provisioning and preserve fields they do not understand.

## Roll back the controller

Check `helm history manager -n qumine-system` and select a compatible revision. Roll back the entire release together. Keep the newer CRDs while objects still use the expanded fields. A controller rollback does not revert Minecraft data. For a game downgrade follow [versioned recovery](lifecycle.md#versioned-recovery).
