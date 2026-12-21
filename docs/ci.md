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

## Runs on main

Each push to `main` runs both checks by default. On a protected `main` branch with `OPERATOR_MERGE_QUEUE=true`, CI skips the push checks already run on the merge group. Changes to dependencies, build settings or cache inputs still trigger [one cache refresh](../.github/workflows/refresh.yml). Manual CI runs and [release tag checks](releases.md) always run.

Only successful jobs on a main push or a manual run on main save missing caches. PRs, groups and tags only restore them. Quality verifies modules in a fresh directory before restoring the build and lint caches. Tests accept older Go build entries for the same toolchain. Modules and envtest binaries share an exact-key cache so new entries do not accumulate old dependency versions.

GitHub [evicts caches after seven days without access](https://docs.github.com/en/actions/reference/workflows-and-actions/dependency-caching#usage-limits-and-eviction-policy). If CI keeps running the **Prime cold race builds** step after a quiet week or a missed refresh, select **Actions → CI → Run workflow** on `main`. If CI repeatedly downloads a newer envtest patch, delete the old `test-deps-` entry on main before that manual run. Keep the race build cache.

## Merge queue requirements

Enable `OPERATOR_MERGE_QUEUE` only when every change to `main` must pass through the queue. Require both checks above on the merge group’s own commit. Verify that a failing group cannot merge and that direct pushes are blocked. If the queue becomes optional, unset the variable before changing the rules and run CI on `main`.

To check cache reuse, run CI twice on the same `main` commit. On the second run, both test caches should hit, **Prime cold race builds** should be skipped and the parallel step should cover all three Kubernetes versions.
