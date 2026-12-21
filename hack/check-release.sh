#!/usr/bin/env bash
# Rehearsals on branches never publish. A tagged run must validate the
# same source and versions before the snapshot and before publication.
set -euo pipefail

if [[ ${1:-} == --publish ]]; then
  : "${APPROVED_COMMIT:?Missing release approval}"
fi
if [[ $GITHUB_REF_TYPE != tag ]]; then
  [[ -z ${APPROVED_COMMIT:-} ]] || { echo 'Select a version tag to approve a release' >&2; exit 1; }
  exit 0
fi

[[ $GITHUB_REF_NAME =~ ^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]] || {
  echo 'Expected a vMAJOR.MINOR.PATCH tag' >&2
  exit 1
}
commit=$(git rev-parse HEAD)
# Verify the signed object's own name and direct commit target. Git refs
# alone can point at a valid signature made for a different release.
tag=$(git rev-parse --verify "$GITHUB_REF^{tag}")
header=$(git cat-file tag "$tag" | sed -n '1,3p')
if [[ $header != "$(printf 'object %s\ntype commit\ntag %s' "$commit" "$GITHUB_REF_NAME")" ]]; then
  echo 'Signed tag must name this release and point directly to HEAD' >&2
  exit 1
fi

# Trust comes from repository settings, never from the tagged checkout.
: "${RELEASE_SIGNERS:?Configure the RELEASE_SIGNERS repository variable}"
signers=$(mktemp)
trap 'rm -f "$signers"' EXIT
printf '%s\n' "$RELEASE_SIGNERS" > "$signers"
git -c gpg.ssh.allowedSignersFile="$signers" -c gpg.minTrustLevel=fully \
  -c gpg.openpgp.program=false -c gpg.x509.program=false verify-tag "$tag"
git merge-base --is-ancestor "$commit" origin/main
if [[ -n ${APPROVED_COMMIT:-} ]]; then
  test "$commit" = "$APPROVED_COMMIT"
fi

version=${GITHUB_REF_NAME#v}
grep -Fx "version: $version" charts/operator/Chart.yaml
grep -Fx "appVersion: \"$version\"" charts/operator/Chart.yaml
echo "VERSION=$version" >> "$GITHUB_ENV"
