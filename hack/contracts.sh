#!/bin/sh
# Compare the operator's copies of the gateway and server contracts.
#
#   hack/contracts.sh check    # with the sibling checkouts, the default
#   hack/contracts.sh sync     # copy from the sibling checkouts
#   hack/contracts.sh pinned   # with the releases the copies come from
#   hack/contracts.sh latest   # with the latest releases
#
# Only check, sync and e2e-csi.sh use sibling repositories.
set -eu
cd "$(dirname "$0")/.."
# The releases the copies come from. Update them when you sync.
gateway_version=v0.6.0
server_version=v0.10.0

gateway=${GATEWAY_DIR:-../gateway}
server=${SERVER_DIR:-../server}
status=0
# Keep going after a difference, so one run shows all of them.
compare() { diff -u "$2" "$1" || status=1; }
# GitHub redirects to the tag of the latest published release.
latest() { basename "$(curl -fsS --retry 3 -o /dev/null -w '%{redirect_url}' "https://github.com/qumine/$1/releases/latest")"; }
fetch() {
  mkdir "$tmp/$1"
  curl -fsSL --retry 3 -o "$tmp/$1.tar.gz" "https://github.com/qumine/$1/archive/refs/tags/$2.tar.gz"
  tar -xzf "$tmp/$1.tar.gz" -C "$tmp/$1" --strip-components 1
}
action=compare
case ${1:-check} in
  check) ;;
  sync) action=cp ;;
  pinned | latest)
    if [ "$1" = latest ]; then
      gateway_version=$(latest gateway)
      server_version=$(latest server)
    fi
    tmp=$(mktemp -d)
    trap 'rm -rf "$tmp"' EXIT
    echo "Comparing with Gateway $gateway_version and Server $server_version"
    fetch gateway "$gateway_version"
    fetch server "$server_version"
    gateway=$tmp/gateway server=$tmp/server
    ;;
  *) echo "usage: $0 [check|sync|pinned|latest]" >&2; exit 2 ;;
esac
for f in groupversion_info.go minecraftroute_types.go zz_generated.deepcopy.go; do
  "$action" "$gateway/api/gateway/v1alpha1/$f" "api/gateway/v1alpha1/$f"
done
route=gateway.qumine.io_minecraftroutes.yaml
"$action" "$gateway/charts/gateway/crds/$route" "api/testdata/$route"
for f in agent/v1/agent.go runtime/v1/runtime.go; do
  "$action" "$server/api/$f" "api/$f"
done
exit $status
