#!/usr/bin/env bash
# End-to-end test of VolumeSnapshot backups on a single-node cluster with
# csi-driver-host-path (see docs/csi-test.md).
#
#   hack/e2e-csi.sh [setup|run|teardown|all]   # default: all
#
# setup installs the snapshot components at pinned versions, builds and
# deploys QuMine from this checkout, and creates the e2e-csi location and
# class. run drives a Paper server through the four scenarios; teardown
# deletes the server, its backups and restores, the class and the location,
# and leaves the snapshot components installed.
set -euo pipefail
cd "$(dirname "$0")/.."

CONTEXT=${CONTEXT:-orbstack}
NS=${NS:-tenant-acme}
REGISTRY=${REGISTRY:-localhost:5001/qumine}
# Reads the snapshot's files; k3s ships this image.
CHECK_IMAGE=${CHECK_IMAGE:-rancher/mirrored-library-busybox:1.37.0}

SNAPSHOTTER=v8.7.1
HOSTPATH=v1.19.0
# The sidecars csi-hostpath-plugin.yaml of $HOSTPATH runs, for their RBAC.
ATTACHER=v4.13.0 PROVISIONER=v6.4.0 RESIZER=v2.3.0 SIDECAR_SNAPSHOTTER=v8.7.0

SERVER=csi-paper
CLASS=e2e-csi
LOCATION=e2e-csi
STORAGE_CLASS=csi-hostpath-sc
SNAPSHOT_CLASS=csi-hostpath-snapclass
OPERATOR_NS=qumine-system

k() { kubectl --context "$CONTEXT" "$@"; }
log() { printf '\n== %s\n' "$*" >&2; }
die() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }

# wait_for <seconds> <what> <command...> runs command until it succeeds.
wait_for() {
	local timeout=$1 what=$2 deadline=$((SECONDS + $1))
	shift 2
	until "$@" >/dev/null 2>&1; do
		((SECONDS < deadline)) || die "timed out after ${timeout}s waiting for $what"
		sleep 2
	done
}

field() { k -n "$NS" get "$1" "$2" -o jsonpath="$3" 2>/dev/null; }
has_phase() { [ "$(field "$1" "$2" '{.status.phase}')" = "$3" ]; }
uid_of() { field "$1" "$2" '{.metadata.uid}'; }
now() { date -u +%Y-%m-%dT%H:%M:%SZ; }

server_ready() {
	has_phase minecraftserver "$SERVER" Running &&
		[ "$(field pod "$SERVER-0" '{.status.conditions[?(@.type=="Ready")].status}')" = True ]
}
server_gone() { ! k -n "$NS" get pod "$SERVER-0" >/dev/null 2>&1 && has_phase minecraftserver "$SERVER" Stopped; }

# agent <path> <json> posts to the server's agent through a port-forward.
agent() {
	local token out pf port=""
	token=$(field secret "$SERVER-agent" '{.data.token}' | base64 -d)
	out=$(mktemp)
	k -n "$NS" port-forward "pod/$SERVER-0" :8080 >"$out" 2>&1 &
	pf=$!
	for _ in $(seq 100); do
		port=$(sed -n 's/^Forwarding from 127.0.0.1:\([0-9]*\) .*/\1/p' "$out" | head -1)
		[ -n "$port" ] && break
		sleep 0.1
	done
	[ -n "$port" ] || { kill "$pf"; cat "$out" >&2; die "no port-forward to $SERVER-0"; }
	curl -fsS -H "Authorization: Bearer $token" -H 'Content-Type: application/json' -d "$2" "http://127.0.0.1:$port$1" ||
		{ kill "$pf"; die "POST $1 failed"; }
	kill "$pf"
	rm -f "$out"
}

console() { agent /v1/console "$(jq -nc --arg c "$1" '{command: $c}')"; }
server_log() { k -n "$NS" logs "$SERVER-0" -c server --since-time="$1" 2>/dev/null; }
log_has() { server_log "$1" | grep -F -- "$2" >/dev/null; }

# Command storage is saved with the world, so the marker is in a snapshot
# only if the world was flushed before the cut.
set_marker() { console "data modify storage qumine:e2e marker set value \"$1\""; }
expect_marker() {
	local since
	since=$(now)
	console 'data get storage qumine:e2e marker'
	wait_for 30 "marker $1 in game" log_has "$since" "qumine:e2e has the following contents: \"$1\""
	echo "marker $1 is in the world" >&2
}

