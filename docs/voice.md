# Share Simple Voice Chat

Start with a working [Java hostname](gateway.md), current CRDs and a runtime with the JVM probe. Install a matching Simple Voice Chat [plugin or mod](addons.md) and client mod. Merge `voiceChat.enabled: true` into the Gateway chart values, preserve the namespace selector and upgrade Gateway. Keep the listener named `voice`. Allow public UDP 24454 and preserve the source address and port.

Set these properties in the plugin or mod’s server configuration, replacing the example hostname.

```properties
port=24454
bind_address=127.0.0.1
voice_host=play.example.org:24454
```

```sh
kubectl -n default patch minecraftserver public-world --type=merge -p '{"spec":{"voiceChat":true}}'
```

[Restart the game](lifecycle.md#control-a-world) to load the plugin settings. The operator adds the route parent and a private TCP/UDP 24455 bridge. Keep both ports out of `spec.ports`. Restrict bridge access to trusted Gateway Pods on an isolated network. The control stream has no TLS.

Join with two clients and check [voice diagnostics](stats.md#voice-diagnostics) for traffic in both directions. Voice alone cannot wake the game or keep it awake. For dedicated UDP or rollback, leave `voiceChat` off and follow [Gateway voice guidance](https://gateway.qumine.io/docs/voice/).
