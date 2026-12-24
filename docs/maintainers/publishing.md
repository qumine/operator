# Releasing QuMine Operator

The [release workflow](../../.github/workflows/release.yml) rehearses SSH-signed tags of the form `vMAJOR.MINOR.PATCH`. Publication requires a separate manual run on the tag with the reviewed commit SHA. Publishing changes package contents and does not deploy to Kubernetes.

## Development images

Publishing from [Dev Release](../../.github/workflows/dev-release.yml) is opt-in. Set `OPERATOR_MAIN_IMAGE=true` to publish `ghcr.io/qumine/operator:main` from the public repository on every push to `main` once its checks pass, or when a maintainer runs the workflow there. A superseded run skips publication. The binary reports `main-<commit SHA>` with `--version`. Stable images, charts and attestations use the release workflow.

## Release notes and version choice

GoReleaser groups the squash titles since the previous tag. Use a user-facing
[Conventional Commit title](../../CONTRIBUTING.md#commits-and-pull-request-titles).
For example, `feat(api)!: require an explicit server class` appears
under **Breaking changes** even though it is also a feature. Put the `!` in
the title. A footer alone is invisible to this subject-based changelog.
Other changes appear under security, features, fixes, performance, documentation and
maintenance. The release links to the tagged changelog for migration steps.

Choose the version during review. While Operator is at 0.x, bump the minor for
features or breaking changes and the patch for compatible fixes. From 1.0
onward, use a major bump for breaking changes, a minor for compatible features
and a patch for compatible fixes. For a mixed release use the largest applicable
bump. Document upgrade steps in `CHANGELOG.md`. The chart version, signed tag
and publication approval remain the release controls.

## Prepare a version

1. Pick an unused version. Set `version` and `appVersion` in [Chart.yaml](../../charts/operator/Chart.yaml) to the same version without the leading `v`. Keep `appVersion` quoted.
2. Smoke-test the [quickstart](../quickstart.md) and [chart guide](../helm.md). Move the relevant [Unreleased](../../CHANGELOG.md#unreleased) entries under a dated version heading. Leave a new Unreleased section at the top.
3. Run the [contributor checks](../../CONTRIBUTING.md#test-your-changes). Review the chart in `bin/` and confirm that the default image matches the release.
4. Merge the changes into `main`. Check the commit and passing CI.
5. Run the [end-to-end test](../e2e-test.md) on that commit before creating a tag. Every scenario must pass with the latest published Gateway and Server. Update their default versions in [e2e.sh](../../hack/e2e.sh) first if they are behind. If `main` changes before the tag, repeat the test unless only documentation changed.

The test starts real Minecraft servers. Review the [Minecraft EULA](https://aka.ms/MinecraftEULA) and dispatch it only if you accept it. The map scenario also needs the [BlueMap terms](../e2e-test.md#scenarios). Or [run it locally](../e2e-test.md).

```sh
gh workflow run dev-release.yml --ref main -f accept_eula=true -f accept_bluemap_download=true
```

Verify the pinned [API contracts](../../api/contracts.md) and test standalone operation as well as the optional gateway integration. Call out CRD, phase and volume migration steps in the [lifecycle guide](../lifecycle.md#upgrade). Check that the latest server release provides a compatible catalog. The three component versions may advance independently.

Use `make release-snapshot` with Docker, Buildx, jq and shasum in a clean checkout. This rebuilds the ignored `dist/` directory, checks both local image platforms and verifies checksums for the chart and both manifests. It does not publish anything.

To rehearse in GitHub Actions before tagging, run `gh workflow run release.yml --ref main` without an approval input. The rehearsal also checks the Linux amd64 and arm64 binaries against the Go advisory database using pinned govulncheck. The release maintainer must resolve reported advisories and repeat the rehearsal. If the advisory service is unavailable, retry when it recovers. A failed check blocks publication.

## Trusted signers

Repository admins maintain the Actions **variable** `RELEASE_SIGNERS` outside the checkout. Use one OpenSSH allowed-signers entry per line, for example `maintainer namespaces="git" ssh-ed25519 PUBLIC_KEY_BASE64`. Replace the principal and public key with the verified signer's details. Confirm the fingerprint independently before adding a key. Keep private keys in the maintainer's local SSH signer. Register the public key as a [GitHub signing key](https://docs.github.com/en/authentication/managing-commit-signature-verification/about-commit-signature-verification) for the Verified badge.

For rotation, add the replacement public key, verify a signed tag with it in a disposable repository and then remove the old key. Remove a compromised key immediately. An empty list blocks tagged runs. Run `bash hack/check-release-test.sh` for the offline acceptance and rejection cases.

## Publish

From the reviewed checkout, configure Git for SSH signing and your local signing agent. Create a signed annotated tag, verify it locally using the repository's public allowlist, then push only that tag. This starts read-only checks and a rehearsal.

```sh
(
  set -eu
  version=$(awk '$1 == "version:" {print $2}' charts/operator/Chart.yaml)
  signers=$(mktemp)
  trap 'rm -f "$signers"' EXIT
  gh variable get RELEASE_SIGNERS -R qumine/operator > "$signers"
  git -c gpg.format=ssh tag -s "v$version" -m "QuMine Operator $version"
  git -c gpg.ssh.allowedSignersFile="$signers" verify-tag "v$version"
  git push origin "refs/tags/v$version"
)
```

After the tag rehearsal passes, a release maintainer approves publication by dispatching **Release** on that tag. Compare the full commit SHA from the reviewed checkout with the passing run. From that same checkout, run the following command only when ready to publish.

```sh
version=$(awk '$1 == "version:" {print $2}' charts/operator/Chart.yaml)
gh workflow run release.yml --ref "v$version" -f approved_commit="$(git rev-parse HEAD)"
```

The Actions run records who dispatched it. This is a manual approval by someone with write access. It does not require a second person. CI and the rehearsal run again. The workflow checks that the tag and checkout match the approved commit, verifies ancestry on `main` and compares the tag with both chart versions. Only the publishing job requests write access to repository contents and packages. GitHub Actions needs permission to publish both GHCR packages. Check the repository link and package access if those names already exist.

Publishing jobs share one concurrency group so two releases cannot update the stable channel simultaneously. Wait for the current publication to finish before approving another. GitHub may replace an older pending job with a newer one.

GoReleaser builds Linux images for amd64 and arm64. The publish job uses GitHub OIDC to attest the exact uploaded files, the image index and the Helm OCI manifest. The release stays in draft until all attestations succeed and the chart pulled back from GHCR matches both the pushed manifest digest and the local archive. Published releases are immutable. Corrections require a new version.

## Verify delivery

Use an account with the intended pull access to inspect the latest stable release. The `latest` alias follows the stable image. The workflow moves this alias only if the new chart is the highest stable version. Chart installations use the corresponding versioned tag.

```sh
docker buildx imagetools inspect ghcr.io/qumine/operator:latest
helm show chart oci://ghcr.io/qumine/charts/qumine-operator
```

Download the [release assets](https://github.com/qumine/operator/releases/latest) to an empty directory and check the SHA-256 sums with `shasum -a 256 -c checksums.txt`. Confirm both image platforms and the [registry access instructions](../helm.md#registry-access). Test the published chart in a disposable cluster.

## Retry an interrupted publication

Inspect the failed run, draft and registry before repeating the same approval on the signed tag. Helm retries temporary failures and checks GHCR before each push. If the tag exists, the manifest layer and downloaded archive must match the release chart.

After file and image attestations succeed, another approved run can resume without rebuilding. It verifies the four uploaded assets and both image tags against the original workflow, signed tag and approved commit. It rechecks the draft, tag and registry before promotion. A published release, conflicting artifacts, incomplete draft or missing provenance blocks recovery. With no draft, both the version and short commit image tags must be unused. Investigate conflicts and use a new version for corrections. Leave existing artifacts intact.

The one-time v0.2.0 workflow has retired. Follow the [historical verification steps](../releases.md) for its chart provenance.

## Discord announcements

The **Announce** job in **Release** runs after
the approved publication succeeds. It checks that GitHub lists the exact
tag as published and stable, then sends the first three changelog bullets and
a link to all notes. Rehearsals and drafts never announce a release.

To enable announcements, set the repository Actions secret `DISCORD_RELEASE_WEBHOOK` to the channel's
Discord webhook URL without a query string or a `/github` suffix. The optional
Actions variable `DISCORD_RELEASES_ROLE_ID` is the numeric ID of the opt-in
role. Only that role can be mentioned, subject to Discord permissions.

A missing webhook skips automatic announcements. For one silent test, run **Release** from **Actions**
on `main` with `test_announcement`, which skips every other job. The card is labeled as a test and never mentions the role. It
does not create a tag or release. Check the delivery step for confirmation.
A failed announcement does not invalidate a published release. Check Discord
before retrying a failed delivery to avoid duplicates.
