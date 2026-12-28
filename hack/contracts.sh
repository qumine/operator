#!/bin/sh
# Check the operator's pinned client types against independent checkouts.
# Only this maintenance command and e2e-csi.sh use sibling repositories.
set -eu
cd "$(dirname "$0")/.."
gateway=${GATEWAY_DIR:-../gateway}
server=${SERVER_DIR:-../server}
status=0
# Keep going after a difference, so one run shows all of them.
compare() { diff -u "$2" "$1" || status=1; }
case ${1:-check} in
  check) action=compare ;;
  sync) action=cp ;;
  *) echo "usage: $0 [check|sync]" >&2; exit 2 ;;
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
