package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	agentv1 "github.com/qumine/operator/api/agent/v1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
	runtimev1 "github.com/qumine/operator/api/runtime/v1"

	"github.com/qumine/operator/kube"
	"github.com/qumine/operator/resolve"
	"github.com/qumine/operator/sandbox"
	"github.com/qumine/operator/workload"
)

// ConfigFile and accessFile are the base names of runtimev1.ConfigPath and
// AccessPath.
const (
	ConfigFile = "config.json"
	accessFile = "access.json"
)

const (
	AnnotationConfigHash = "qumine.io/config-hash"
	// AnnotationRestartRequest on the Pod template is the last
	// spec.restartRequest acted on or recorded. Changing it restarts the
	// Pod, so applying a restart twice is harmless.
	AnnotationRestartRequest    = "qumine.io/restart-request"
	AnnotationAppliedGeneration = "qumine.io/applied-generation"
	AnnotationAppliedClass      = "qumine.io/applied-class"
)

func ServiceName(srv *v1alpha1.MinecraftServer) string { return srv.Name }
func RouteName(srv *v1alpha1.MinecraftServer) string   { return srv.Name }

func accessName(srv *v1alpha1.MinecraftServer) string { return srv.Name + "-access" }

func ConfigName(srv *v1alpha1.MinecraftServer, hash string) string {
	return srv.Name + "-config-" + hash
}
func FinalBackupName(srv *v1alpha1.MinecraftServer) string {
	return fmt.Sprintf("%s-final-%s", srv.Name, string(srv.UID)[:8])
}

// ConfigMap holds an Applied configuration under its hash. The operator
// reads it back to learn what a running server was started with.
func ConfigMap(srv *v1alpha1.MinecraftServer, applied *resolve.Applied, hash string) (*corev1.ConfigMap, error) {
	data, err := marshal(applied)
	if err != nil {
		return nil, err
	}
	cm := &corev1.ConfigMap{
		APIVersion: "v1", Kind: "ConfigMap",
		ObjectMeta: workload.ObjectMeta(srv, ConfigName(srv, hash), "config", true),
		Data:       map[string]string{ConfigFile: string(data)},
	}
	cm.Annotations = map[string]string{AnnotationConfigHash: hash}
	return cm, nil
}

// AccessConfigMap is separate from the config: the agent applies it without
// a restart. live is the access ConfigMap as it is, nil when there is none:
// its generation, also returned, stays when the lists did not change
// (resolve.Access). One that cannot be read counts as changed.
func AccessConfigMap(srv *v1alpha1.MinecraftServer, live *corev1.ConfigMap) (cm *corev1.ConfigMap, generation int64, err error) {
	var prev *runtimev1.Access
	if live != nil {
		var a runtimev1.Access
		if json.Unmarshal([]byte(live.Data[accessFile]), &a) == nil {
			prev = &a
		}
	}
	access := resolve.Access(srv, prev)
	data, err := marshal(access)
	if err != nil {
		return nil, 0, err
	}
	return &corev1.ConfigMap{
		APIVersion: "v1", Kind: "ConfigMap",
		ObjectMeta: workload.ObjectMeta(srv, accessName(srv), "access", true),
		Data:       map[string]string{accessFile: string(data)},
	}, access.Generation, nil
}