# save-on answers "already turned on" only if saving was on, and turns it
# on otherwise.
expect_saving_on() {
	local since
	since=$(now)
	console save-on
	wait_for 30 "the answer to save-on" sh -c "kubectl --context $CONTEXT -n $NS logs $SERVER-0 -c server --since-time=$since | grep -E 'Saving is already turned on|Automatic saving is now enabled'"
	log_has "$since" "Saving is already turned on" || die "saving was off"
	echo "saving is on" >&2
}

create_backup() {
	k create -f - <<EOF
apiVersion: qumine.io/v1alpha1
kind: MinecraftBackup
metadata:
  name: $1
  namespace: $NS
spec:
  serverName: $SERVER
EOF
}

create_restore() {
	k create -f - <<EOF
apiVersion: qumine.io/v1alpha1
kind: MinecraftRestore
metadata:
  name: $1
  namespace: $NS
spec:
  serverName: $SERVER
  source:
    backup:
      name: $2
      uid: $(uid_of minecraftbackup "$2")
EOF
}

backup_message() { field minecraftbackup "$1" '{.status.conditions[?(@.type=="Succeeded")].message}'; }
wait_backup() {
	wait_for "$2" "backup $1 to end" sh -c "[ \"\$(kubectl --context $CONTEXT -n $NS get minecraftbackup $1 -o jsonpath='{.status.phase}')\" = Completed ] || [ \"\$(kubectl --context $CONTEXT -n $NS get minecraftbackup $1 -o jsonpath='{.status.phase}')\" = Failed ]"
	echo "backup $1: $(field minecraftbackup "$1" '{.status.phase}') ($(backup_message "$1"))" >&2
}
wait_restore() {
	wait_for "$2" "restore $1 to end" sh -c "kubectl --context $CONTEXT -n $NS get minecraftrestore $1 -o jsonpath='{.status.phase}' | grep -E '^(Completed|Failed)$'"
	has_phase minecraftrestore "$1" Completed ||
		die "restore $1: $(field minecraftrestore "$1" '{.status.conditions[?(@.type=="Succeeded")].message}')"
	echo "restore $1 completed" >&2
}

# marker_in_snapshot <snapshot> <marker> mounts a volume provisioned from
# the snapshot and looks for the marker in the saved NBT files.
marker_in_snapshot() {
	local size
	size=$(field volumesnapshot "$1" '{.status.restoreSize}')
	k -n "$NS" delete pod/e2e-csi-check pvc/e2e-csi-check --ignore-not-found --wait >/dev/null
	k create -f - <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: e2e-csi-check
  namespace: $NS
spec:
  storageClassName: $STORAGE_CLASS
  accessModes: [ReadWriteOnce]
  resources:
    requests:
      storage: $size
  dataSource:
    apiGroup: snapshot.storage.k8s.io
    kind: VolumeSnapshot
    name: $1
---
apiVersion: v1
kind: Pod
metadata:
  name: e2e-csi-check
  namespace: $NS
spec:
  restartPolicy: Never
  securityContext:
    runAsNonRoot: true
    runAsUser: 10001
    fsGroup: 10001
    seccompProfile:
      type: RuntimeDefault
  containers:
  - name: check
    image: $CHECK_IMAGE
    imagePullPolicy: IfNotPresent
    command: [sh, -c, 'for f in \$(find /data -name "*.dat"); do zcat "\$f" 2>/dev/null | grep -q "\$0" && echo "found in \$f"; done; true', "$2"]
    securityContext:
      allowPrivilegeEscalation: false
      capabilities:
        drop: [ALL]
    volumeMounts:
    - name: data
      mountPath: /data
      readOnly: true
  volumes:
  - name: data
    persistentVolumeClaim:
      claimName: e2e-csi-check
EOF
	wait_for 180 "the snapshot check Pod" has_phase pod e2e-csi-check Succeeded
	local found
	found=$(k -n "$NS" logs e2e-csi-check)
	k -n "$NS" delete pod/e2e-csi-check pvc/e2e-csi-check --wait >/dev/null
	[ -n "$found" ] || die "marker $2 is not in snapshot $1"
	echo "marker $2 is in snapshot $1: $found" >&2
}

replicas() { k -n "$1" get deploy "$2" -o jsonpath='{.spec.replicas}'; }
no_pods() { [ -z "$(k -n "$1" get pods -l "$2" -o name)" ]; }

