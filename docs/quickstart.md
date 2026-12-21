# Create your first Minecraft server

Run a Paper server on Kubernetes and connect from Minecraft Java Edition. This example keeps the game inside the cluster. You can join through a local port without configuring DNS or installing QuMine Gateway.

Use a Kubernetes 1.35+ cluster with a default StorageClass, Helm 3.8+ and kubectl. You need permission to install cluster-wide resources. Check the target cluster before installing.

```sh
kubectl config current-context
kubectl get storageclass
```

## 1. Install the operator

Choose one installation method per cluster.

- **From source** — [Build and install the local image](../CONTRIBUTING.md#local-images) with Docker and the chart in this repository.
- **From a release** — [Install the OCI chart with Helm](helm.md#install-on-its-own). Helm selects the latest stable chart and its matching operator image.

Both examples install the controller in `qumine-system`. Check that the deployment reaches **2/2** ready.

```sh
kubectl -n qumine-system rollout status deployment/qumine-operator
kubectl -n qumine-system get deployment qumine-operator
```

## 2. Choose the server images

A runtime catalog maps game versions to images pinned by digest. On a new cluster, install the `default` catalog from the [latest QuMine Server release](https://github.com/qumine/server/releases/latest). If you already manage a catalog named `default`, keep it or review the changes before applying them.

```sh
kubectl apply --server-side -f https://github.com/qumine/server/releases/latest/download/catalog.yaml
```

The server downloads and verifies the selected game on first boot. See [runtime downloads](helm.md#runtime-downloads) to use a shared cache or private registry.

### Create a server class

The `local` class uses the `default` catalog and keeps the server private to the cluster.

```sh
kubectl apply -f - <<'YAML'
apiVersion: qumine.io/v1alpha1
kind: MinecraftServerClass
metadata:
  name: local
spec:
  catalogName: default
YAML
```

## 3. Create a world and join

This example selects the Paper entry with the newest world format and creates a new world. Review the [Minecraft EULA](https://aka.ms/MinecraftEULA) first. Only run it if you accept the terms.

```sh
paper=$(kubectl get minecraftruntimecatalog default \
  -o jsonpath='{range .spec.images[?(@.type=="Paper")]}{.dataVersion}{" "}{.version}{"\n"}{end}' |
  sort -rn | awk 'NR == 1 {print $2}')

kubectl -n default create -f - <<YAML
apiVersion: qumine.io/v1alpha1
kind: MinecraftServer
metadata:
  name: survival
spec:
  className: local
  software:
    type: Paper
    version: "${paper:?No Paper image in the catalog}"
  eula:
    accepted: true
YAML

kubectl -n default get minecraftserver survival --watch
```

Watch for **Provisioning → Starting → Running**. Note the **VERSION** column, then press Ctrl+C to stop the watch and open a local connection.

```sh
kubectl -n default port-forward \
  service/survival 25565:25565
```

Keep the terminal open. In a **Minecraft Java Edition** client that matches that version, choose **Direct Connection** and enter **`localhost:25565`**. If startup stalls, run `kubectl -n default describe minecraftserver survival` to see the reason.

Stopping the port forward closes your local connection. The server keeps running. See [server lifecycle](lifecycle.md) to manage it or [Gateway integration](helm.md#pair-with-qumine-gateway) to let other players join by hostname.
