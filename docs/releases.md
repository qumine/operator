# Verify QuMine Operator releases

The [latest stable release](https://github.com/qumine/operator/releases/latest) provides a Linux image for amd64 and arm64, the Helm archive and [two manifest bundles](manifests.md). For installation, follow the [Helm guide](helm.md). For compatibility and migration steps, read the [changelog](../CHANGELOG.md).

## Verify a release

Use a current GitHub CLI, shasum and an empty directory. Run both blocks in the same shell and stop at the first error. Resolve the latest stable tag once, then verify that exact release. The image alias `ghcr.io/qumine/operator:latest` can move between checks. GitHub's [immutable release attestation](https://docs.github.com/en/code-security/concepts/supply-chain-security/immutable-releases) covers the tag, commit and uploaded release files.

```sh
repo=qumine/operator
tag=$(gh api "repos/$repo/releases/latest" --jq .tag_name)
: "${tag:?No stable Operator release found}"
version=${tag#v}
gh release verify "$tag" -R "$repo"
gh release download "$tag" -R "$repo"
gh release verify-asset "$tag" checksums.txt -R "$repo"
shasum -a 256 -c checksums.txt
```

Verify build provenance separately with [GitHub artifact attestations](https://docs.github.com/en/actions/how-tos/secure-your-work/use-artifact-attestations/use-artifact-attestations). Sign in to GHCR for OCI verification. These checks require the Operator repository, its release workflow and the exact tag. For a known commit, also pass `--source-digest` with its full SHA.

```sh
verify_operator() {
  gh attestation verify "$1" -R "$repo" \
    --signer-workflow "$repo/.github/workflows/release.yml" \
    --source-ref "refs/tags/$tag"
}
verify_operator checksums.txt
verify_operator qumine-crds.yaml
verify_operator qumine-install.yaml
verify_operator "qumine-operator-$version.tgz"
verify_operator "oci://ghcr.io/qumine/operator:$version"
verify_operator "oci://ghcr.io/qumine/charts/qumine-operator:$version"
```

For deployments pinned by digest, verify the same `@sha256:…` reference you intend to deploy. The image attestation covers the multi-platform index. The Helm archive and the registry manifest have distinct digests. Use GitHub CLI for this chart's provenance. Helm's `--verify` requires a separate PGP `.prov` file.

## Direct image pulls

```sh
docker pull ghcr.io/qumine/operator:latest
```

`latest` follows stable releases. Use `imagePullPolicy: Always` to resolve the tag each time a container starts. Existing Pods do not restart when the tag moves. For coordinated rollouts use the version or verified digest above. The [versionless Helm install](helm.md#install-on-its-own) selects the newest stable chart, which defaults to its own `appVersion` and `IfNotPresent`.

## Development images

Use the matching chart and versioned image for a reproducible deployment. The [development image](maintainers/publishing.md#development-images) is opt-in.

<a id="release-notes-and-version-choice"></a>
<a id="prepare-a-version"></a>
<a id="trusted-signers"></a>
<a id="publish"></a>
<a id="verify-delivery"></a>
<a id="discord-announcements"></a>

Maintainers can find [publication and delivery procedures](maintainers/publishing.md) in the repository.
