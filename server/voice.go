package server

import (
	"cmp"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	agentv1 "github.com/qumine/operator/api/agent/v1"
	gateway "github.com/qumine/operator/api/gateway/v1alpha1"
	api "github.com/qumine/operator/api/qumine/v1alpha1"
	"github.com/qumine/operator/resolve"
	"github.com/qumine/operator/workload"
)

// Only health transitions matter to the poller. Registrations and traffic
// can both be zero on a healthy idle world.
type voiceHealth struct{ reported, probe, connected bool }

func voiceReport(v *agentv1.VoiceStatus) voiceHealth {
	if v == nil {
		return voiceHealth{}
	}
	return voiceHealth{reported: true, probe: v.Probe, connected: v.Gateways > 0}
}

func (a agentReading) currentVoice(pod *corev1.Pod, now time.Time) voiceHealth {
	if !workload.Started(pod) || a.session != workload.Session(pod) || now.Sub(a.readAt) >= 2*playersPollPeriod {
		return voiceHealth{}
	}
	return a.voice
}

func (b *statusBuilder) voiceChat() {
	const typ = api.ServerConditionVoiceChatReady
	if !b.srv.Spec.VoiceChat {
		meta.RemoveStatusCondition(&b.next.Conditions, typ)
		return
	}
	set := func(status metav1.ConditionStatus, reason, msg string) { b.setCondition(typ, status, reason, msg) }
	gw := resolve.Gateway(b.obs.class)
	ready := meta.FindStatusCondition(b.next.Conditions, api.ServerConditionReady)
	switch {
	case gw == nil || nativeBedrock(b.srv):
		set(metav1.ConditionFalse, api.ServerReasonUnsupportedExposure, "shared voice requires a Java world with Gateway exposure")
		return
	case ready.Status != metav1.ConditionTrue:
		set(metav1.ConditionFalse, ready.Reason, ready.Message)
		return
	}
	ref := gw.ParentRef
	ref.SectionName = new(voiceSection(gw))
	route := b.obs.route
	if route == nil || route.DeletionTimestamp != nil || route.Spec.VoiceChatPort != voiceBridgePort || !slices.ContainsFunc(route.Spec.ParentRefs, func(r gwapiv1.ParentReference) bool { return matchesListener(r, ref) }) {
		set(metav1.ConditionUnknown, "VoiceRoutePending", "waiting for the route to attach to the configured voice listener")
		return
	}
	for _, p := range route.Status.Parents {
		if string(p.ControllerName) != gateway.ControllerName || !matchesListener(p.ParentRef, ref) {
			continue
		}
		const backend = gateway.RouteConditionVoiceBackendAvailable
		c := meta.FindStatusCondition(p.Conditions, backend)
		if failure := listenerFailure(p.Conditions, route.Generation, backend); failure != nil {
			if failure.Status != metav1.ConditionFalse {
				break
			}
			if failure.Type != string(gwapiv1.RouteConditionResolvedRefs) {
				set(failure.Status, "VoiceListenerRejected", cmp.Or(failure.Message, failure.Reason, "check the voice listener and route references"))
				return
			}
			// ResolvedRefs spans all ports. Only blame the voice backend
			// when its own current condition confirms the failure.
			if c != nil && c.ObservedGeneration == route.Generation && c.Status == metav1.ConditionFalse {
				set(c.Status, "VoiceBackendUnavailable", cmp.Or(failure.Message, c.Message, c.Reason, "check the voice Service ports"))
			} else {
				set(metav1.ConditionUnknown, "VoiceBackendPending", cmp.Or(failure.Message, "check the route's unresolved references"))
			}
			return
		}
		switch {
		case c == nil || c.ObservedGeneration != route.Generation || c.Status == metav1.ConditionUnknown:
			set(metav1.ConditionUnknown, "VoiceBackendPending", "waiting for Gateway to report VoiceBackendAvailable for the current route")
		case c.Status != metav1.ConditionTrue:
			set(metav1.ConditionFalse, "VoiceBackendUnavailable", cmp.Or(c.Message, c.Reason, "check the voice Service ports and ready endpoints"))
		case !b.voice.reported:
			set(metav1.ConditionUnknown, "VoiceTelemetryMissing", "waiting for current voice diagnostics from a compatible runtime")
		case !b.voice.probe:
			set(metav1.ConditionFalse, "VoiceProbeDisconnected", "check the JVM probe and Simple Voice Chat plugin or mod")
		case !b.voice.connected:
			set(metav1.ConditionFalse, "VoiceGatewayDisconnected", "check Gateway connectivity to the private bridge on TCP 24455")
		default:
			set(metav1.ConditionTrue, reasonReady, "the voice listener, backend, probe and Gateway connection are ready")
		}
		return
	}
	set(metav1.ConditionUnknown, "VoiceListenerPending", fmt.Sprintf("check SimpleVoiceChat listener %q and wait for current route conditions", *ref.SectionName))
}
