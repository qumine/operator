# Working on QuMine Operator

Turn MinecraftServer resources into running Minecraft servers, persistent worlds, backups and restores. Preserve existing data and keep standalone operation independent of QuMine Gateway.

## Start with the behavior

Read the [quickstart](docs/quickstart.md) and the nearest tests. Check `git status --short` and keep unrelated edits intact. This checkout is its own Go module. Build from its root without requiring a sibling repository or a parent Go workspace.

## Where to work

| Change | Start here | Important neighboring code |
|---|---|---|
| CRD schema or defaults | `api/qumine/v1alpha1/` | `api/test/`, `resolve/`, [API guide](api/README.md) |
| Provisioning, sleep or wake | `server/reconcile.go`, `server/converge.go`, `server/lifecycle.go` | `server/status.go`, `workload/`, [lifecycle](docs/lifecycle.md) |
| Storage and backups | `backup/`, `restore/`, `queue/` | `job/`, `objectstore/`, [backup mechanics](docs/backups.md) |
| Console, stats and files | `proxy/`, `agent/` | `sandbox/`, `config/rbac/` |
| Controller wiring and installation | `cmd/operator/`, `config/` | `charts/operator/`, `scenario/` |

## Invariants

- A phase summarizes observations. Use conditions and observed state for decisions. Keep Provisioning distinct from Starting, and report VolumeHeld independently of Sleeping or Stopped.
- Treat the world volume as durable. A terminating file manager Pod may still hold it. Keep backups and restores serialized, and preserve the existing volume until a restore commits.
- Only act on a fresh gateway activity report when inferring idleness. Persist the wake baseline before draining, and acknowledge a wake after applying the desired run state.
- Preserve the standalone chart with no gateway grants. The operator owns qumine.io types. [Contract ownership](api/contracts.md) explains the pinned gateway and server copies. Change contracts in their owning repository, then use `hack/contracts.sh check` against matching checkouts before syncing reviewed changes.
- Keep user-facing proxy operations authorized per namespace, server, subresource and verb. Update the tests and RBAC together.

## Local work and data

A live kubeconfig may point at a real cluster. The controller integration tests use envtest. The optional CSI script installs controllers and changes resources. Use only a disposable cluster that the user designated for that purpose. Keep secrets out of diffs, logs and reports. Use the [private reporting guidance](SECURITY.md) for sensitive findings.

Regular development has no deployment step. Check the target before running a command that uses a live cluster, publishes an image or creates a Git tag. A version tag triggers [release checks](docs/maintainers/publishing.md). Publication requires a separate manual dispatch with the reviewed commit SHA.

## Verify the change

Run the smallest relevant test while iterating. Report a reproduction or other evidence for every fix. Follow the [test selection guidance](CONTRIBUTING.md#which-tests-should-stay) before adding or requesting a permanent test. Name the regression and the gap in existing checks. Temporary proof can stay out of the commit.

Protect volume ownership, transitions after a failed operation, access checks and API compatibility. Prefer `optest` for ordering. Reserve envtest for behavior that needs Kubernetes.

Start with the affected packages.

```sh
go test ./server ./resolve ./workload
go test ./backup ./restore ./queue
go test ./proxy ./job
```

Use `optest` to drive reconciliation deterministically and `make test` for the API server, standalone and integration scenarios. A bare `go test ./...` skips envtest without `KUBEBUILDER_ASSETS`. For a schema change also test the oldest and newest supported Kubernetes versions. After changing Go declarations run `make generate manifests` and include the output. `make verify` checks for drift. Include new suites that depend on Kubernetes in the `test-compat` package list. See [running checks](CONTRIBUTING.md#running-checks) for the full local check list and [setup](CONTRIBUTING.md#set-up-a-checkout) for the tool versions.

## Release examples

Keep install commands independent of the QuMine release number. Omit `--version` for the latest stable OCI chart. Keep the default image tied to the chart's `appVersion` and preserve explicit overrides. Production examples should keep world versions and runtime digests reproducible.

## Commits and pull requests

Follow the [commit and PR title conventions](CONTRIBUTING.md#commits-and-pull-request-titles). Use Conventional Commits for every commit on a PR branch and for the PR title, for example `fix(restore): preserve the original volume on failure`. Mark breaking changes with `!` and document the migration. Operator is squash-only, so the PR title should summarize the result that belongs on `main`.

Prefer small, focused commits that can be tested and reverted independently. Keep tests and generated outputs with the code they cover. Run the relevant checks for each commit and avoid mixing unrelated changes.

Follow the [DCO sign-off instructions](CONTRIBUTING.md#dco-sign-off). Only add a contributor's `Signed-off-by` trailer with their explicit authorization for the contribution. Use `git commit -s` for sign-off or `git commit -sS` to also sign cryptographically. Check each commit's trailer against its author before opening the PR. A verified SSH signature alone does not replace DCO sign-off.

## Finish

Keep the [chart guide](docs/helm.md), [reference](docs/reference.md) and [Unreleased notes](CHANGELOG.md#unreleased) consistent with changed behavior. Check `git diff --check`. Describe the initial resource state and the final conditions. For storage or upgrade changes, explain recovery, existing volumes and older clients. Include a case for standalone operation. Report checks that actually ran and anything still unverified.
