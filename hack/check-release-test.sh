#!/usr/bin/env bash
# Exercise the actual preflight without repository credentials or public tags.
set -euo pipefail

script="$PWD/hack/check-release.sh"
dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT
cd "$dir"
export GITHUB_ENV="$dir/env" GITHUB_REF_TYPE=branch
unset RELEASE_SIGNERS APPROVED_COMMIT
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1
unset SSH_AUTH_SOCK
bash "$script"

git init -q -b main
git config user.name "Release test"
git config user.email "release@example.invalid"
git config gpg.format ssh
git config user.signingkey "$dir/key"
ssh-keygen -q -t ed25519 -N '' -f "$dir/key"
mkdir -p charts/operator
printf 'version: 1.2.3\nappVersion: "1.2.3"\n' > charts/operator/Chart.yaml
git add charts/operator/Chart.yaml
git commit -qm fixture --no-gpg-sign
git update-ref refs/remotes/origin/main HEAD

export GITHUB_REF_TYPE=tag GITHUB_REF_NAME=v1.2.3 GITHUB_REF=refs/tags/v1.2.3
export RELEASE_SIGNERS="test namespaces=\"git\" $(cat key.pub)"
expect_rejected() {
  if bash "$script" "$@" > /dev/null 2>&1; then
    echo "Unexpected acceptance: $case_name" >&2
    exit 1
  fi
}

git tag --no-sign v1.2.3
case_name=lightweight expect_rejected
git tag --no-sign -af v1.2.3 -m unsigned
case_name=unsigned expect_rejected
git tag -s v1.2.2 -m other
git update-ref "$GITHUB_REF" "$(git rev-parse refs/tags/v1.2.2)"
case_name=renamed expect_rejected
git tag -sf v1.2.3 -m release
case_name=missing-approval expect_rejected --publish
case_name=wrong-commit APPROVED_COMMIT=bad expect_rejected --publish
case_name=empty-list RELEASE_SIGNERS='' expect_rejected
ssh-keygen -q -t ed25519 -N '' -f other
case_name=untrusted RELEASE_SIGNERS="test $(cat other.pub)" expect_rejected

bash "$script"
grep -Fxq VERSION=1.2.3 "$GITHUB_ENV"
APPROVED_COMMIT="$(git rev-parse HEAD)" bash "$script" --publish
