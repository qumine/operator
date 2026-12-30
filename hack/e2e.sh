#!/usr/bin/env bash
# End-to-end test of Operator, Gateway and Server together on a disposable
# kind cluster (see docs/e2e-test.md).
#
#   hack/e2e.sh [setup|check|run|teardown|all]   # default: all
#
# setup creates the cluster and installs the components. check verifies the
# installation without starting a game. run also starts real Minecraft
# servers and needs ACCEPT_MINECRAFT_EULA=true. teardown deletes the cluster.
#
# The script only ever uses its own kubeconfig in bin/e2e, never the
# caller's current context.
set -euo pipefail
cd "$(dirname "$0")/.."

CLUSTER=${CLUSTER:-qumine-e2e}
KIND=${KIND:-kind}
HELM=${HELM:-helm}
NODE_IMAGE=${NODE_IMAGE:-kindest/node:v1.36.4@sha256:099e049362a1526b2db71494e1947aae99bd16290d7c895f2b7ea312e3cbfaed}
GATEWAY_VERSION=${GATEWAY_VERSION:-0.6.0}
SERVER_VERSION=${SERVER_VERSION:-0.10.0}
STORE_IMAGE=${STORE_IMAGE:-rustfs/rustfs:1.1.0@sha256:2b7ab5b97481d4670de29826b09999ec809ad94e1825cec39642023477742620}

STATE=$PWD/bin/e2e
export KUBECONFIG=$STATE/kubeconfig
OPERATOR_IMAGE=qumine/operator:e2e
NS=qumine-system
STORE_NS=e2e-store

log() { printf '\n== %s\n' "$*" >&2; }
die() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }
need() { command -v "$1" >/dev/null || die "$1 is not installed"; }

