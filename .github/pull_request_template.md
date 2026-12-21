<!-- Use a Conventional Commit title such as "fix(restore): preserve the original volume on failure".
     Squash merging uses this title as the default subject on main. -->

## What changes for users?

<!-- Describe the problem, the result and any related issue. -->

## How did you check it?

<!-- Give the reproduction steps, observed results and any checks you skipped. A temporary test or a before-and-after comparison is fine. For lifecycle changes, describe the initial state, action and final phase. Include the Kubernetes version and whether the gateway was enabled. -->

## Compatibility and rollout

<!-- Explain effects on existing worlds, CRD upgrades, permissions or downgrade behavior. Write “None” if there is no rollout impact. -->

## Checklist

- [ ] Used Conventional Commits for the PR title and each commit in this branch.
- [ ] Signed off each commit I authored with `git commit -s` under the [DCO](https://github.com/qumine/operator/blob/main/CONTRIBUTING.md#dco-sign-off).
- [ ] Kept commits focused, independently testable and easy to revert where practical.
- [ ] Explained what would catch a recurrence, or why the verification above is sufficient.
- [ ] Updated the relevant docs, examples and Unreleased notes for user-visible changes.
- [ ] Checked the diff for generated files, private data and unrelated changes.
