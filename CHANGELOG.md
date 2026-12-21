# QuMine Operator changelog

Changes are grouped by release, newest first. Upgrade notes call out steps for existing installations.

## Unreleased

- New Java servers default to [adaptive heap sizing](docs/software.md#java-heap-sizing). [Upgrade the MinecraftServer CRD and controller](docs/upgrades.md) and use a compatible Server image. Stored percentages stay fixed, including the former default of 75%. Older agents use 75% when no percentage is set.

## 0.1.0 · 2026-12-21

The first release manages persistent Java and Bedrock worlds on Kubernetes 1.35 and newer. Install the [Helm chart](docs/helm.md) or [Kubernetes manifests](docs/manifests.md), then [create a server](docs/quickstart.md).

- Run the static operator on Chainguard Static for Linux amd64 and arm64. The controller and verification Jobs run as UID 65532.
- Find [backup and restore examples](docs/restore.md), [upgrade steps](docs/upgrades.md) and [release verification commands](docs/releases.md).

### Controller identity

- The controller explicitly requests its Kubernetes API token and disables namespace Service links. Its ServiceAccount defaults to no automatic token mount. Upgrading rolls the controller Pods. [Keep the Deployment and ServiceAccount together during upgrades and rollbacks](docs/controllers.md#controller-identity).

### Java server ZIPs

- Install checksum-pinned [server ZIPs](docs/software.md#server-zip-imports) from HTTPS or a class-approved import claim. Update the MinecraftServer, MinecraftServerClass and MinecraftRestore CRDs, Operator and the runtime images first. Withdrawing a class’s import claim stops the old game Pod. Existing Modrinth packs require no changes.

### Backup uploads

- After a successful verification retry, the operator waits for the successful Pod's result instead of failing the backup with an earlier attempt's error.
- Provide an independent storage origin to live agents and stopped-server capture Jobs. Upgrade Operator before moving existing servers to Server 0.1.0. See [backup storage](docs/backups.md) for Secret projection and retry behavior.

### Game Pod metrics

- Enable [private Prometheus scrapes](docs/helm.md#game-pod-metrics) with `serverMetricsNamespace`. Upgrade the game images first and check for ports named `metrics` or using 9090. The default leaves existing Pods unchanged.

### Restore jobs

- Accept an optional immutable `spec.resetDimension` for Java archive restores with a safety backup. Require a matching response from the restore image before adopting the volume. Update the CRD and controller before requesting a reset.

### Shared voice

- Opt into the shared voice bridge with `spec.voiceChat`. Scope its TCP and UDP ports to Gateway Pods and report voice health through the stats proxy.

### Bedrock and cross-play

- Route native Bedrock worlds through a class with a Bedrock listener, including on-demand sleep and wake.
- Run Geyser Standalone as a separate container using online authentication or a per-world Floodgate key. Update runtime images and CRDs before enabling the new Operator. Remove any manually installed Geyser plugin or mod before migration.

### Private runtime downloads

- Select a private catalog mirror for bundled game files and override the download URL per distribution. Game and check Job egress to the selected service is limited to its Pods on TCP 8090.

### Live stats

- Forward optional tick measurements and player names on the authenticated stats route. Review existing stats grants, including grants through the view role. Older agents remain supported.

### Recovery and upgrade protection

- Record the applied runtime and content fingerprint on the volume and its backups. Stage a matching selection or a new world with `spec.recovery`.
- Check managed addon changes before replacing a running game, cancel superseded checks and tie failed launches to their own recovery point.
- Support bundled build identifiers and `spec.backups.requireBeforeUpdate`. Apply all updated CRDs before enabling [versioned recovery](docs/lifecycle.md#versioned-recovery).

### Added

- Allow additional Java releases and exact modpack loaders through `MinecraftRuntimeCatalog.spec.javaRuntimes`. Verify unlisted selections in a Job and reuse checked installation digests on restart.
- Accept Quilt and Leaf, plus pinned `spec.bedrockPacks` on a native Bedrock server. Advertise the load balancer IP to Bedrock and wait for an explicit `server-public-ip` on hostname-only providers.
- Validate changed packs with the target runtime before rollout. Surface `CheckingContent` and `ContentCheckFailed` on `UpdatePending`. Pass the agent's installation diagnostics through the stats endpoint.
- Accept catalogs with shared runtime images, Forge modpacks and native Bedrock and Pumpkin entries. Set `downloadProxy` on the operator chart for a fleet-wide game download cache.
- Schedule Bedrock Dedicated Server on amd64 and expose TCP and UDP on 19132. Keep native worlds separate and require offline backups.
- Manage Minecraft servers, persistent storage, backups, restores and per-server access through the qumine.io API.
- Run on its own with private or Service exposure. Gateway integration is opt-in with `gateway.enabled=true`.
- Show `Provisioning` before the server container starts. `VolumeHeld` identifies file manager, backup and restore activity without changing the server's lifecycle phase.

### Upgrade notes

- Apply the expanded CRDs before importing a flexible catalog. Use a matching Server image with `check --prepare-runtime`. Omitting `javaRuntimes` keeps the old selection policy.
- Use a runtime image with `qumine-agent check` for content upgrades. Confirm the exact loader version of existing packs. The backup policy now covers loader, game-version and Bedrock pack changes.
- Apply the updated server, backup and runtime catalog CRDs and upgrade the operator before importing a catalog with native entries. Existing Java servers continue using their pinned images until updated. New shared images need access to game downloads on first startup.
- The Helm chart now requires Kubernetes 1.35 or later. Upgrade older clusters before installing or upgrading the chart.
- Existing installations should update clients to understand Provisioning and apply the expanded MinecraftServer CRD before replacing the controller. [Lifecycle and upgrade order](docs/lifecycle.md#upgrade)

### Distribution

- Select versioned `ghcr.io/qumine/operator` images by default. The Helm chart accepts explicit image overrides and pull Secrets.
- Verify the signed release, checksums and build attestations before deploying. The `latest` alias tracks the newest stable release.
