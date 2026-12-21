#!/usr/bin/env bash
# A failed push may already have created the tag. Probe before every write.
set -euo pipefail
chart=ghcr.io/qumine/charts/qumine-operator
file="qumine-operator-$VERSION.tgz"
dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT
expected=

retry() {
  local delay
  for delay in 2 4; do
    "$@" && return 0
    sleep "$delay"
  done
  "$@"
}

login() {
  printf '%s' "$GH_TOKEN" | helm registry login ghcr.io -u "$GITHUB_ACTOR" --password-stdin
}

digest() {
  local value
  value=$(awk '$1 == "Digest:" {print $2}' "$1")
  [[ "$value" =~ ^sha256:[0-9a-f]{64}$ ]] || exit 1
  echo "$value"
}

retry login >&2
if [[ ${1:-} == stable ]]; then
  # The tag must still identify the manifest we just attested.
  pull_chart() {
    helm pull "oci://$chart" --version "$VERSION" --destination "$dir" > "$dir/pull" 2>&1
  }
  retry pull_chart
  test "$(digest "$dir/pull")" = "$CHART_DIGEST"
  cmp "dist/$file" "$dir/$file"
  show_chart() { helm show chart "oci://$chart" > "$dir/chart"; }
  retry show_chart
  awk '$1 == "version:" {print $2}' "$dir/chart"
  exit
fi

token=$(curl --retry 3 -fsS -u "$GITHUB_ACTOR:$GH_TOKEN" \
  'https://ghcr.io/token?service=ghcr.io&scope=repository:qumine/charts/qumine-operator:pull,push' | jq -er .token)
echo "::add-mask::$token"
for delay in 0 2 4 8; do
  sleep "$delay"
  status=$(curl --retry 3 -sS -H "Authorization: Bearer $token" \
    -H 'Accept: application/vnd.oci.image.manifest.v1+json' \
    "https://ghcr.io/v2/qumine/charts/qumine-operator/manifests/$VERSION" \
    -o "$dir/manifest" -w '%{http_code}')
  case "$status" in
    200)
      actual="sha256:$(sha256sum "$dir/manifest" | cut -d' ' -f1)"
      [[ -z "$expected" || "$expected" == "$actual" ]]
      jq -e --arg digest "sha256:$(sha256sum "dist/$file" | cut -d' ' -f1)" \
        '[.layers[].digest] == [$digest]' "$dir/manifest"
      if helm pull "oci://$chart" --version "$VERSION" --destination "$dir" 2>&1 | tee "$dir/pull"; then
        test "$(digest "$dir/pull")" = "$actual"
        cmp "dist/$file" "$dir/$file"
        echo "digest=$actual" >> "$GITHUB_OUTPUT"
        exit 0
      fi
      if grep -q "^Digest:" "$dir/pull"; then
        test "$(digest "$dir/pull")" = "$actual"
      fi
      expected=$actual
      ;;
    404)
      jq -es 'length == 1 and [.[0].errors[].code] == ["MANIFEST_UNKNOWN"]' "$dir/manifest"
      [[ "$delay" != 8 ]] || break
      # Even a failed command can report the manifest it uploaded.
      if helm push "dist/$file" oci://ghcr.io/qumine/charts 2>&1 | tee "$dir/push" ||
          grep -q "^Digest:" "$dir/push"; then
        pushed=$(digest "$dir/push")
        [[ -z "$expected" || "$expected" == "$pushed" ]]
        expected=$pushed
      fi
      ;;
    *) echo "Unexpected registry status $status" >&2; exit 1 ;;
  esac
done
echo "Could not verify $chart:$VERSION" >&2
exit 1
