# Install addons and modpacks

Choose downloads that match your [runtime](software.md) and version, from sources you trust. Plugins and mods can read world data and run code. Keep a [backup](restore.md) and the previous manifest.

The URLs and checksums below are placeholders. Compare the publisher's checksum with `shasum -a 256 filename.jar` or `shasum -a 512 filename.jar`, then write it in lowercase after `sha256:` or `sha512:`.

## Install a plugin

Merge this fragment into a Paper server manifest. When you patch an array, include its existing entries. Each `name` is the file name without `.jar` or `.zip`. For a map in the browser, follow the [BlueMap guide](bluemap.md).

| `kind` | Use it for |
| --- | --- |
| `Plugin` | Paper, Purpur, Leaf and compatible Folia plugins |
| `Mod` | Fabric, Quilt, Forge and NeoForge mods. Names are lowercase. |
| `Datapack` | Data packs |

```yaml
spec:
  addons:
    - name: example
      kind: Plugin
      url: https://plugins.example.org/example.jar
      checksum: sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
```

## Install a Modrinth pack

Start with a new world. Set the exact game and loader family from the pack and check that the catalog permits the loader. The `.mrpack` must work on a server. For self-contained server ZIPs, follow [Server ZIP imports](software.md#server-zip-imports).

```yaml
spec:
  software: {type: Fabric, version: "1.21.1"}
  modpack:
    url: https://packs.example.org/example.mrpack
    checksum: sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
```

Apply the full manifest and [check `UpdatePending`](software.md#content-upgrades) before you request a restart. Once the server is `Ready`, check `status.runtime` and join with a client that has matching mods.

To update an addon or pack, change its source and checksum together. To uninstall it, remove the entry or `modpack`. Keep previous files available for [recovery](recovery.md). See [pack layout and exclusions](https://server.qumine.io/docs/content/).
