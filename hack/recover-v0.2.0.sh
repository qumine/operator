#!/usr/bin/env bash
# Resume run 50889853683 after the chart upload failed to create its tag.
set -euo pipefail

commit=f224a351c2c4c1b57fd91075611d312b24f0dc8f
draft=repos/qumine/operator/releases/491809188
chart=ghcr.io/qumine/charts/qumine-operator
archive=qumine-operator-0.2.0.tgz
image=ghcr.io/qumine/operator
IMAGE_DIGEST=sha256:f03c4d23d1c767f51f8f9c1f37e5536d57ef2ba7fd47b99584f9f3ef6ad12f56

check_draft() {
  test "$(gh api repos/qumine/operator/git/ref/tags/v0.2.0 --jq .object.sha)" = 70ca2668f832638225aca2ffe80cd5d701e89028
  gh api "$draft" > draft.json
  jq -e '.draft and (.prerelease == false) and .tag_name == "v0.2.0" and
    all(.assets[]; .state == "uploaded") and
    ([.assets[].name] | sort) == ["checksums.txt","qumine-crds.yaml","qumine-install.yaml","qumine-operator-0.2.0.tgz"]' draft.json
  test "$(docker buildx imagetools inspect "$image:0.2.0" --format '{{.Manifest.Digest}}')" = "$IMAGE_DIGEST"
}

verify_original() {
  gh attestation verify "$1" -R qumine/operator \
    --signer-workflow qumine/operator/.github/workflows/release.yml \
    --source-ref refs/tags/v0.2.0 --source-digest "$commit"
}

restore_chart() {
  local token status
  local manifests=https://ghcr.io/v2/qumine/charts/qumine-operator/manifests
  local media=application/vnd.oci.image.manifest.v1+json
  token=$(curl -fsS -u "$GITHUB_ACTOR:$GH_TOKEN" \
    'https://ghcr.io/token?service=ghcr.io&scope=repository:qumine/charts/qumine-operator:pull,push' | jq -er .token)
  echo "::add-mask::$token"
  local -a registry=(curl -sS -H "Authorization: Bearer $token" -H "Accept: $media")
  "${registry[@]}" -f "$manifests/$CHART_DIGEST" -o manifest.json
  echo "${CHART_DIGEST#sha256:}  manifest.json" | sha256sum -c -
  jq -e --arg digest "sha256:$(sha256sum "bin/$archive" | cut -d' ' -f1)" \
    '[.layers[].digest] == [$digest]' manifest.json

  status=$("${registry[@]}" "$manifests/0.2.0" -o current.json -w '%{http_code}')
  case "$status" in
    200) cmp manifest.json current.json ;;
    404)
      jq -e '.errors[0].code == "MANIFEST_UNKNOWN"' current.json
      "${registry[@]}" -f -X PUT -H "Content-Type: $media" -H 'If-None-Match: *' \
        --data-binary @manifest.json "$manifests/0.2.0"
      ;;
    *) echo "Unexpected registry status $status" >&2; exit 1 ;;
  esac
  printf '%s' "$GH_TOKEN" | helm registry login ghcr.io -u "$GITHUB_ACTOR" --password-stdin
  helm pull "oci://$chart" --version 0.2.0 2>&1 | tee pull.log
  test "$(awk '$1 == "Digest:" {print $2}' pull.log)" = "$CHART_DIGEST"
  cmp "bin/$archive" "$archive"
}

latest_digest() {
  docker buildx imagetools inspect "$image:latest" --format '{{.Manifest.Digest}}'
}

case "$1" in
  restore)
    git worktree add --detach "$RUNNER_TEMP/source" "$commit"
    (cd "$RUNNER_TEMP/source" && GITHUB_REF_TYPE=tag GITHUB_REF_NAME=v0.2.0 \
      GITHUB_REF=refs/tags/v0.2.0 APPROVED_COMMIT="$commit" bash hack/check-release.sh --publish)
    check_draft
    mkdir bin
    for file in checksums.txt qumine-crds.yaml qumine-install.yaml "$archive"; do
      id=$(jq -er --arg file "$file" '.assets[] | select(.name == $file) | .id' draft.json)
      gh api -H 'Accept: application/octet-stream' "repos/qumine/operator/releases/assets/$id" > "bin/$file"
    done
    (
      cd bin
      echo '4a5038336db739a8f92cece3aa978726926e18f63faec146fb3293cf25b53ac9  checksums.txt' | sha256sum -c -
      sha256sum -c checksums.txt
    )
    for file in bin/*; do verify_original "$file"; done
    verify_original "oci://$image@$IMAGE_DIGEST"
    jq -S '.assets | map({id,name,digest,state}) | sort_by(.id)' draft.json > verified.json
    restore_chart
    ;;
  publish)
    check_draft
    jq -S '.assets | map({id,name,digest,state}) | sort_by(.id)' draft.json | cmp verified.json -
    test "$(helm show chart "oci://$chart" | awk '$1 == "version:" {print $2}')" = 0.2.0
    test "$(gh api repos/qumine/operator/releases/latest --jq .tag_name)" = v0.1.0
    current=$(latest_digest)
    if [[ "$current" != "$IMAGE_DIGEST" ]]; then
      test "$current" = sha256:4f320315b1e6c1633efa3a13baa7626a9b7369674fb8f8dc16bc3f48e0b04deb
      docker buildx imagetools create --tag "$image:latest" "$image@$IMAGE_DIGEST"
      test "$(latest_digest)" = "$IMAGE_DIGEST"
    fi
    gh api -X PATCH "$draft" -F draft=false -f make_latest=true |
      jq -e '.id == 491809188 and .tag_name == "v0.2.0" and .draft == false'
    ;;
  *) exit 1 ;;
esac
