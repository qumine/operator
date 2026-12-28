# Operator CI and merge queue

Three workflows cover every change, and one watches the contracts:

| Workflow | Runs for | Jobs |
| --- | --- | --- |
| [Pull Request](../.github/workflows/pull-request.yml) | Pull requests and merge groups | `Lint`, `Test`, `Build`, `Docs` |
| [Dev Release](../.github/workflows/dev-release.yml) | Pushes to `main` and manual runs | `Checks`, `Publish`, `Publish Docs`, `Test End-to-End` |
| [Release](../.github/workflows/release.yml) | Version tags and their manual approval | `Checks`, `Rehearse`, `Publish`, `Announce` |
| [Contracts](../.github/workflows/contracts.yml) | Every day and manual runs | Compares the [contract copies](../api/contracts.md) with the latest Gateway and Server releases |

`Checks` repeats the four pull request jobs before anything is published. The [end-to-end test](e2e-test.md) runs only on request.

## Required checks

All four checks run in parallel, without path filters, on pull requests and merge groups. GitHub creates a [merge group](https://docs.github.com/en/repositories/configuring-branches-and-merges-in-your-repository/configuring-pull-request-merges/managing-a-merge-queue) against the current base and earlier queued changes, so its commit needs its own results. A newer push to the same PR cancels the older PR run.

| Check | What runs |
| --- | --- |
| `Lint` | Action pins, clean module checksums, workflow and Go lint, module tidy, generated files and [contract copies](../api/contracts.md) |
| `Test` | Full suite with the race detector on 1.37, including the object store client against RustFS, and the API, integration and standalone suites without it on 1.35 and 1.36 |
| `Build` | Operator build, Helm, install bundle, GoReleaser and signed tag checks |
| `Docs` | Documentation site and its links |

All four must pass and review conversations must be resolved before merging. Pull requests use [Conventional Commits and DCO sign-off](../CONTRIBUTING.md#commits-and-pull-request-titles). See [CI administration](maintainers/ci.md) for cache settings.

## Reproduce a failure

Use `make test` for 1.37, or `make test-1.35` or `make test-1.36` for the other versions. Each suite starts isolated API servers and etcd. Tests run with `-count=1`, and `make test` adds `-race`. CI disables the race detector's one-second wait on process exit. See [contributor checks](../CONTRIBUTING.md#running-checks) for the rest.

The suites share a runner and a Go build cache. All three start together when both the build and test dependency caches match exactly. Otherwise, 1.37 and then 1.36 run first to compile shared dependencies with and without the race detector. If one suite fails, the others still report results, and the check fails.

CI checks the envtest index for the latest available patch in each minor, even on a cache hit. Local runs prefer installed binaries. Run `make test-1.35 ENVTEST_VERSION_SUFFIX='!'` to check for newer patches, or use the version in the CI log with `make test-compat ENVTEST_K8S_VERSION=1.35.0` to reproduce a particular run.
