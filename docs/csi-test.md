# CSI end-to-end test

Run `hack/e2e-csi.sh` only on a disposable single-node cluster. It installs snapshot controllers and the host-path CSI driver, deploys QuMine and starts a Paper server. The test accepts the [Minecraft EULA](https://aka.ms/MinecraftEULA) in the server manifest. Run it only if you accept those terms.

Use Docker, `jq` and a registry the cluster can pull from. Check the current kubeconfig context before running the script. It must match `CONTEXT` (default `orbstack`). The registry defaults to `localhost:5001/qumine` and the test namespace to `tenant-acme`, which `setup` creates. Override them with `REGISTRY` and `NS`.

The script looks for [Server](https://github.com/qumine/server) in `../server`. Set `SERVER_DIR` to use another path. The test does not need Gateway.

```sh
hack/e2e-csi.sh setup      # snapshot CRDs and controller v8.7.1, csi-driver-host-path v1.19.0 in default,
                           # StorageClass csi-hostpath-sc; the Operator and Server images, make operator-deploy
                           # and server-deploy; the test namespace, location and class e2e-csi
hack/e2e-csi.sh run        # the scenarios below, about 10 minutes
hack/e2e-csi.sh teardown   # deletes the server, its backups and restores, the class and the location
hack/e2e-csi.sh            # all three
```

`run` starts a Paper server, `csi-paper`, on that class. Before each backup it later restores, it writes a marker into the world (`data modify storage qumine:e2e …`), which is saved with it:

1. **A live backup** completes. The agent paused and resumed saving, saving is on afterwards, and the marker is in a volume provisioned from the snapshot.
2. **The operator is gone during a pause.** The snapshot controller is held at zero until the pause is answered and the operator is scaled to zero, so the snapshot is cut while the operator is away. About 6 minutes after the pause, the agent's own deadline turns saving back on. Once the operator is back, the backup fails because the agent resumed first.
3. **A restore of the live backup** brings its marker back.
4. **A backup of the stopped volume** completes, and its restore brings its marker back.

`setup`'s `make operator-deploy` keeps arguments patched into the operator's container, such as `--egress-allow-cidrs`, because the stock Deployment sets none. It also checks that the cluster drops a namespace that an overlay's kustomize stamps on the backup-trigger policy and its binding. A `run` that fails deletes its server, backups and restores, as the next `run` would. `teardown` leaves the snapshot components installed.