setup() {
	for tool in docker "$KIND" "$HELM" kubectl openssl go; do need "$tool"; done
	"$KIND" get clusters 2>/dev/null | grep -Fx "$CLUSTER" >/dev/null &&
		die "cluster $CLUSTER already exists, run '$0 teardown' first"
	mkdir -p "$STATE"
	chmod 700 "$STATE"

	log "cluster $CLUSTER"
	"$KIND" create cluster --name "$CLUSTER" --image "$NODE_IMAGE" --kubeconfig "$KUBECONFIG" --wait 3m
	kubectl create namespace "$NS"
	kubectl create namespace "$STORE_NS"
	kubectl create namespace games

	log "Gateway API definitions"
	local api
	api=$(go list -m -f '{{.Version}}' sigs.k8s.io/gateway-api)
	local crds=https://raw.githubusercontent.com/kubernetes-sigs/gateway-api/$api/config/crd/standard
	kubectl apply --server-side \
		-f "$crds/gateway.networking.k8s.io_gatewayclasses.yaml" \
		-f "$crds/gateway.networking.k8s.io_gateways.yaml"

	log "object store $STORE_IMAGE"
	store

	log "Gateway $GATEWAY_VERSION, one release for Java and one for Bedrock"
	local chart=oci://ghcr.io/qumine/charts/qumine-gateway
	"$HELM" install java "$chart" --version "$GATEWAY_VERSION" -n "$NS" --wait --timeout 5m \
		--set gateway.name=minecraft-java,service.type=ClusterIP
	# No test sends media, so the advertised address only has to be valid.
	"$HELM" install bedrock "$chart" --version "$GATEWAY_VERSION" -n "$NS" --wait --timeout 5m \
		--set gateway.name=minecraft-bedrock,gateway.createClass=false,service.type=ClusterIP \
		--set gateway.javaEnabled=false,bedrock.enabled=true,replicaCount=1 \
		--set 'bedrock.advertiseAddresses[0]=192.0.2.5'

	log "Operator from $(git describe --tags --always --dirty)"
	make operator-image OPERATOR_IMAGE="$OPERATOR_IMAGE"
	"$KIND" load docker-image "$OPERATOR_IMAGE" --name "$CLUSTER"
	# The store runs in the cluster, on addresses game Pods cannot reach by
	# default. Commas inside a value need a file rather than --set.
	cat >"$STATE/operator.yaml" <<EOF
image: {repository: ${OPERATOR_IMAGE%:*}, tag: ${OPERATOR_IMAGE##*:}, pullPolicy: Never}
gateway: {enabled: true}
extraArgs:
- --ca-bundle=e2e-ca
- --egress-allow-cidrs=10.96.0.0/16,10.244.0.0/16
EOF
	"$HELM" install manager charts/operator -n "$NS" -f "$STATE/operator.yaml" --wait --timeout 5m

	log "Server $SERVER_VERSION catalog"
	kubectl apply --server-side \
		-f "https://github.com/qumine/server/releases/download/v$SERVER_VERSION/catalog.yaml"
	if [ -n "${SERVER_IMAGE:-}" ]; then server_image; fi
}

# server_image runs Paper 26.3 and Vanilla 26.4 from a local image instead of
# the release.
# The catalog accepts digests only, so the node gets a matching name.
server_image() {
	log "unreleased Server image $SERVER_IMAGE"
	local node=$CLUSTER-control-plane name=docker.io/${SERVER_IMAGE%:*} digest index sw
	"$KIND" load docker-image "$SERVER_IMAGE" --name "$CLUSTER"
	digest=$(docker exec "$node" ctr -n k8s.io images ls "name==docker.io/$SERVER_IMAGE" | awk 'NR == 2 {print $3}')
	[ -n "$digest" ] || die "the node has no image $SERVER_IMAGE"
	docker exec "$node" ctr -n k8s.io images tag --force "docker.io/$SERVER_IMAGE" "$name@$digest"
	for sw in Paper:26.3 Vanilla:26.4; do
		index=$(kubectl get minecraftruntimecatalog default \
			-o go-template="{{range \$i, \$e := .spec.images}}{{if and (eq \$e.type \"${sw%:*}\") (eq \$e.version \"${sw#*:}\")}}{{\$i}}{{end}}{{end}}")
		kubectl patch minecraftruntimecatalog default --type=json \
			-p "[{\"op\":\"replace\",\"path\":\"/spec/images/$index/image\",\"value\":\"$name@$digest\"}]"
	done
}

# store runs an S3-compatible store with a certificate from a throwaway CA.
# Backups require HTTPS. Its data lives only as long as its Pod.
store() {
	local host=store.$STORE_NS.svc secret
	openssl req -x509 -newkey rsa:2048 -nodes -days 2 -subj "/CN=QuMine e2e CA" \
		-addext basicConstraints=critical,CA:TRUE -addext keyUsage=critical,keyCertSign \
		-keyout "$STATE/ca.key" -out "$STATE/ca.crt" 2>/dev/null
	openssl req -newkey rsa:2048 -nodes -subj "/CN=$host" \
		-keyout "$STATE/store.key" -out "$STATE/store.csr" 2>/dev/null
	printf 'subjectAltName=DNS:%s,DNS:%s.cluster.local,DNS:localhost\nextendedKeyUsage=serverAuth\n' "$host" "$host" >"$STATE/store.ext"
	openssl x509 -req -in "$STATE/store.csr" -CA "$STATE/ca.crt" -CAkey "$STATE/ca.key" -CAcreateserial \
		-days 2 -extfile "$STATE/store.ext" -out "$STATE/store.crt" 2>/dev/null
	secret=$(openssl rand -hex 20)
	kubectl -n "$NS" create configmap e2e-ca --from-file=ca.crt="$STATE/ca.crt"
	kubectl -n "$STORE_NS" create secret generic store-tls \
		--from-file=rustfs_cert.pem="$STATE/store.crt" --from-file=rustfs_key.pem="$STATE/store.key"
	# The store and the operator read the same credentials.
	kubectl -n "$STORE_NS" create secret generic store \
		--from-literal=RUSTFS_ACCESS_KEY=qumine --from-literal=RUSTFS_SECRET_KEY="$secret"
	kubectl -n "$NS" create secret generic e2e-store \
		--from-literal=AWS_ACCESS_KEY_ID=qumine --from-literal=AWS_SECRET_ACCESS_KEY="$secret"
	kubectl apply -f - <<EOF
apiVersion: apps/v1
kind: Deployment
metadata: {name: store, namespace: $STORE_NS}
spec:
  selector: {matchLabels: {app: store}}
  template:
    metadata: {labels: {app: store}}
    spec:
      automountServiceAccountToken: false
      securityContext: {fsGroup: 10001}
      containers:
      - name: store
        image: $STORE_IMAGE
        args: [/data]
        env: [{name: RUSTFS_TLS_PATH, value: /opt/tls}]
        envFrom: [{secretRef: {name: store}}]
        ports: [{name: https, containerPort: 9000}]
        readinessProbe: {tcpSocket: {port: https}}
        volumeMounts:
        - {name: data, mountPath: /data}
        - {name: tls, mountPath: /opt/tls, readOnly: true}
      volumes:
      - {name: data, emptyDir: {}}
      - {name: tls, secret: {secretName: store-tls}}
---
apiVersion: v1
kind: Service
metadata: {name: store, namespace: $STORE_NS}
spec:
  selector: {app: store}
  ports: [{name: https, port: 9000, targetPort: https}]
EOF
	kubectl -n "$STORE_NS" rollout status deployment/store --timeout=5m
}

suite() {
	[ -f "$KUBECONFIG" ] || die "no test cluster, run '$0 setup' first"
	E2E_CA=$STATE/ca.crt go test -tags e2e -count=1 -timeout 90m -v ./test/e2e "$@"
}

run() {
	[ "${ACCEPT_MINECRAFT_EULA:-}" = true ] ||
		die "review https://aka.ms/MinecraftEULA and set ACCEPT_MINECRAFT_EULA=true if you accept it"
	suite
}

teardown() {
	log "deleting cluster $CLUSTER"
	"$KIND" delete cluster --name "$CLUSTER" --kubeconfig "$KUBECONFIG"
	rm -rf "$PWD/bin/e2e"
}

case ${1:-all} in
setup) setup ;;
check) suite -run '^TestInstallation$' ;;
run) run ;;
teardown) teardown ;;
# An && list would turn off errexit inside the functions.
all) setup; run; teardown ;;
*) die "usage: $0 [setup|check|run|teardown|all]" ;;
esac
