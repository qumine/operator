# Server stats through the proxy

Sample the proxy for live time series. The operator records selected observations such as player counts separately in server status.

```
GET /v1/namespaces/{ns}/servers/{name}/stats        get minecraftservers/stats
```

Access is ordinary RBAC on the subresource, like the proxy's other routes. `get minecraftservers/stats` is in `qumine-proxy` (aggregated into `edit` and `admin`) and in `qumine-view` (aggregated into `view`). This exposes more than `kubectl top`, including potential player names, roster samples, tick performance, installation and voice diagnostics. Review inherited grants before sharing access or caching responses.

Follow the [authenticated quickstart request](proxy.md#read-one-servers-stats) to query `default/survival` with a short-lived, single-server credential and the managed CA. Use the Service hostname even through a port forward. Check `state` first, then the timestamps on individual measurements.

## Responses

| Status | When | Body |
|---|---|---|
| 200 | The server's own Pod runs its server container | The agent's status (`agent/v1` `Status`), display fields only (below) |
| 409 | No Pod of the server, or one that is pending, terminating or whose server container does not run (a crash loop, say). A files Pod is never asked: its numbers would be the files Pod's | `{"error":"not_running","message":"the server is not running"}` |
| 401, 403 | No valid bearer token, or no `get` on `minecraftservers/stats` | `{"message":…}` |
| 404 | No such server | `{"message":…}` |
| 500 | The agent did not answer within 5 seconds, or failed | `{"message":"internal error; the operator logged the details"}`; the details are in the operator's log |

The 200 body passes `state`, `players`, `ticks`, `roster`, `dataUsedBytes`, `startedAt`, `resources`, `voice` and `installation`. The agent's access report is the operator's input to `status.access` and does not pass, nor does any field the agent gains later until the proxy adds it.

```json
{
  "state": "Running",
  "players": {"online": 3, "max": 20},
  "ticks": {"at": "2026-12-15T10:00:00Z", "tps": 19.9, "mspt": 8.5},
  "roster": {"names": ["Alex", "Sam", "Robin"], "complete": true},
  "dataUsedBytes": 1073741824,
  "startedAt": "2026-12-15T09:00:00Z",
  "resources": {
    "at": "2026-12-15T10:00:00Z",
    "session": "4f1c…",
    "cpuUsageMicros": 123456789,
    "cpuMillis": 850,
    "cpuLimitMillis": 2000,
    "memoryBytes": 3221225472,
    "memoryLimitBytes": 4294967296,
    "heap": {"usedBytes": 1073741824, "maxBytes": 3221225472, "at": "2026-12-15T10:00:00Z"}
  }
}
```

- `ticks` is optional. TPS measures completed ticks per second. MSPT measures mean work per tick and is absent on native Bedrock. Folia measures the global tick only. Treat missing measurements as gaps.
- `roster` is optional. When `complete` is false the game supplied only a sample. On Bedrock Dedicated Server, `roster.xuids` maps names to Xbox IDs. The proxy does not persist roster samples or tick windows. The separate access lists and drift reports can contain names. Sleeping, wake decisions and readiness are unchanged.

- `resources` is absent when the node has no cgroup v2, or the server runs an agent older than this field. Treat that as "not available", not as an error.
- `cpuMillis` is the average over the agent's last ~10 seconds, 0 until it has two readings. For an exact average over a longer interval, take the difference of two `cpuUsageMicros` readings with the same `session` (a new session means the container restarted and the counter started again).
- `cpuLimitMillis` and `memoryLimitBytes` are absent without a limit, so CPU use can pass the request ("bursting").
- `memoryBytes` is the container's working set (memory in use without the inactive file cache). It includes the agent and JVM memory outside the heap. `heap.maxBytes` reports the [heap limit](software.md#java-heap-sizing) when available. `heap.usedBytes` reports usage after the last garbage collection. The JVM can grow the heap as needed. `heap` is absent until the first collection, or when the agent does not recognize the GC log.

## Installation progress

`installation` is optional and describes the current boot. During startup, use `phase` and `phaseStartedAt` to distinguish content checks, cache verification, downloads, installation and starting the game. Once the first ping succeeds the phase stays `Ready`. Check `state` for current server health.

A warm start reports `cache: verified`, `source: cache` and zero `downloads` and `downloadBytes`. Cold starts distinguish direct and mirrored transfers. The counters cover only verified game files the agent downloads. They omit image pulls, mods and third-party installer traffic. Mirror hits and misses require an explicit cache response header. See [all fields and timing boundaries](https://server.qumine.io/docs/status/#installation-diagnostics).

## Trust

The agent shares its Pod with plugin and mod code, so treat these stats as untrusted and never use them for billing. The operator separately polls the agent for [players who can delay idle sleep](lifecycle.md#control-a-world).

Every request costs a TokenReview and a SubjectAccessReview. A tool that samples many servers should bound its concurrency and cache what several viewers ask for.

## Voice diagnostics

With a shared voice bridge, the optional `voice` object reports `probe`, `gateways`, `registrations`, `flows` and `bidirectional`. A registration is a routing ID, not proof that someone is speaking. Up to 32 sampled `sessions` include a boot-local number, `toPlugin` and `fromPlugin` packet counters and `handoffs`. No client address, UUID, audio or registration capability is included. Samples may rotate. These figures never drive sleep or authentication.
