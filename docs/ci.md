# Operator CI and merge queue

Pull requests and merge groups run two checks in parallel. Neither has a path filter. GitHub creates a [merge group](https://docs.github.com/en/repositories/configuring-branches-and-merges-in-your-repository/configuring-pull-request-merges/managing-a-merge-queue) against the current base and earlier queued changes, so its commit needs its own results. A newer push to the same PR cancels the older PR run.

| GitHub Actions check | What runs |
| --- | --- |
| `quality / Quality and integrity` | Action pins, clean module checksums, workflow and Go lint, module tidy, generated files, vet, build, Helm, install bundle, GoReleaser and signed tag checks |
| `Kubernetes race tests` | Full suite on 1.36 and the API, integration and standalone suites on 1.35 and 1.37 |

The [documentation workflow](../.github/workflows/pages.yml) also checks the site and its links when documentation changes. Pull requests use [Conventional Commits and DCO sign-off](../CONTRIBUTING.md#commits-and-pull-request-titles).

## Reproduce a failure

See [contributor checks](../CONTRIBUTING.md#test-your-changes). Use `make test`, `make test-1.35` or `make test-1.37` for an individual version. Each suite starts isolated API servers and etcd. Tests run with `-race -count=1`. CI disables the race detector’s one-second wait on process exit.

The suites share a runner and a Go build cache. All three start together when both the race build and test dependency caches match exactly. Otherwise, 1.36 runs first to compile shared dependencies. Failures still allow the other suites to report results, and any failing suite fails the check.

CI checks the envtest index for the latest available patch in each minor, even on a cache hit. Local runs prefer installed binaries. Run `make test-1.35 ENVTEST_VERSION_SUFFIX='!'` to check for newer patches, or use the version in the CI log with `make test-compat ENVTEST_K8S_VERSION=1.35.0` to reproduce a particular run.

## How the merge queue works

GitHub tests the queued commit against the current base. Both checks must pass and review conversations must be resolved. Squash merging uses the PR title as the commit subject. See [CI administration](maintainers/ci.md) for cache settings.