setup() {
	[ "$(kubectl config current-context)" = "$CONTEXT" ] || die "the Makefile deploys to the current context; switch it to $CONTEXT"

	log "snapshot CRDs and controller $SNAPSHOTTER"
	k apply --server-side -k "https://github.com/kubernetes-csi/external-snapshotter/client/config/crd?ref=$SNAPSHOTTER"
	local tmp
	tmp=$(mktemp -d)
	mkdir "$tmp/controller" "$tmp/hostpath"
	cat >"$tmp/controller/kustomization.yaml" <<EOF
resources:
- https://github.com/kubernetes-csi/external-snapshotter/deploy/kubernetes/snapshot-controller?ref=$SNAPSHOTTER
images:
- name: registry.k8s.io/sig-storage/snapshot-controller
  newTag: $SNAPSHOTTER
EOF
	k apply --server-side -k "$tmp/controller"

	log "csi-driver-host-path $HOSTPATH"
	# kubernetes-1.36 is a symbolic link to kubernetes-1.35 in $HOSTPATH,
	# which raw.githubusercontent.com does not follow.
	local raw=https://raw.githubusercontent.com/kubernetes-csi
	cat >"$tmp/hostpath/kustomization.yaml" <<EOF
resources:
- $raw/external-attacher/$ATTACHER/deploy/kubernetes/rbac.yaml
- $raw/external-provisioner/$PROVISIONER/deploy/kubernetes/rbac.yaml
- $raw/external-resizer/$RESIZER/deploy/kubernetes/rbac.yaml
- $raw/external-snapshotter/$SIDECAR_SNAPSHOTTER/deploy/kubernetes/csi-snapshotter/rbac-csi-snapshotter.yaml
- $raw/csi-driver-host-path/$HOSTPATH/deploy/kubernetes-1.35/hostpath/csi-hostpath-driverinfo.yaml
- $raw/csi-driver-host-path/$HOSTPATH/deploy/kubernetes-1.35/hostpath/csi-hostpath-plugin.yaml
- $raw/csi-driver-host-path/$HOSTPATH/deploy/kubernetes-1.35/hostpath/csi-hostpath-snapshotclass.yaml
EOF
	k apply --server-side -k "$tmp/hostpath"
	rm -rf "$tmp"
	k apply --server-side -f - <<EOF
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: $STORAGE_CLASS
provisioner: hostpath.csi.k8s.io
reclaimPolicy: Delete
volumeBindingMode: WaitForFirstConsumer
EOF
	k -n kube-system rollout status deploy/snapshot-controller --timeout=5m
	k -n default rollout status statefulset/csi-hostpathplugin --timeout=5m

	log "QuMine images from $(git rev-parse --short HEAD)"
	make operator-image
	make -C "${GATEWAY_DIR:-../gateway}" gateway-image

	log "QuMine deployment"
	local dry
	# operator-deploy installs the CRDs the catalog needs.
	make -C "${GATEWAY_DIR:-../gateway}" gateway-deploy
	make operator-deploy
	make -C "${SERVER_DIR:-../server}" server-deploy REGISTRY="$REGISTRY"
	k -n "$OPERATOR_NS" rollout restart deploy/qumine-operator deploy/qumine-gateway-minecraft
	k -n "$OPERATOR_NS" rollout status deploy/qumine-operator --timeout=5m
	k -n "$OPERATOR_NS" rollout status deploy/qumine-gateway-minecraft --timeout=5m

	log "the backup-trigger policy"
	k get validatingadmissionpolicy minecraftbackup-trigger.qumine.io \
		-o jsonpath='{range .spec.variables[*]}{.name}={.expression}{"\n"}{end}' | grep -i operator
	k get validatingadmissionpolicybinding minecraftbackup-trigger.qumine.io \
		-o jsonpath='{.spec.policyName} {.spec.paramRef.namespace}/{.spec.paramRef.name}{"\n"}'
	# An overlay with a namespace stamps it on the cluster-scoped policy and
	# binding, which kustomize does not know; the API server must drop it.
	tmp=$(mktemp -d)
	cp config/policy/minecraftbackup-trigger.yaml "$tmp"
	printf 'namespace: games-system\nresources:\n- minecraftbackup-trigger.yaml\n' >"$tmp/kustomization.yaml"
	kubectl kustomize "$tmp" | grep -E '^kind:|^  namespace:' >&2
	dry=$(k apply --server-side --dry-run=server -k "$tmp" \
		-o jsonpath='{range .items[*]}{.kind} {.metadata.name} namespace="{.metadata.namespace}"{"\n"}{end}')
	rm -rf "$tmp"
	printf '%s\n' "$dry"
	case $dry in *'namespace="games-system"'*) die "the API server kept the stamped namespace: $dry" ;; esac

	log "location $LOCATION and class $CLASS"
	k apply --server-side -f - <<EOF
