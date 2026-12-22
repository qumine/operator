# Install addons and modpacks

Start with a compatible [runtime](software.md). Use trusted, version-matched downloads. Plugins and mods can read world data and run code. Compare publisher hashes with `shasum -a 256 filename.jar` and replace the illustrative URLs and checksums below. Use `sha256:` or `sha512:` followed by lowercase hex. Keep a [backup](restore.md) and the previous manifest.

## Install a plugin

Merge this fragment into a Paper server manifest. Keep the entire list when replacing arrays. Each name becomes a file stem. Use `Plugin` for Paper, Purpur, Leaf or compatible Folia plugins, `Mod` with lowercase names for Fabric, Quilt, Forge or NeoForge, or `Datapack` for a data pack. For a map in the browser, follow the [BlueMap guide](bluemap.md).

```yaml
spec:
  addons:
    - name: example
      kind: Plugin
      url: https://plugins.example.org/example.jar
      checksum: sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
```

## Install a Modrinth pack

Use a new compatible world. Set the exact game and loader family from the pack. Check the catalog permits the loader. Use a server-compatible `.mrpack` or follow [Server ZIP imports](software.md#server-zip-imports) for self-contained distributions.

```yaml
spec:
  software: {type: Fabric, version: "1.21.1"}
  modpack:
    url: https://packs.example.org/example.mrpack
    checksum: sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
```

Apply the full manifest, inspect `UpdatePending` and [check content](software.md#content-upgrades) before requesting a restart. Check `Ready` and `status.runtime`, then test a client with matching mods. To update, change source and checksum together. Remove the entry or `modpack` to uninstall. Keep previous files available for [recovery](recovery.md). See [pack layout and exclusions](https://server.qumine.io/docs/content/).