// marshal writes JSON without HTML escaping, which writes '&', '<' and '>'
// as 6 bytes each: the largest server the API admits would not fit a
// ConfigMap. Applied.Hash keeps json.Marshal, so hashes do not change.
func marshal(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

func AgentTokenSecret(srv *v1alpha1.MinecraftServer, token string) *corev1.Secret {
	return &corev1.Secret{
		APIVersion: "v1", Kind: "Secret",
		ObjectMeta: workload.ObjectMeta(srv, workload.AgentTokenName(srv), "agent-token", true),
		Type:       corev1.SecretTypeOpaque,
		Data:       map[string][]byte{"token": []byte(token)},
	}
}

// Keep the active runtime's ports when an incompatible spec change is held back.
func nativeBedrock(srv *v1alpha1.MinecraftServer) bool {
	if rt := srv.Status.Runtime; rt != nil && rt.Type != "" {
		return rt.Type == v1alpha1.SoftwareBedrock
	}
	return srv.Spec.Software.Type == v1alpha1.SoftwareBedrock
}

const voiceBridgePort = 24455

func voicePorts() []corev1.ContainerPort {
	return []corev1.ContainerPort{
		{Name: "voice-reg", ContainerPort: voiceBridgePort, Protocol: corev1.ProtocolTCP},
		{Name: "voice-udp", ContainerPort: voiceBridgePort, Protocol: corev1.ProtocolUDP},
	}
}

func gamePort(srv *v1alpha1.MinecraftServer) int32 {
	if nativeBedrock(srv) {
		return runtimev1.BedrockPort
	}
	return runtimev1.GamePort
}

// Service is headless unless the class exposes servers with Services. A
// Service cannot switch between headless and a cluster IP in place; the
// controller deletes it first when IsHeadless changes. With Service
// exposure it also publishes spec.ports (see PortsService for live and
// keepOnly). spec.bedrock adds the Bedrock ports, except on a NodePort
// Service.
func Service(srv *v1alpha1.MinecraftServer, class *v1alpha1.MinecraftServerClass, live *corev1.Service, keepOnly bool) *corev1.Service {
	svc := &corev1.Service{
		APIVersion: "v1", Kind: "Service",
		ObjectMeta: workload.ObjectMeta(srv, ServiceName(srv), "server", true),
		Spec: corev1.ServiceSpec{
			ClusterIP: corev1.ClusterIPNone,
			Selector:  workload.Selector(srv),
			Ports: []corev1.ServicePort{{
				Name: "minecraft", Port: runtimev1.GamePort, TargetPort: intstr.FromString("minecraft"), Protocol: corev1.ProtocolTCP,
			}},
		},
	}
	if nativeBedrock(srv) {
		svc.Spec.Ports = bedrockServicePorts()
	}
	if e := resolve.ServiceExposure(class); e != nil {
		svc.Spec.ClusterIP = ""
		svc.Spec.Type = serviceType(e.Type)
		svc.Annotations = maps.Clone(e.Annotations)
		svc.Spec.Ports = append(svc.Spec.Ports, servicePorts(publishedPorts(srv), svc.Spec.Type, live, keepOnly)...)
	}
	if srv.Spec.VoiceChat && resolve.Gateway(class) != nil && !nativeBedrock(srv) {
		for _, p := range voicePorts() {
			svc.Spec.Ports = append(svc.Spec.Ports, corev1.ServicePort{Name: p.Name, Port: voiceBridgePort, TargetPort: intstr.FromString(p.Name), Protocol: p.Protocol})
		}
	}
	if !nativeBedrock(srv) && srv.Spec.Bedrock != nil && svc.Spec.Type != corev1.ServiceTypeNodePort {
		svc.Spec.Ports = append(svc.Spec.Ports, bedrockServicePorts()...)
	}
	return svc
}

func IsHeadless(svc *corev1.Service) bool { return svc.Spec.ClusterIP == corev1.ClusterIPNone }

type StatefulSetInput struct {
	Applied *resolve.Applied
	Hash    string
	// ClaimName is the active data volume.
	ClaimName    string
	RestartToken string
	Replicas     int32
	// ResourceVersion, when set, makes the apply fail if the StatefulSet
	// changed since it was read.
	ResourceVersion string
	// BedrockEnv holds address overrides for BDS, Pumpkin or Geyser. On
	// other Java servers it also adds the Geyser sidecar.
	BedrockEnv []corev1.EnvVar
}

func StatefulSet(srv *v1alpha1.MinecraftServer, in StatefulSetInput) *appsv1.StatefulSet {
	a := in.Applied
	pod := a.Pod
	resources := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceMemory:           pod.Memory,
			corev1.ResourceCPU:              pod.CPU,
			corev1.ResourceEphemeralStorage: pod.EphemeralStorage,
		},
		Limits: corev1.ResourceList{
			corev1.ResourceMemory:           pod.Memory,
			corev1.ResourceEphemeralStorage: pod.EphemeralStorage,
		},
	}
	if pod.CPULimit != nil {
		resources.Limits[corev1.ResourceCPU] = *pod.CPULimit
	}
	const probePeriod = 10
	startupFailures := max(int32((pod.StartupTimeoutSeconds+probePeriod-1)/probePeriod), 1)

	native, pumpkin := a.Runtime.Type == runtimev1.SoftwareBedrock, a.Runtime.Type == runtimev1.SoftwarePumpkin
	serverEnv := []corev1.EnvVar{
		{Name: runtimev1.EnvConfig, Value: runtimev1.ConfigPath},
		{Name: runtimev1.EnvAccess, Value: runtimev1.AccessPath},
		{Name: runtimev1.EnvData, Value: runtimev1.DataPath},
		{Name: runtimev1.EnvAgentTokenFile, Value: runtimev1.AgentTokenPath},
		{Name: "TZ", Value: a.Server.TimeZone},
	}
	if native || pumpkin {
		serverEnv = append(serverEnv, in.BedrockEnv...)
	}
	podLabels := workload.ObjectLabels(srv, "server")
	spec := corev1.PodSpec{
		AutomountServiceAccountToken:  new(false),
		EnableServiceLinks:            new(false),
		TerminationGracePeriodSeconds: new(pod.StopGracePeriodSeconds),
		NodeSelector:                  pod.NodeSelector,
		Tolerations:                   pod.Tolerations,
		SecurityContext:               sandbox.RestrictedPodSecurity(),
		Containers: []corev1.Container{{
			Name:      "server",
			Image:     a.Runtime.Image,
			Ports:     containerPorts(a.Server, native),
			Env:       serverEnv,
			Resources: resources,
			StartupProbe: &corev1.Probe{
				HTTPGet:          &corev1.HTTPGetAction{Path: agentv1.PathReadyz, Port: intstr.FromString("agent")},
				PeriodSeconds:    probePeriod,
				FailureThreshold: startupFailures,
			},
			ReadinessProbe: &corev1.Probe{
				HTTPGet:       &corev1.HTTPGetAction{Path: agentv1.PathReadyz, Port: intstr.FromString("agent")},
				PeriodSeconds: probePeriod,
			},
			LivenessProbe: &corev1.Probe{
				HTTPGet:          &corev1.HTTPGetAction{Path: agentv1.PathHealthz, Port: intstr.FromString("agent")},
				PeriodSeconds:    30,
				FailureThreshold: 3,
			},
			SecurityContext: sandbox.RestrictedContainerSecurity(),
			VolumeMounts: []corev1.VolumeMount{
				{Name: "data", MountPath: runtimev1.DataPath},
				{Name: "config", MountPath: runtimev1.ConfigDir, ReadOnly: true},
				{Name: "access", MountPath: runtimev1.AccessDir, ReadOnly: true},
				{Name: "agent-token", MountPath: runtimev1.AgentTokenDir, ReadOnly: true},
				{Name: "tmp", MountPath: "/tmp"},
			},
		}},
		Volumes: []corev1.Volume{
			{Name: "data", PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: in.ClaimName}},
			{Name: "config", ConfigMap: &corev1.ConfigMapVolumeSource{Name: ConfigName(srv, in.Hash)}},
			{Name: "access", ConfigMap: &corev1.ConfigMapVolumeSource{Name: accessName(srv)}},
			{Name: "agent-token", Secret: &corev1.SecretVolumeSource{SecretName: workload.AgentTokenName(srv)}},
			{Name: "tmp", EmptyDir: &corev1.EmptyDirVolumeSource{}},
		},
	}
	if !native && !pumpkin && len(in.BedrockEnv) > 0 {
		addGeyser(&spec, a, in.BedrockEnv)
	}
	if pod.VoiceChat && !native {
		c := &spec.Containers[0]
		c.Ports = append(c.Ports, voicePorts()...)
		c.Env = append(c.Env, corev1.EnvVar{Name: "QUMINE_VOICE_RELAY", Value: "true"})
	}
	if pod.BlueMap {
		addBlueMap(&spec, a)
	}
	addPackImport(&spec, pod.PackImportClaim)
	// Without options the image runs its default command.
	var options []string
	if pod.LiveBackupTimeout != "" {
		options = append(options, "--live-backup-timeout="+pod.LiveBackupTimeout)
	}
	if pod.ServerMetrics {
		options = append(options, fmt.Sprintf("--metrics-bind-address=:%d", resolve.ServerMetricsPort))
		c := &spec.Containers[0]
		c.Ports = append(c.Ports, corev1.ContainerPort{Name: "metrics", ContainerPort: resolve.ServerMetricsPort, Protocol: corev1.ProtocolTCP})
	}
	if len(options) > 0 {
		spec.Containers[0].Args = append([]string{"run"}, options...)
	}
	if pod.DownloadProxy != "" {
		spec.Containers[0].Env = append(spec.Containers[0].Env, corev1.EnvVar{Name: runtimev1.EnvDownloadProxy, Value: pod.DownloadProxy})
	}
	if pod.DownloadCache != "" {
		spec.Containers[0].Env = append(spec.Containers[0].Env, corev1.EnvVar{Name: runtimev1.EnvDownloadCache, Value: pod.DownloadCache})
		podLabels[kube.LabelDownloads] = kube.DownloadsCache
	}
	spec.PriorityClassName = pod.PriorityClassName
	if pod.RuntimeClassName != "" {
		spec.RuntimeClassName = new(pod.RuntimeClassName)
	}
	if pod.ImagePullSecret != "" {
		spec.ImagePullSecrets = []corev1.LocalObjectReference{{Name: pod.ImagePullSecret}}
	}
	sandbox.AddCABundle(&spec, pod.CABundle, false)

	m := workload.ObjectMeta(srv, workload.StatefulSetName(srv), "server", true)
	m.ResourceVersion = in.ResourceVersion
	podAnnotations := map[string]string{AnnotationConfigHash: in.Hash}
	if in.RestartToken != "" {
		podAnnotations[AnnotationRestartRequest] = in.RestartToken
	}
	return &appsv1.StatefulSet{
		APIVersion: "apps/v1", Kind: "StatefulSet",
		ObjectMeta: m,
		Spec: appsv1.StatefulSetSpec{
			Replicas:    new(in.Replicas),
			ServiceName: ServiceName(srv),
			Selector:    &metav1.LabelSelector{MatchLabels: workload.Selector(srv)},
			Template: corev1.PodTemplateSpec{
				Labels:      podLabels,
				Annotations: podAnnotations,
				Spec:        spec,
			},
		},
	}
}

