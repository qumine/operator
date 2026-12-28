# Recover a software version and its world

Use this to go back to an earlier software version together with a world that fits it. To replace only the world, follow [restore](restore.md). You need an initialized world and [working backup storage](backups.md) for the mandatory safety backup. A successful switch normally deletes the previous PVC, so verify an independent copy first.

Save the manifest with the software and managed content of each revision. A backup records `status.runtime` and `status.contentSHA256`, but you cannot rebuild an unsaved manifest from it. The fingerprint covers the software request, addon names, kinds and checksums, pack sources and exclusions, and ordered Bedrock packs.

A backup with `status.unready` was captured after an upgrade began but before it became playable. Prefer the last working version named in `status.upgrade.backup`. Older backups without a content fingerprint still work with an ordinary MinecraftRestore.

Submit the matching `spec.software`, `spec.addons`, `spec.modpack` and `spec.bedrockPacks` together with a new recovery request. This fragment assumes the server already has the saved content fields. Use the name and UID of a completed backup of this server.

```yaml
spec:
  recovery:
    name: restore-survival-01
    backup:
      name: survival-update-0123456789
      uid: 41b85919-6a09-4313-a7b9-cf64e808a35e
```

To start with a fresh world, use `newWorld: true` in place of `backup`. The class catalog must still authorize the runtime, and its sources must be available.

The operator checks the candidate without the data volume, then requests a MinecraftRestore with a safety backup. It fills a new claim and checks the runtime and content again before the switch. A failed check leaves the original claim in place. Keep the name and target unchanged while recovery is active.

Wait for `status.recovery.name` to match the request, then for its phase.

- **`Completed`:** clear `spec.recovery` and keep the restored selection. This only confirms the volume switch, so wait for `Running` and the route before you invite players.
- **`Failed`:** read the message. Revert the proposed software and content together with the request, or submit a corrected request under a new name.
