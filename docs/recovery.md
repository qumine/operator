# Recover a software version and its world

For a data-only replacement follow [restore](restore.md). A successful switch normally deletes the previous PVC. Verify an independent copy before proceeding. This procedure needs an initialized world and [working backup storage](backups.md) for its mandatory safety backup.

Keep the selected software and managed content for each revision. The Operator records the last ready selection on the persistent volume. Backups carry `status.runtime` and `status.contentSHA256`. The fingerprint covers the software request, addon names, kinds and checksums, pack sources and exclusions, and ordered Bedrock packs. The digest exposes no download URLs. An archive alone cannot reconstruct an unrecorded manifest.

A backup with `status.unready` was captured after an upgrade began but before it became playable. Prefer the last working version named in `status.upgrade.backup`. A legacy backup without a content fingerprint still supports a conventional MinecraftRestore.

To recover an initialized server, submit the matching `spec.software`, `spec.addons`, `spec.modpack` and `spec.bedrockPacks` together with a new request. For example, the following fragment assumes the server already has the saved content fields. Replace the example name and UID with those of the completed backup belonging to this server.

```yaml
spec:
  recovery:
    name: restore-survival-01
    backup:
      name: survival-update-0123456789
      uid: 41b85919-6a09-4313-a7b9-cf64e808a35e
```

For an install that needs a fresh world, use `newWorld: true` in place of `backup`. Keep the name and target unchanged while recovery is active. The Operator checks the candidate without the data volume, then requests a MinecraftRestore with a mandatory safety backup. It stages data in a new claim and checks the runtime and content again before the switch. A failed check leaves the original claim in place. The runtime must still be authorized in the class catalog, and the required sources must be available.

Wait for `status.recovery.name` to match the request. After `Completed`, clear `spec.recovery` while keeping the restored selection. After `Failed`, read the message and revert the proposed software and content together with the request, or submit a corrected request with a fresh name. The recovery result describes the volume switch. Wait for `Running` and the relevant route before inviting players.
