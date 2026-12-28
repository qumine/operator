# CSI end-to-end test

Run `hack/e2e-csi.sh` only on a disposable single-node cluster. It installs snapshot controllers and the host-path CSI driver, deploys QuMine and starts a Paper server. Its server manifest accepts the [Minecraft EULA](https://aka.ms/MinecraftEULA), so run it only if you agree to the terms.

You need Docker, `jq` and a registry the cluster can pull from. The current kubeconfig context must match `CONTEXT` (default `orbstack`). `REGISTRY` defaults to `localhost:5001/qumine`, and the test namespace `NS`, which `setup` creates, to `tenant-acme`.

The script looks for [Server](https://github.com/qumine/server) in `../server`, or in `SERVER_DIR`. The test does not need Gateway.

```sh
hack/e2e-csi.sh setup      # snapshot CRDs and controller v8.7.1, csi-driver-host-path v1.19.0 in default,
                           # StorageClass csi-hostpath-sc; the Operator and Server images, make operator-deploy
                           # and server-deploy; the test namespace, location and class e2e-csi
hack/e2e-csi.sh run        # the scenarios below, about 10 minutes
hack/e2e-csi.sh teardown   # deletes the server, its backups and restores, the class and the location
hack/e2e-csi.sh            # all three
```

`run` starts a Paper server, `csi-paper`, on that class. Before each backup it later restores, it writes a marker into the world (`data modify storage qumine:e2e …`):

1. **A live backup** completes. The agent paused and resumed saving, saving is on afterwards, and the marker is in a volume provisioned from the snapshot.
2. **The operator is gone during a pause.** The snapshot controller is held at zero until the pause is answered and the operator is scaled to zero, so the snapshot is cut while the operator is away. About 6 minutes after the pause, the agent's own deadline turns saving back on. Once the operator is back, the backup fails because the agent resumed first.
3. **A restore of the live backup** brings its marker back.
4. **A backup of the stopped volume** completes, and its restore brings its marker back.

`setup` keeps arguments patched into the operator's container, such as `--egress-allow-cidrs`, because the stock Deployment sets none. A failed `run` deletes its server, backups and restores, as the next `run` would. `teardown` leaves the snapshot components installed.
