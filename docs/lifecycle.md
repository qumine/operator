# Server lifecycle

Read `MinecraftServer.status.phase` for a short label. Read the conditions for decisions and show their messages when a transition takes time. A client that polls can miss short phases. A new object can have no status until the operator observes it.

| Request | Normal sequence |
|---|---|
| Create a server with a valid configuration | Provisioning → Starting → Running |
| Join an idle server or request a wake | Sleeping → Provisioning → Starting → Running |
| Start a stopped server | Stopped → Provisioning → Starting → Running |

See [how to stop and restart a server](quickstart.md#stop-and-restart-the-world) or [recover a saved world](restore.md).

## What the phases mean

- **Pending** covers a blocked initial configuration or a pending bootstrap restore. Check Accepted and DataInitialized. A valid creation can go straight to Provisioning.
- **Provisioning** begins when the operator prepares an accepted start. It covers allocating or reusing storage, preparing configuration, waiting for a node and pulling the image. The operator also uses it when a backup, the file manager or a required Bedrock load balancer address delays a start at zero replicas. Ready is false. Progressing is true and its message explains the wait.
- **Starting** begins when the server container runs. The agent may still be installing addons or starting Java. A retry in the same Pod retains the startup diagnostics.
- **Running** means the Pod is ready. The agent checks Minecraft with a local status ping. Check Routable separately for the public address and BedrockPublished for Bedrock.
- **Stopping** covers the interval between scaling down and the Pod disappearing. A server draining for sleep first reports Progressing with reason GoingToSleep.
- **Sleeping** has no game Pod and permits wake-on-join. **Stopped** has no game Pod and requires a start.
- **Restoring** takes precedence during a restore. **Failed** reports repeated startup crashes. Inspect Ready and lastTermination for the cause.

A provisioning update is visible before the volume and workload are applied. It does not advance the applied generation or consume a wake request. A server can be Routable before it is ready, as the gateway can already display its startup message. Existing routes use the starting response for both Provisioning and Starting.

## Volume use

`VolumeHeld` is independent of the phase. Opening files on a sleeping server keeps it asleep. A join during file access changes the phase to Provisioning while the operator removes the files Pod. A terminating files Pod still holds the volume.

| VolumeHeld | Reason | Meaning |
|---|---|---|
| True | FileManager | The file manager's dedicated Pod has the volume. |
| True | Backup | A backup is capturing the stopped volume. An online agent backup does not claim it. A snapshot releases it at the cut. |
| True | Restore | A restore has reserved the server's data. |
| False | Released | No auxiliary operation currently claims the volume. Minecraft itself may be using it. |

A restore or offline backup takes precedence while a files Pod is being removed. If an older operator has not reported the condition, its value is unknown. Always use the operator's file and backup APIs for access. A status read cannot grant a lock.

## Versioned recovery

Keep the selected software and managed content for each revision. The Operator records the last ready selection on the persistent volume. Backups carry `status.runtime` and `status.contentSHA256`. The fingerprint covers the software request, addon names, kinds and checksums, pack sources and exclusions, and ordered Bedrock packs. The digest exposes no download URLs. A client can use `resolve.RequestedContentSHA256` to index its own manifests. An archive alone cannot reconstruct an unrecorded manifest.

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

## Upgrade

Update consumers to recognize Provisioning alongside Starting. Install all updated CRDs before the new controller, including for Helm upgrades. Keep the expanded schemas in place until all recovery requests are finished and cleared.

```sh
kubectl apply --server-side -f charts/operator/crds/
kubectl get minecraftservers -A --watch
```

An older CRD rejects the new phase. For a rollback, keep the expanded schema until no stored object uses Provisioning.
