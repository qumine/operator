# Upgrade QuMine Operator

## Upgrade precautions

Upgrade the CRDs before the controller and its clients. Helm does not upgrade CRDs and keeps them on uninstall. For Helm, use the sequence below. For a manifest installation, apply the [two verified bundles from one release](manifests.md).

Before you start:

- [Back up every world](backups.md) and keep verified independent copies.
- Keep the source manifests and catalog, with its original digests, for [recovery](recovery.md).
- Set `spec.backups.requireBeforeUpdate: true` on servers that must not change software without a backup.
- Allow the content check Job network access to the configured sources and temporary disk space.

**Running backups.** Let them finish before you upgrade or roll back across v0.14.0, which adds `status.objectStore.captured`. A backup to object storage whose upload the older operator just completed fails after the upgrade, because nothing says what was uploaded. That is most annoying for a `Final`, `BeforeUpdate` or `BeforeRestore` backup, which a deletion, an update or a restore waits for: take it again. This lists the ones that still run:

```sh
kubectl get minecraftbackups -A -o json |
  jq -r '.items[] | select(.status.phase == "Running" or .status.phase == "Pending") | "\(.metadata.namespace)/\(.metadata.name) \(.status.phase)"'
```

**Stats access.** The [stats proxy](stats.md) can expose player names. Review who can read it, [including through the built-in `view` role](proxy.md#effective-access).

**Java heap size.** For [adaptive sizing](software.md#java-heap-sizing), update the MinecraftServer CRD and controller and select a compatible Server image. The CRD of Operator 0.1.0 wrote `spec.jvm.heapPercentage: 75` even when the manifest omitted it, and stored percentages stay fixed. To switch an existing server, remove the field from the live resource and any managed manifest after upgrading the CRD, then check the stored spec. Older agents and controllers use 75% when the field is absent.

## Upgrade the Helm release

Read the [release notes](../CHANGELOG.md). In an empty directory, [verify and download the latest stable release](releases.md#verify-a-release). Continue in the same shell, which has the resolved `tag`, verified CRDs and chart archive. Save your existing settings as `values.yaml` and check that any image overrides are compatible with this release. Stop on any failure.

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

Compare the server conditions and active claims with the state before the upgrade. Standalone servers should still be private or Service-backed, and Gateway routes still programmed. Keep existing PVCs in place. Older clients must preserve fields they do not understand.

## Roll back the controller

Check `helm history manager -n qumine-system`, select a compatible revision and roll back the entire release together. Keep the newer CRDs while objects still use their fields. [Let running backups finish](#upgrade-precautions) first: an older controller completes them without the newer checks. A controller rollback does not revert Minecraft data. From v0.13.0, go back only while no server or backup uses [lwjgl3ify](software.md#forge-1710-on-java-21): older versions pick Java 8 for them, so they can neither start again nor be restored. To go back to an older game version, follow [versioned recovery](recovery.md).

**From a release after v0.14.0**, going back is not needed to reconcile servers one after the other again: [two flags](flags.md#one-server-at-a-time) do that. An older controller creates NetworkPolicies under its own names beside the ones with a server's UID in their name. Kubernetes allows what either of them allows, so a stricter class or flag has no effect until the newer ones are gone. Once the older controller runs and every server has a policy with its own name, delete them:

```sh
kubectl get networkpolicy -A -l app.kubernetes.io/managed-by=qumine-operator --no-headers \
  | awk '$2 ~ /\.(server|job|files)\.[0-9a-f-]+$/ {print $1, $2}' \
  | while read -r ns name; do kubectl -n "$ns" delete networkpolicy "$name"; done
```

A later upgrade also removes them.
