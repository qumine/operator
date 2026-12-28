# Verify QuMine Operator releases

The [latest stable release](https://github.com/qumine/operator/releases/latest) has a Linux image for amd64 and arm64, the Helm archive and [two manifest bundles](manifests.md). To install it, follow the [Helm guide](helm.md). The [changelog](../CHANGELOG.md) covers compatibility and migration steps.

## Verify a release

You need a current GitHub CLI, shasum and an empty directory. Run both blocks in the same shell and stop at the first error. They resolve the latest stable tag once and verify that exact release, because the image alias `ghcr.io/qumine/operator:latest` can move between checks. GitHub's [immutable release attestation](https://docs.github.com/en/code-security/concepts/supply-chain-security/immutable-releases) covers the tag, commit and uploaded release files.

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

Next, verify the build provenance with [GitHub artifact attestations](https://docs.github.com/en/actions/how-tos/secure-your-work/use-artifact-attestations/use-artifact-attestations). Sign in to GHCR for the OCI checks. They require the Operator repository, its release workflow and the exact tag. For a known commit, also pass `--source-digest` with its full SHA.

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

If you deploy by digest, verify the same `@sha256:…` reference. The image attestation covers the multi-platform index. Helm's `--verify` does not work here, because it needs a separate PGP `.prov` file.

## Development images

The [development image](maintainers/publishing.md#development-images) is opt-in. For a reproducible deployment, use a released chart and its image.