// packImportVolume names the volume that a revoked import is recognized by.
const packImportVolume = "pack-import"

// Only the game or check container sees the class-approved import volume.
// Set readOnly on the PVC source too, so the volume is published read-only.
func addPackImport(spec *corev1.PodSpec, claim string) {
	if claim == "" {
		return
	}
	spec.Volumes = append(spec.Volumes, corev1.Volume{Name: packImportVolume,
		PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim, ReadOnly: true}})
	c := &spec.Containers[0]
	c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: packImportVolume, MountPath: runtimev1.PackImports, ReadOnly: true})
}

// containerPorts are the game and agent ports, the applied configuration's
// extra ports, and the Bedrock ports of BDS or Pumpkin.
func containerPorts(cfg runtimev1.ServerConfig, native bool) []corev1.ContainerPort {
	ports := []corev1.ContainerPort{
		{Name: javaPortName, ContainerPort: runtimev1.GamePort, Protocol: corev1.ProtocolTCP},
		{Name: "agent", ContainerPort: runtimev1.AgentPort, Protocol: corev1.ProtocolTCP},
	}
	if native {
		ports = ports[1:]
	}
	for _, p := range cfg.Ports {
		ports = append(ports, corev1.ContainerPort{Name: p.Name, ContainerPort: p.Port, Protocol: corev1.Protocol(p.Protocol)})
	}
	if native || cfg.Bedrock {
		ports = append(ports, bedrockContainerPorts()...)
	}
	return ports
}

func bedrockContainerPorts() []corev1.ContainerPort {
	return []corev1.ContainerPort{
		{Name: bedrockPortName, ContainerPort: runtimev1.BedrockPort, Protocol: corev1.ProtocolTCP},
		{Name: bedrockRTCPortName, ContainerPort: runtimev1.BedrockPort, Protocol: corev1.ProtocolUDP},
	}
}
