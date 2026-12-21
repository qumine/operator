# Upgrade QuMine Operator

## Upgrade precautions

Before upgrading, update the CRDs using the command below. Helm retains CRDs on uninstall. Back up worlds before retiring a deployment.

```sh
helm show crds oci://ghcr.io/qumine/charts/qumine-operator |
  kubectl apply --server-side -f -
```

The [stats proxy](stats.md) can expose player names alongside TPS and MSPT. Review `minecraftservers/stats` grants, including the aggregated view role, when upgrading.

For [terrain resets](backups.md#resetting-terrain-in-a-restored-world), upgrade the restore image, the MinecraftRestore CRD and every operator replica before enabling the option. No Gateway is required.

For [adaptive Java heap sizing](software.md#java-heap-sizing), update the MinecraftServer CRD and controller and select a compatible Server image. The old CRD wrote `spec.jvm.heapPercentage: 75` even when the manifest omitted it. Stored percentages stay fixed. To switch an existing server, remove the field from the live resource and any managed manifest after upgrading the CRD. Check the stored spec after applying the change. The next rollout reuses the world volume. Older agents and controllers use 75% when the field is absent.

The `qumine-operator` ServiceAccount disables automatic token mounting. The controller Pod explicitly requests its API token. Reserve this account for the controller. If you reuse it for a custom workload, review that workload’s identity before upgrading.

Upgrading from a release without the explicit token mount restarts the controller Pods. Upgrade or roll back the complete Helm release so the Deployment and ServiceAccount stay together. A Deployment-only rollback to a template that inherits the account default can leave new Pods without API access. For staged manifest updates, see [controller identity](controllers.md#controller-identity).

For an initialized world, enable backups on its class. Set `spec.backups.requireBeforeUpdate: true` on the server to block upgrades if its class has no backup location. The check Job needs network access to the configured sources and temporary disk space. Keep the original catalog digests available for [recovery](lifecycle.md#versioned-recovery). Upgrade the CRDs before the controller and its clients.


## Upgrade the Helm release

Check the [release notes](../CHANGELOG.md) and [verify the release](releases.md). Use the same chart version for CRDs and controller. For a pinned upgrade add `--version "$CHART_VERSION"` to both Helm commands. Keep your existing settings in a reviewed values file.

```sh
helm upgrade manager oci://ghcr.io/qumine/charts/qumine-operator \
  -n qumine-system -f values.yaml --wait
kubectl -n qumine-system rollout status deployment/qumine-operator
kubectl get minecraftservers -A
```

## Roll back the controller

Check `helm history manager -n qumine-system` and select a compatible revision. Roll back the entire release together. Keep the newer CRDs while objects still use the expanded fields. A controller rollback does not revert Minecraft data. For a game downgrade follow [versioned recovery](lifecycle.md#versioned-recovery).
