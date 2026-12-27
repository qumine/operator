# Manage player access

## Set operators and allowlist

For a Java or Pumpkin world, verify account identities before granting access. Bedrock Dedicated Server has [lists of its own](#bedrock-dedicated-server). Replace the example names and UUIDs with real values. Inspect `kubectl -n default get minecraftserver survival -o yaml` first. Merge patches replace whole arrays, so include all existing entries you intend to keep.

Save this patch as `access.yaml`.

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

Operators can always join. Pick the lowest useful level (1–4, default 4). Operators need canonical lowercase UUIDs. Pin allowlist UUIDs too when possible. Enforcement defaults on and can kick online players when lists reload.

## Add or remove a player

Append `- {name: Robin}` under `players` and reapply the patch. For a Java name alone the agent resolves the account once. To revoke access, remove the entry from both lists where present and reapply. Use `operators: []` or `players: []` to clear the last entry. Keep `enabled: true` to restrict joins. Check the result in game.

With [Floodgate](bedrock.md#bedrock-players-on-java), use the mapped name and UUID from the authenticated account, for example `{name: ".River", uuid: 33333333-4444-5555-8666-777777777777}`. Include the leading dot in the 16-character limit.

## Review in-game differences

Players with permission can change operator roles and the allowlist in game with `/op`, `/deop` and `/whitelist`. The runtime keeps those changes until you edit the lists in `spec.access`.

The agent compares `ops.json`, `whitelist.json` and the `white-list` property with the last settings it applied. Review the differences in `status.access` before copying changes you want to keep into `spec.access`.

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

- **A change to `spec.access` clears the report.** `status.access` appears only when the agent has applied the current lists. It usually returns within a minute or two, or after the next start if a live change has to wait for one.
- **Stopped or asleep.** The last report stays. The next start keeps the in-game changes, so it stays true.
- **A restore clears it.** A restore replaces `ops.json` and `whitelist.json` with the world. The report returns once the restored server's Pod is ready. A server that stays stopped after the restore has no `status.access` until it starts.
- **Once a minute.** The operator reads the agent every minute and writes `status.access` only when the report's content changed. `observedTime` is when it first read that content.
- **Display only.** The agent runs beside the server's plugins and mods, so do not trust its report blindly. Entries with a UUID, name or level the API would refuse are left out and counted in `invalid`. Each list of additions holds at most 32 entries, and `moreAdded` counts the rest. Removals stop at 64 operators and 256 players, the most `spec.access` can list. If the agent could not read the files, the previous report stays.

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

- **Names** must match exactly, capitals included. An allowlist entry with a name alone belongs to the first player who joins under it, and follows that account through a rename. Set the `xuid` too when you know it.
- **Operators** need an XUID, which appears in `status.bedrockAccess` and in the proxy's stats once the player has joined. They are always on the allowlist. An operator you remove gets the server's default role.
- **Losing access** kicks a player who is online. Bedrock logs nothing about a refused join.
- **Without `spec.bedrockAccess`** the server's own files stay as they are. Once set, only entries it added are removed again. `allowlist` replaces the `allow-list` property.

`status.bedrockAccess` lists the operators and the allowlist the server really has, in-game changes included. `applied` is `true` once the server took over the current `spec.bedrockAccess`. The report stays while the server sleeps, and a restore clears it.
