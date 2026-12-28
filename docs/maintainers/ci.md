# CI administration

## Runs on main

[Dev Release](../../.github/workflows/dev-release.yml) runs all [pull request checks](../ci.md#required-checks) on each push to `main`, then publishes the development image and the site. Pushes take turns, and a newer push replaces one that is still waiting. [Release tags](publishing.md) run the checks again.

Only successful jobs on a main push or a manual run on main save missing caches. PRs, groups and tags only restore them. `Lint` verifies modules in a fresh directory before restoring its caches. Tests accept older Go build entries for the same toolchain. Modules and envtest binaries share an exact-key cache so new entries do not accumulate old dependency versions.

GitHub [evicts caches after seven days without access](https://docs.github.com/en/actions/reference/workflows-and-actions/dependency-caching#usage-limits-and-eviction-policy). If CI keeps running the **Prime cold builds** step after a quiet week, select **Actions → Dev Release → Run workflow** on `main`. If CI repeatedly downloads a newer envtest patch, delete the old `test-deps-` entry on `main` before you run that workflow. Keep the `race-` build cache, which holds both kinds of build.

## Merge queue requirements

Require all four [PR checks](../ci.md#required-checks) on the merge group’s own commit. Verify that a failing group cannot merge and that direct pushes are blocked.

To check cache reuse, run Dev Release twice on the same `main` commit. On the second run, both test caches should hit, **Prime cold builds** should be skipped and the parallel step should cover all three Kubernetes versions.