apiVersion: qumine.io/v1alpha1
kind: MinecraftBackupLocation
metadata:
  name: $LOCATION
spec:
  method: VolumeSnapshot
  volumeSnapshotClassName: $SNAPSHOT_CLASS
---
apiVersion: qumine.io/v1alpha1
kind: MinecraftServerClass
metadata:
  name: $CLASS
spec:
  catalogName: default
  storageClassName: $STORAGE_CLASS
  backups:
    locationName: $LOCATION
  lifecycle:
    startupTimeout: 5m
    stopGracePeriod: 1m
  network:
    egress: Internet
EOF
	wait_for 60 "location $LOCATION to be ready" sh -c "kubectl --context $CONTEXT get minecraftbackuplocation $LOCATION -o jsonpath='{.status.conditions[?(@.type==\"Ready\")].status}' | grep -x True"
	wait_for 60 "class $CLASS to be ready" sh -c "kubectl --context $CONTEXT get minecraftserverclass $CLASS -o jsonpath='{.status.conditions[?(@.type==\"Ready\")].status}' | grep -x True"
}

run() {
	teardown_server
	trap teardown_server EXIT
	log "server $SERVER"
	k create -f - <<EOF
apiVersion: qumine.io/v1alpha1
kind: MinecraftServer
metadata:
  name: $SERVER
  namespace: $NS
spec:
  className: $CLASS
  runStrategy: Always
  eula:
    accepted: true
  software:
    type: Paper
    version: "26.3"
  resources:
    cpu: 500m
    memory: 2Gi
  storage:
    size: 2Gi
  backups:
    finalBackup: false
EOF
	wait_for 600 "$SERVER to run" server_ready
	local run_id m1 m2 m4 uid since
	run_id=$(date +%s)

	log "1. a live CSI backup completes"
	m1=live-$run_id
	set_marker "$m1"
	since=$(now)
	create_backup e2e-csi-live
	uid=$(uid_of minecraftbackup e2e-csi-live)
	wait_backup e2e-csi-live 300
	has_phase minecraftbackup e2e-csi-live Completed || die "the live backup did not complete"
	[ "$(field minecraftbackup e2e-csi-live '{.status.method}/{.status.capturedBy}')" = VolumeSnapshot/Agent ] ||
		die "the live backup was not a snapshot paused by the agent"
	server_log "$since" | grep -E "pause=$uid|Automatic saving is now|Saved the game" >&2 || true
	log_has "$since" "msg=\"saves paused\"" || die "the agent did not log the pause"
	log_has "$since" "Automatic saving is now enabled" || die "the agent did not resume saving"
	expect_saving_on
	marker_in_snapshot "$(field minecraftbackup e2e-csi-live '{.status.volumeSnapshot.name}')" "$m1"

	log "2. the operator is gone during a pause"
	m2=expired-$run_id
	set_marker "$m2"
	local controllers operators
	controllers=$(replicas kube-system snapshot-controller)
	operators=$(replicas "$OPERATOR_NS" qumine-operator)
	trap "kubectl --context $CONTEXT -n kube-system scale deploy/snapshot-controller --replicas=$controllers
		kubectl --context $CONTEXT -n $OPERATOR_NS scale deploy/qumine-operator --replicas=$operators
		teardown_server" EXIT
	# Without the snapshot controller the snapshot is requested but not cut,
	# which holds the pause until the operator is gone.
	k -n kube-system scale deploy/snapshot-controller --replicas=0
	wait_for 120 "the snapshot controller to stop" no_pods kube-system app.kubernetes.io/name=snapshot-controller
	since=$(now)
	create_backup e2e-csi-expired
	uid=$(uid_of minecraftbackup e2e-csi-expired)
	# The Lease holds the previous backup's pause until this one is admitted.
	wait_for 120 "the pause to be answered" sh -c "kubectl --context $CONTEXT -n $NS get lease $SERVER-operation -o jsonpath='{.spec.holderIdentity} {.metadata.annotations.qumine\.io/saves-flush-confirmed}' | grep '^$uid .'"
	wait_for 60 "the snapshot to be requested" k -n "$NS" get volumesnapshot e2e-csi-expired
	k -n "$OPERATOR_NS" scale deploy/qumine-operator --replicas=0
	wait_for 120 "the operator to stop" no_pods "$OPERATOR_NS" app.kubernetes.io/name=qumine-operator
	echo "paused at $(field lease "$SERVER-operation" '{.metadata.annotations.qumine\.io/saves-flush-confirmed}'), operator stopped at $(now)" >&2
	k -n kube-system scale deploy/snapshot-controller --replicas="$controllers"
	wait_for 180 "the snapshot to be cut" sh -c "kubectl --context $CONTEXT -n $NS get volumesnapshot e2e-csi-expired -o jsonpath='{.status.creationTime}' | grep ."
	echo "snapshot cut at $(field volumesnapshot e2e-csi-expired '{.status.creationTime}')" >&2
	wait_for 480 "the agent's deadline" log_has "$since" "the pause reached its deadline, resuming saves"
	server_log "$since" | grep -F "pause=$uid" >&2
	log_has "$since" "Automatic saving is now enabled" || die "the agent did not resume saving at its deadline"
	expect_saving_on
	k -n "$OPERATOR_NS" scale deploy/qumine-operator --replicas="$operators"
	trap teardown_server EXIT
	wait_backup e2e-csi-expired 300
	has_phase minecraftbackup e2e-csi-expired Failed || die "the backup whose pause expired did not fail"
	backup_message e2e-csi-expired | grep -F "resumed its saves at its own deadline" >/dev/null ||
		die "the backup failed for another reason"
	wait_for 120 "the failed backup's snapshot to be deleted" sh -c "! kubectl --context $CONTEXT -n $NS get volumesnapshot e2e-csi-expired"

	log "3. a restore from the live CSI backup"
	set_marker overwritten-$run_id
	create_restore e2e-csi-restore-live e2e-csi-live
	wait_restore e2e-csi-restore-live 600
	wait_for 600 "$SERVER to run again" server_ready
	expect_marker "$m1"

	log "4. a stopped-volume CSI backup and its restore"
	m4=stopped-$run_id
	set_marker "$m4"
	k -n "$NS" patch minecraftserver "$SERVER" --type=merge -p '{"spec":{"runStrategy":"Stopped"}}'
	wait_for 300 "$SERVER to stop" server_gone
	create_backup e2e-csi-stopped
	wait_backup e2e-csi-stopped 300
	has_phase minecraftbackup e2e-csi-stopped Completed || die "the stopped-volume backup did not complete"
	[ "$(field minecraftbackup e2e-csi-stopped '{.status.method}/{.status.capturedBy}')" = VolumeSnapshot/Operator ] ||
		die "the stopped-volume backup was not a snapshot of the stopped volume"
	k -n "$NS" patch minecraftserver "$SERVER" --type=merge -p '{"spec":{"runStrategy":"Always"}}'
	wait_for 600 "$SERVER to run again" server_ready
	set_marker overwritten-$run_id
	create_restore e2e-csi-restore-stopped e2e-csi-stopped
	wait_restore e2e-csi-restore-stopped 600
	wait_for 600 "$SERVER to run again" server_ready
	expect_marker "$m4"

	log "all scenarios passed"
	k -n "$NS" get minecraftbackup,minecraftrestore,volumesnapshot >&2
	trap - EXIT
}

teardown_server() {
	k -n "$NS" delete pod/e2e-csi-check pvc/e2e-csi-check --ignore-not-found --wait >/dev/null
	k -n "$NS" delete minecraftserver "$SERVER" --ignore-not-found --wait --timeout=10m
	local ops
	ops=$(k -n "$NS" get minecraftbackup,minecraftrestore -o json |
		jq -r --arg s "$SERVER" '.items[] | select(.spec.serverName == $s) | .kind + "/" + .metadata.name')
	[ -z "$ops" ] || k -n "$NS" delete $ops --wait --timeout=5m
}

teardown() {
	log "teardown"
	teardown_server
	k delete minecraftserverclass "$CLASS" --ignore-not-found --wait
	k delete minecraftbackuplocation "$LOCATION" --ignore-not-found --wait --timeout=5m
}

case ${1:-all} in
setup) setup ;;
run) run ;;
teardown) teardown ;;
all) setup && run && teardown ;;
*) die "usage: $0 [setup|run|teardown|all]" ;;
esac
