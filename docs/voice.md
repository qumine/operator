# Share Simple Voice Chat

Start with a working [Java hostname](gateway.md), current CRDs and a runtime with the JVM probe. Install a matching Simple Voice Chat [plugin or mod](addons.md) and client mod. Merge `voiceChat.enabled: true` into the Gateway chart values, preserve the namespace selector and upgrade Gateway. The class defaults to listener `voice`. For another name, set `spec.exposure.gateway.voiceSectionName` on the MinecraftServerClass to the SimpleVoiceChat listener on the same Gateway. Allow public UDP 24454 and preserve the source address and port.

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

## Check the bridge

```sh
kubectl -n default get minecraftserver public-world -o jsonpath='{.status.conditions[?(@.type=="VoiceChatReady")]}'
```

`VoiceChatReady=True` means Gateway accepted and programmed the listener, the voice backend is available and the current runtime reports a connected probe and Gateway. An idle server can have zero registrations. A sleeping world reports `False` with reason `Sleeping`. Disabling shared voice removes the condition. Voice failures leave Java readiness and addresses unchanged.

For `Unknown`, check the route’s current parent conditions and whether the runtime reports voice diagnostics. Missing or stale reports cannot confirm readiness. For `VoiceProbeDisconnected`, check the JVM probe and plugin. For `VoiceGatewayDisconnected`, check Gateway access to TCP 24455. For listener or backend errors, inspect the named listener and the Service’s voice ports and endpoints.

Join with two clients and check [voice diagnostics](stats.md#voice-diagnostics) for traffic in both directions. Voice alone cannot wake the game or keep it awake. For dedicated UDP or rollback, leave `voiceChat` off and follow [Gateway voice guidance](https://gateway.qumine.io/docs/voice/).
