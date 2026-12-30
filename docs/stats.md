# Server stats through the proxy

The proxy serves live stats for one server. For history, sample it over time or [scrape the game servers](monitoring.md#scrape-game-servers).

```
GET /v1/namespaces/{ns}/servers/{name}/stats        get minecraftservers/stats
```

The built-in `view`, `edit` and `admin` roles all include this permission, and the response can contain player names. Review [effective access](proxy.md#effective-access) before you share or cache responses.

The [authenticated example](proxy.md#read-one-servers-stats) uses a short-lived token and a Role that grants access to the stats of `default/survival`. In the response, check `state` first, then the timestamps on individual measurements.

## Responses

| Status | When | Body |
|---|---|---|
| 200 | The server's own Pod runs its server container | The agent's status (`agent/v1` `Status`), display fields only (below) |
| 409 | The server has no Pod, or its Pod is pending, terminating or has no running server container, as in a crash loop. A files Pod is never asked. | `{"error":"not_running","message":"the server is not running"}` |
| 401, 403 | No valid bearer token, or no `get` on `minecraftservers/stats` | `{"message":…}` |
| 404 | No such server | `{"message":…}` |
| 500 | The agent did not answer within 5 seconds, or failed. The operator's log has the details. | `{"message":"internal error; the operator logged the details"}` |

The 200 body has `state`, `players`, `ticks`, `roster`, `dataUsedBytes`, `startedAt`, `resources`, `voice` and `installation`.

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

- `ticks` is optional. TPS is completed ticks per second. MSPT is the mean work per tick and is absent on native Bedrock. Folia measures the global tick only. Treat missing measurements as gaps.
- `roster` is optional. When `complete` is false the game supplied only a sample. On Bedrock Dedicated Server, `roster.xuids` maps names to Xbox IDs. The proxy does not store roster samples or tick windows.

- `resources` is absent when the node has no cgroup v2 or the server runs an agent older than this field. Show it as not available, not as an error.
- `cpuMillis` is the average over the agent's last ~10 seconds, 0 until it has two readings. For an exact average over a longer interval, take the difference of two `cpuUsageMicros` readings with the same `session`. A new session means the container restarted and the counter started again.
- `cpuLimitMillis` and `memoryLimitBytes` are absent without a limit. CPU use can then exceed the request.
- `memoryBytes` is the container's working set, without the inactive file cache. It includes the agent and JVM memory outside the heap.
- `heap.maxBytes` is the [heap limit](software.md#java-heap-sizing) when available, and `heap.usedBytes` the usage after the last garbage collection. `heap` is absent until the first collection, or when the agent does not recognize the GC log.

## Installation progress

`installation` is optional and describes the current boot. During startup, `phase` and `phaseStartedAt` tell content checks, cache verification, downloads, installation and starting the game apart. After the first successful ping the phase stays `Ready`, so check `state` for current health.

A warm start reports `cache: verified`, `source: cache` and zero `downloads` and `downloadBytes`. Cold starts distinguish direct and mirrored transfers. The counters cover only verified game files the agent downloads, not image pulls, mods or third-party installer traffic. See [all fields and timing boundaries](https://server.qumine.io/docs/status/#installation-diagnostics).

## Questions before the world opens

Forge before Minecraft 1.14, and mods for it, can ask in the console before a world is opened, for example whether blocks of a mod that is gone may be removed. The server then waits without end, with phase `Starting`. Meanwhile `question` has the text as `message`, the number of lines left out as `moreLines`, and `askedAt`. Nobody answers for you: send `fml confirm` or `fml cancel` to the console, or stop the server to leave the world as it is. A mod can print the same text, so use this for display only. It needs a Server release with [this field](https://server.qumine.io/docs/status/#questions-before-the-world-opens).

## Trust

The agent shares its Pod with plugin and mod code, so treat these stats as untrusted and never use them for billing.

If your tool samples many servers, limit its concurrency and cache what several viewers ask for.

## Voice diagnostics

With a shared voice bridge, the optional `voice` object reports `probe`, `gateways`, `registrations`, `flows` and `bidirectional`. A registration is a routing ID and does not prove that someone is speaking. Up to 32 sampled `sessions` include a boot-local number, `toPlugin` and `fromPlugin` packet counters and `handoffs`. They contain no client address, UUID, audio or registration capability, and never affect sleep or authentication.
