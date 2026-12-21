# Manage player access

## Set operators and allowlist

For a Java world, verify account identities before granting access. Native Bedrock and Pumpkin do not use these lists. Replace the example names and UUIDs with real values. Inspect `kubectl -n default get minecraftserver survival -o yaml` first. Merge patches replace whole arrays, so include all existing entries you intend to keep.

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

- **Generation.** The operator stamps the access file with the server's `metadata.generation` when the lists in `spec.access` change, and keeps the stamp for any other change (a restart request, a MOTD, a start or stop). `status.access` is written only from a report whose `generation` is that stamp: the agent asserted the current lists. A report from an older generation is held back; the agent has not seen the change yet, or a live apply waits for the next start.
- **A change of `spec.access` clears it.** A `status.access` of another generation than the stamp is removed at the next status write, so nothing copies drift from an older spec onto the new one. It comes back with the agent's first report at the new generation, typically within a minute or two of the change reaching the server.
- **Stopped or asleep.** Without a report, `status.access` stays as last observed: the next start keeps the in-game changes, so it stays true.
- **A restore clears it.** A restore replaces the world, `ops.json`, `whitelist.json` and the agent's state with it, so `status.access` is removed when a restore takes the server (phase `Restoring`), and reports of the agent that ran before or during the restore are not published, also when it answers once more while it stops. It comes back with the first report of the restored server's agent, read as soon as its Pod is ready. A server that stays stopped after the restore has no `status.access` until it starts.
- **Cadence.** The operator reads the agent once a minute and writes `status.access` only when the report's content changed; `observedTime` is when it first read that content.
- **Untrusted input.** The agent runs beside the server's plugins and mods, so its report is display-only: the operator drops entries the API would refuse (UUIDs other than lowercase with dashes, names outside `^\.?[A-Za-z0-9_]+$` or longer than 16, levels outside 1 to 4) and counts them in `invalid`, caps `operatorsAdded` and `playersAdded` at 32 (the rest counted in `moreAdded`), and cuts removals at 64 and 256, the most `spec.access` lists. A report that could not read the files publishes nothing; the previous `status.access` stays.
