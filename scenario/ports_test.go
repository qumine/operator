package scenario

import (
	"fmt"
	"slices"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	gatewayv1alpha1 "github.com/qumine/operator/api/gateway/v1alpha1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/optest"
)

// The API server takes what the operator renders for extra ports and
// Bedrock: a NodePort ports Service whose node ports are the ports' own
// numbers inside the node port range and allocated elsewhere, the Bedrock
// ports on the headless Service, the route's second parent. A node port
// another Service holds is refused, and the cluster allocates one instead.
func TestPortsAndBedrockOnTheAPIServer(t *testing.T) {
	needEnvtest(t)
	t.Parallel()
	cls := unique("ports-class")
	fixtures(t, cls, false)
	update(t, &v1alpha1.MinecraftServerClass{Name: cls}, func(c *v1alpha1.MinecraftServerClass) {
		c.Spec.Exposure.Ports = &v1alpha1.ExposurePorts{Type: corev1.ServiceTypeNodePort}
		c.Spec.Exposure.Gateway.BedrockSectionName = "bedrock"
	})
	// Unique per run: node ports stay allocated across -count runs.
	voice := int32(30100 + runID.Add(1)%1000)
	ports := func(s *v1alpha1.MinecraftServer) {
		s.Spec.Ports = []v1alpha1.ServerPort{
			{Name: "voice", Protocol: v1alpha1.PortProtocolUDP, Port: voice},
			{Name: "high", Protocol: v1alpha1.PortProtocolTCP, Port: 40000},
			{Name: "map", Protocol: v1alpha1.PortProtocolTCP, Port: 40001, AppProtocol: v1alpha1.AppProtocolHTTP},
		}
	}
	first, second := unique("ports"), unique("ports")
	srv := optest.NewServer(first, cls)
	ports(srv)
	srv.Spec.Bedrock = &v1alpha1.Bedrock{}
	mustCreate(t, srv)

	published := func(name string) (map[string]int32, error) {
		s := getServer(t, name)
		if err := optest.ExpectCondition(s, v1alpha1.ServerConditionPortsExposed, metav1.ConditionFalse, v1alpha1.ServerReasonNodePortChanged); err != nil {
			return nil, err
		}
		got := map[string]int32{}
		for _, p := range s.Status.Ports {
			got[p.Name] = p.Port
		}
		if len(got) != 2 || got["high"] == 0 || got["high"] == 40000 {
			return nil, fmt.Errorf("status.ports = %+v", s.Status.Ports)
		}
		return got, nil
	}
	eventually(t, "the ports are published", func() error {
		got, err := published(first)
		if err == nil && got["voice"] != voice {
			err = fmt.Errorf("voice is published on %d, want its own number %d", got["voice"], voice)
		}
		return err
	})

	var svc corev1.Service
	if err := k8s.Get(ctx, optest.Key(first), &svc); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, p := range svc.Spec.Ports {
		names = append(names, p.Name+"/"+string(p.Protocol))
	}
	if !slices.Equal(names, []string{"minecraft/TCP", "bedrock/TCP", "bedrock-rtc/UDP"}) {
		t.Errorf("the headless Service's ports = %v", names)
	}
	var route gatewayv1alpha1.MinecraftRoute
	if err := k8s.Get(ctx, optest.Key(first), &route); err != nil {
		t.Fatal(err)
	}
	if len(route.Spec.ParentRefs) != 2 || route.Spec.BedrockPort == nil || *route.Spec.BedrockPort != 19132 {
		t.Errorf("route = %+v", route.Spec)
	}
	var sts appsv1.StatefulSet
	if err := k8s.Get(ctx, optest.Key(first), &sts); err != nil {
		t.Fatal(err)
	}
	if len(sts.Spec.Template.Spec.Containers) != 2 || sts.Spec.Template.Spec.Containers[1].Name != "geyser" {
		t.Fatal("missing Geyser sidecar")
	}
	env := sts.Spec.Template.Spec.Containers[1].Env
	if !slices.ContainsFunc(env, func(e corev1.EnvVar) bool {
		return e.Name == "GEYSER_BEDROCK_PORT" && e.Value == "19132"
	}) {
		t.Errorf("Geyser's environment: %v", env)
	}

	other := optest.NewServer(second, cls)
	ports(other)
	mustCreate(t, other)
	eventually(t, "a taken node port is allocated by the cluster", func() error {
		got, err := published(second)
		if err == nil && (got["voice"] == voice || got["voice"] == 0) {
			err = fmt.Errorf("voice is published on %d, which the first server holds", got["voice"])
		}
		return err
	})
}
