#!/usr/bin/env bash
# Compare the published multi-platform indexes with the exact references
# pushed by GoReleaser. Never promote a tag by name alone.
set -euo pipefail

repo=ghcr.io/qumine/operator
: "${VERSION:?Missing release version}"
tags=("$VERSION" "$(git show --format=%h HEAD --quiet)")

# Without a draft there is no trusted digest for a partial build.
if [[ ${1:-} == --check-unused ]]; then
  token=$(curl --retry 3 -fsS -u "$GITHUB_ACTOR:$GH_TOKEN" \
    'https://ghcr.io/token?service=ghcr.io&scope=repository:qumine/operator:pull' |
    jq -er '.token | select(type == "string" and length > 0)')
  echo "::add-mask::$token"
  response=$(mktemp)
  trap 'rm -f "$response"' EXIT
  for tag in "${tags[@]}"; do
    : > "$response"
    status=$(curl --retry 3 -sS -H "Authorization: Bearer $token" \
      -H 'Accept: application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json' \
      "https://ghcr.io/v2/qumine/operator/manifests/$tag" -o "$response" -w '%{http_code}')
    if [[ "$status" != 404 ]] || ! jq -es 'length == 1 and [.[0].errors[].code] == ["MANIFEST_UNKNOWN"]' "$response" >/dev/null; then
      echo "Cannot confirm $repo:$tag is unused (HTTP $status). Inspect the registry before retrying." >&2
      exit 1
    fi
  done
  exit 0
fi

expected=${IMAGE_DIGEST:-}
if [[ ${1:-} == --built ]]; then
  expected=$(awk -v ref="$repo:$VERSION" '$2 == ref {print "sha256:" $1}' dist/digests.txt)
  [[ "$expected" =~ ^sha256:[0-9a-f]{64}$ ]]
fi
for tag in "${tags[@]}"; do
  digest=$(docker buildx imagetools inspect "$repo:$tag" --format '{{json .Manifest}}' |
    jq -er '
      [.manifests[].platform | select(.os=="linux") | .architecture] as $arch |
      select(($arch | index("amd64")) != null and ($arch | index("arm64")) != null) |
      .digest | select(test("^sha256:[0-9a-f]{64}$"))')
  [[ -z "$expected" || "$expected" == "$digest" ]]
  expected=$digest
done
if [[ ${1:-} == --resume ]]; then
  gh attestation verify "oci://$repo@$expected" -R qumine/operator \
    --signer-workflow qumine/operator/.github/workflows/release.yml \
    --source-ref "refs/tags/$GITHUB_REF_NAME" --source-digest "$APPROVED_COMMIT"
fi
echo "digest=$expected" >> "$GITHUB_OUTPUT"
