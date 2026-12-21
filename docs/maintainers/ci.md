# CI administration

## Runs on main

Each push to `main` runs both checks by default. On a protected `main` branch with `OPERATOR_MERGE_QUEUE=true`, CI skips the push checks already run on the merge group. Changes to dependencies, build settings or cache inputs still trigger [one cache refresh](../../.github/workflows/refresh.yml). Manual CI runs and [release tag checks](publishing.md) always run.

Only successful jobs on a main push or a manual run on main save missing caches. PRs, groups and tags only restore them. Quality verifies modules in a fresh directory before restoring the build and lint caches. Tests accept older Go build entries for the same toolchain. Modules and envtest binaries share an exact-key cache so new entries do not accumulate old dependency versions.

GitHub [evicts caches after seven days without access](https://docs.github.com/en/actions/reference/workflows-and-actions/dependency-caching#usage-limits-and-eviction-policy). If CI keeps running the **Prime cold race builds** step after a quiet week or a missed refresh, select **Actions → CI → Run workflow** on `main`. If CI repeatedly downloads a newer envtest patch, delete the old `test-deps-` entry on main before that manual run. Keep the race build cache.

## Merge queue requirements

Enable `OPERATOR_MERGE_QUEUE` only when every change to `main` must pass through the queue. Require both [PR checks](../ci.md) on the merge group’s own commit. Verify that a failing group cannot merge and that direct pushes are blocked. If the queue becomes optional, unset the variable before changing the rules and run CI on `main`.

To check cache reuse, run CI twice on the same `main` commit. On the second run, both test caches should hit, **Prime cold race builds** should be skipped and the parallel step should cover all three Kubernetes versions.
