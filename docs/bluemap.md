# Show a BlueMap

[BlueMap](https://bluemap.bluecolored.de/) draws a 3D map of a Java world and serves it to browsers. Install it as an ordinary [addon](addons.md). It runs inside the game server and can show live player positions.

| Software | BlueMap file |
| --- | --- |
| Paper, Purpur, Folia | Paper plugin |
| Fabric | Fabric mod and [Fabric API](https://modrinth.com/mod/fabric-api) |
| NeoForge | NeoForge mod |
| Forge 1.17.1 and newer | Forge mod. BlueMap 5.31 has no file for 26.4. Older Forge runs on Java 8, and BlueMap needs 11. |
| Leaf | Paper plugin. Not listed by BlueMap, tested with Leaf 1.21.11 and BlueMap 5.16. |
| Quilt | Fabric mod and Fabric API. Not listed by BlueMap, tested with Quilt 26.3 and BlueMap 5.30. |
| Vanilla 26.1.2 and newer | [Built into Operator](#add-a-map-to-vanilla) |
| Pumpkin, native Bedrock | Not available |

**Check the Java version too.** A BlueMap that needs a newer Java keeps the game from starting, and Modrinth lists such files without a warning. BlueMap needs Java 11 from 3.3, 16 from 5.0, 21 from 5.4 and 25 from 5.17. Minecraft 1.17 to 1.20.4 runs on Java 17, so take 5.3 there.

Choose the file for your exact game version from [BlueMap’s downloads](https://modrinth.com/plugin/bluemap/versions).

## Install the plugin

**Read this first.** BlueMap needs textures from the Minecraft client. By setting `accept-download` to `true` you accept [Mojang’s EULA](https://aka.ms/MinecraftEULA), confirm that you own Minecraft: Java Edition and let BlueMap download the client from Mojang. This is separate from the server’s `spec.eula`. Without it, BlueMap draws nothing and its web server stays off.

Merge this fragment into a Paper server manifest. Keep existing entries when you extend a list.

```yaml
spec:
  addons:
    - name: BlueMap
      kind: Plugin
      url: https://cdn.modrinth.com/data/swbUV1cr/versions/wTJt3v7t/bluemap-5.31-paper.jar
      checksum: sha512:ddec861d90aabb375e88d5a646670d1a6a4c823e9c47ead5b973b9b62f4a4401bd23953c410f62c448e0beaf458cb839a268f88f11e17787bb400ca97a3d23f5
  ports:
    - {name: map, protocol: TCP, port: 8100, appProtocol: http}
  configs:
    - path: plugins/BlueMap/core.conf
      format: HOCON
      set:
        - {key: accept-download, value: "true"} # Only if you agree to the terms above
        - {key: data, value: cache/bluemap}
    - path: plugins/BlueMap/webapp.conf
      format: HOCON
      set:
        - {key: webroot, value: cache/bluemap/web}
```

For a mod, use `kind: Mod`, the lowercase name `bluemap` and paths under `config/bluemap/` instead of `plugins/BlueMap/`.

Set both folders **before BlueMap’s first start**. It copies them into the other files it creates and does not move an existing map. If you also manage `webserver.conf`, set the same `webroot` there, or the map answers 404. [Backups](backups.md) skip `cache/`, so the rendered map does not enlarge them. It survives restarts, but a restored world renders its map again. The map still uses space on the world volume.

[Restart the game](lifecycle.md#control-a-world) and follow the log. BlueMap draws explored terrain after the game saves it, so the map of a new world starts almost empty. The first render can take a long time on a large world. It shares CPU and memory with the game and uses one render thread unless you set `render-thread-count` in `core.conf`.

```sh
kubectl -n default logs survival-0 -c server | grep -i bluemap
```

`BlueMap is missing important resources!` means `accept-download` is not `true`.

## Add a map to Vanilla

Vanilla has no plugins, so Operator runs BlueMap in a second container next to the game. This needs Server runtime v0.4.0 or newer. The [same terms](#install-the-plugin) apply.

```yaml
spec:
  software: {type: Vanilla, version: "26.4"}
  blueMap:
    acceptDownload: true # Only if you accept Mojang's EULA and own Java Edition
```

The map starts with the next start. The first start of a world imported with `bootstrap.archive` has no map, because an import needs an empty volume.

This map has **no live player positions**. It updates after the game saves. The container adds a request of 100m CPU and 768 MiB of memory, with limits of one CPU and 1 GiB. It reads the world without write access and keeps the map under `cache/bluemap`, which backups skip. The map can take more space than the world itself, so leave room on the volume. From the first Server runtime after v0.7.0, BlueMap stops drawing when less than 10% or 1 GiB is free. BlueMap downloads the Minecraft client from Mojang directly, not through a download mirror.

```sh
kubectl -n default get minecraftserver survival -o jsonpath='{.status.conditions[?(@.type=="BlueMapReady")]}'
```

`BlueMapReady` reports the map separately, so a broken map never keeps players out. The operator checks about once a minute. For `BlueMapUnavailable`, read `kubectl -n default logs survival-0 -c bluemap`. `RestartRequired` means the map starts with the next start.

Port 8100 is named `map` and needs no `spec.ports` entry. Open or publish it as below.

## Open the map privately

Forward the port from the running Pod, then open `http://127.0.0.1:8100`.

```sh
kubectl -n default port-forward --address 127.0.0.1 pod/survival-0 8100:8100
```

The [management proxy](proxy.md#http-forwarding-and-tls) also serves the port at `servers/survival/http/map/`. It needs a Kubernetes token on every request, so use it from a dashboard rather than directly in a browser.

## Publish the map

**A public map shows every explored area, including bases, and live player positions.** With the plugin or mod, hide players by setting `live-player-markers` to `false` in `plugins/BlueMap/plugin.conf`. Add access control to your web route if the map is not for everyone.

QuMine never publishes HTTP ports. Create a Service, and a NetworkPolicy that admits your Ingress controller. Replace `ingress-nginx` with its namespace.

```yaml
apiVersion: v1
kind: Service
metadata: {name: survival-map, namespace: default}
spec:
  selector: {qumine.io/server-name: survival, app.kubernetes.io/component: server}
  ports: [{name: http, port: 80, targetPort: 8100}]
---
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata: {name: survival-map, namespace: default}
spec:
  podSelector: {matchLabels: {qumine.io/server-name: survival, app.kubernetes.io/component: server}}
  policyTypes: [Ingress]
  ingress:
    - from: [{namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: ingress-nginx}}}]
      ports: [{protocol: TCP, port: 8100}]
```

Point an HTTPS Ingress or HTTPRoute at the `survival-map` Service. You own both objects. Delete them when you retire the map or the server.

## Sleep, statistics and removal

- The map's port is offline while the world sleeps or is stopped. Opening it does not wake the world or keep it awake.
- The drawn map stays on the volume, so a dashboard can still show it. The [file proxy](proxy.md#endpoint-reference) serves its files without starting the game, from `cache/bluemap/web` on Vanilla or the `webroot` you set. Tiles and `textures.json` are stored with `.gz` added to their names, so answer them with `Content-Encoding: gzip`. Live players and markers are not available.
- The plugin and mod report their version and the game version to BlueMap’s author. Set `metrics` to `false` in `core.conf` to turn this off. Operator’s Vanilla map does not report.
- To remove BlueMap, delete its addon, port and configs or `spec.blueMap`, restart the game and remove `cache/bluemap` through the [file proxy](proxy.md#endpoint-reference). The world itself is not changed.
