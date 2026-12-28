# Manage player access

## Set operators and allowlist

On a Java or Pumpkin world, `spec.access` lists operators and allowed players. Bedrock Dedicated Server has [lists of its own](#bedrock-dedicated-server). Replace the example names and UUIDs with accounts you have verified.

A merge patch replaces whole lists, so check `kubectl -n default get minecraftserver survival -o yaml` first and include every entry you want to keep. Save this as `access.yaml`.

```yaml
spec:
  access:
    operators:
      - {name: Alex, uuid: 11111111-2222-4333-8444-555555555555, level: 2}
    allowlist:
      enabled: true
      enforce: true
      players:
        - {name: Sam, uuid: 22222222-3333-4444-8555-666666666666}
```

```sh
kubectl -n default patch minecraftserver survival --type=merge --patch-file access.yaml
```

Operators can always join. Give them the lowest level that does the job (1–4, default 4). Each needs a canonical lowercase UUID. Set UUIDs for allowlisted players too when you can. With `enforce`, which is on by default, reloading the list can kick online players.

## Add or remove a player

Append `- {name: Robin}` under `players` and apply the patch again. For a Java name alone, the agent resolves the account once. To revoke access, remove the player from both lists and apply it again. `operators: []` or `players: []` clears the last entry. Keep `enabled: true` to restrict joins. Check the result in game.

With [Floodgate](bedrock.md#bedrock-players-on-java), use the mapped name and UUID from the authenticated account, for example `{name: ".River", uuid: 33333333-4444-5555-8666-777777777777}`. Include the leading dot in the 16-character limit.

## Review in-game differences

Players with permission can change operators and the allowlist in game with `/op`, `/deop` and `/whitelist`. The runtime keeps those changes until you edit the lists in `spec.access`.

`status.access` shows how the server differs from the settings the agent last applied. The agent compares `ops.json`, `whitelist.json` and the `white-list` property. To keep a change, copy it into `spec.access`.

```yaml
status:
  access:
    generation: 7              # the access generation the agent asserted
    observedTime: "2026-12-15T10:00:00Z"
    operatorsAdded:            # on the server, not in spec.access (or at another level or bypassesPlayerLimit)
      - {uuid: 11111111-2222-4333-8444-555555555555, name: Alice, level: 2}
    operatorsRemoved:          # in spec.access, no longer operators on the server
      - {uuid: 22222222-3333-4444-8555-666666666666, name: Bob}
    playersAdded: []
    playersRemoved: []
    allowlistEnabled: false    # only when it differs from spec.access.allowlist.enabled
    moreAdded: 0               # additions left out beyond 32 per list
    invalid: 0                 # entries left out for a UUID, name or level the API refuses
```

Empty lists mean the server matches `spec.access`. No `status.access` means there is no report for the current `spec.access` yet.

## When it is written

- **A change to `spec.access` clears the report.** It returns once the agent has applied the current lists, usually within a minute or two. If a live change has to wait for a start, it returns after that start.
- **Stopped or asleep.** The last report stays.
- **A restore clears it**, because it replaces `ops.json` and `whitelist.json` with the world. It returns once the restored server is ready.
- **The operator reads the agent once a minute.** `observedTime` is when it first read the current content.
- **Display only.** Plugins and mods can influence the report, so do not rely on it for security. `invalid` counts entries left out because the API would refuse their UUID, name or level. Each list of additions holds at most 32 entries, and `moreAdded` counts the rest. Removals stop at 64 operators and 256 players, the most `spec.access` can list.

## Before Minecraft 1.7.6

The game keeps names only, in `ops.txt` and `white-list.txt`.

- **An operator has every permission.** Only level 4 makes a player an operator. A lower level grants nothing.
- **Whoever has the name has the access.** If a player changes their name, remove the old entry, because another account can take the name. The agent checks an operator's name against the UUID only when the lists change.
- `status.access` can't list a player added in game whose UUID the agent doesn't know. It counts them in `invalid`.

## Bedrock Dedicated Server

Bedrock knows players by Xbox ID (XUID), so a server with `spec.software.type: Bedrock` uses `spec.bedrockAccess`. It needs QuMine Server v0.8.0 or later. An older runtime ignores it.

```yaml
spec:
  bedrockAccess:
    operators:
      - {xuid: "2535400000000001", name: Good Player}
    allowlist:
      enabled: true
      players:
        - {name: Another Player}
```

- **Names** must match exactly, capitals included. A name alone belongs to the first player who joins under it, even after a rename. Set the `xuid` too when you know it.
- **Operators** need an XUID, which appears in `status.bedrockAccess` and in the proxy's stats once the player has joined. They are always on the allowlist. An operator you remove gets the server's default role.
- **Losing access** kicks a player who is online. Bedrock logs nothing about a refused join.
- **Without `spec.bedrockAccess`** the server's own files stay as they are. Once it is set, only entries that came from it are removed again. `allowlist` replaces the `allow-list` property.

`status.bedrockAccess` lists the operators and allowlist the server has, in-game changes included. `applied` is `true` once the server took over the current `spec.bedrockAccess`. The report stays while the server sleeps, and a restore clears it.
