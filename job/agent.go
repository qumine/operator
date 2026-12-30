package job

import (
	"context"
	"encoding/json"
	"slices"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentv1 "github.com/qumine/operator/api/agent/v1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
	runtimev1 "github.com/qumine/operator/api/runtime/v1"

	"github.com/qumine/operator/kube"
	"github.com/qumine/operator/resolve"
	"github.com/qumine/operator/sandbox"
	"github.com/qumine/operator/workload"
)

// AnnotationClaimUID on a Job's Pod template records the UID of the claim
// the Job was created for. Its Pod mounts the claim by name, and the
// template cannot change once the Job runs.
const AnnotationClaimUID = "qumine.io/claim-uid"

type Input struct {
	Name          string
	Namespace     string
	Owner         metav1.Object
	OwnerKind     schema.GroupVersionKind
	ServerUID     string
	Server        string
	Operation     string
	ClaimName     string
	ClaimUID      string
	RequestSecret string
	// CheckConfig selects a read-only upgrade check with no claim or object-store credentials.
	CheckConfig    string
	PrepareRuntime bool
	DownloadProxy  string
	// DownloadCache is the download cache a check asks first.
	DownloadCache string
	CABundle      string
	PodSettings
}

// PodSettings are what a Job on the server's volumes takes from its server.
// The first Pod to use a claim decides where storage that binds on first use
// provisions it, so a Job is placed like the server.
type PodSettings struct {
	Image            string
	PullSecret       string
	RuntimeClassName string
	NodeSelector     map[string]string
	Tolerations      []corev1.Toleration
	Affinity         *corev1.Affinity
}

func PodLabels(serverUID, server, operation string) map[string]string {
	return map[string]string{
		kube.LabelManagedBy:     kube.ManagedBy,
		kube.LabelComponent:     "job",
		v1alpha1.LabelServerUID: serverUID,
		kube.LabelJobServer:     server,
		kube.LabelOperation:     operation,
	}
}

// Agent runs with the server's restrictions: a restore extracts
// untrusted data.
func Agent(in Input) *batchv1.Job {
	labels := PodLabels(in.ServerUID, in.Server, in.Operation)
	spec := corev1.PodSpec{
		RestartPolicy:                corev1.RestartPolicyNever,
		AutomountServiceAccountToken: new(false),
		EnableServiceLinks:           new(false),
		SecurityContext:              sandbox.RestrictedPodSecurity(),
		NodeSelector:                 in.NodeSelector,
		Tolerations:                  in.Tolerations,
		Affinity:                     in.Affinity,
		Containers: []corev1.Container{{
			Name:                     "job",
			Image:                    in.Image,
			Args:                     []string{"job"},
			Env:                      []corev1.EnvVar{{Name: runtimev1.EnvData, Value: runtimev1.DataPath}},
			TerminationMessagePolicy: corev1.TerminationMessageReadFile,
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("250m"), corev1.ResourceMemory: resource.MustParse("256Mi"), corev1.ResourceEphemeralStorage: resource.MustParse("1Gi")},
				Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi"), corev1.ResourceEphemeralStorage: resource.MustParse("1Gi")},
			},
			SecurityContext: sandbox.RestrictedContainerSecurity(),
			VolumeMounts: []corev1.VolumeMount{
				{Name: "data", MountPath: runtimev1.DataPath},
				{Name: "request", MountPath: runtimev1.JobDir, ReadOnly: true},
				{Name: "tmp", MountPath: "/tmp"},
			},
		}},
		Volumes: []corev1.Volume{
			{Name: "data", PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: in.ClaimName}},
			{Name: "request", Secret: &corev1.SecretVolumeSource{SecretName: in.RequestSecret}},
			{Name: "tmp", EmptyDir: &corev1.EmptyDirVolumeSource{}},
		},
	}
	deadline := int64(6 * 3600)
	if in.CheckConfig != "" {
		deadline = 600
		c := &spec.Containers[0]
		c.Args = []string{"check", "--termination-log=/dev/termination-log"}
		c.Env = nil
		if in.PrepareRuntime {
			c.Args = append(c.Args, "--prepare-runtime")
			c.Resources.Limits[corev1.ResourceMemory] = resource.MustParse("2Gi")
		}
		if in.DownloadProxy != "" {
			c.Env = append(c.Env, corev1.EnvVar{Name: runtimev1.EnvDownloadProxy, Value: in.DownloadProxy})
		}
		if in.DownloadCache != "" {
			c.Env = append(c.Env, corev1.EnvVar{Name: runtimev1.EnvDownloadCache, Value: in.DownloadCache})
			labels[kube.LabelDownloads] = kube.DownloadsCache
		}
		c.Resources.Limits[corev1.ResourceEphemeralStorage] = resource.MustParse("2Gi")
		c.VolumeMounts = []corev1.VolumeMount{{Name: "config", MountPath: runtimev1.ConfigDir, ReadOnly: true}, {Name: "tmp", MountPath: "/tmp"}}
		spec.Volumes = []corev1.Volume{
			{Name: "config", ConfigMap: &corev1.ConfigMapVolumeSource{Name: in.CheckConfig}},
			{Name: "tmp", EmptyDir: &corev1.EmptyDirVolumeSource{}},
		}
	}
	if in.RuntimeClassName != "" {
		spec.RuntimeClassName = new(in.RuntimeClassName)
	}
	if in.PullSecret != "" {
		spec.ImagePullSecrets = []corev1.LocalObjectReference{{Name: in.PullSecret}}
	}
	sandbox.AddCABundle(&spec, in.CABundle, true)
	template := metav1.ObjectMeta{Labels: labels}
	if in.ClaimUID != "" {
		template.Annotations = map[string]string{AnnotationClaimUID: in.ClaimUID}
	}
	return &batchv1.Job{
		APIVersion: "batch/v1", Kind: "Job",
		Name: in.Name, Namespace: in.Namespace, Labels: labels,
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(in.Owner, in.OwnerKind)},
		Spec: batchv1.JobSpec{
			BackoffLimit:            new(int32),
			ActiveDeadlineSeconds:   new(deadline),
			TTLSecondsAfterFinished: new(int32(24 * 3600)),
			Template:                corev1.PodTemplateSpec{ObjectMeta: template, Spec: spec},
		},
	}
}

// Bind only mounts its claim, so storage that binds on first use
// provisions a volume no Job fills (one restored from a snapshot, or a new
// world). The agent prints its version and exits.
func Bind(in Input) *batchv1.Job {
	job := Agent(in)
	spec := &job.Spec.Template.Spec
	spec.Containers[0].Args = []string{"version"}
	spec.Containers[0].VolumeMounts = slices.DeleteFunc(spec.Containers[0].VolumeMounts, func(m corev1.VolumeMount) bool { return m.Name == "request" })
	spec.Volumes = slices.DeleteFunc(spec.Volumes, func(v corev1.Volume) bool { return v.Name == "request" })
	return job
}

// RequestSecret is a Secret because the request carries pre-signed URLs.
func RequestSecret(name, namespace string, owner metav1.Object, ownerKind schema.GroupVersionKind, labels map[string]string, req agentv1.JobRequest) (*corev1.Secret, error) {
	data, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	return &corev1.Secret{
		APIVersion: "v1", Kind: "Secret",
		Name: name, Namespace: namespace, Labels: labels,
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(owner, ownerKind)},
		Data:            map[string][]byte{agentv1.JobRequestFile: data},
	}, nil
}

// PodSettingsFor returns the settings of Jobs on the server's volumes: the
// last runtime's image, and the placement of the StatefulSet's Pod template,
// or the class's and catalog's before the first start and after the
// StatefulSet was deleted.
func PodSettingsFor(ctx context.Context, c client.Reader, srv *v1alpha1.MinecraftServer, class *v1alpha1.MinecraftServerClass,
	v workload.Volume) (PodSettings, error) {
	var s PodSettings
	var err error
	if s.Image, err = image(ctx, c, srv, class); err != nil {
		return s, err
	}
	if v.StatefulSet != nil {
		pod := v.StatefulSet.Spec.Template.Spec
		if len(pod.ImagePullSecrets) > 0 {
			s.PullSecret = pod.ImagePullSecrets[0].Name
		}
		s.RuntimeClassName = ptr.Deref(pod.RuntimeClassName, "")
		s.NodeSelector, s.Tolerations, s.Affinity = pod.NodeSelector, pod.Tolerations, pod.Affinity
		return s, nil
	}
	s.NodeSelector = resolve.NodeSelector(class, resolve.SoftwareType(srv))
	if pl := class.Spec.Placement; pl != nil {
		s.Tolerations = pl.Tolerations
		s.RuntimeClassName = string(ptr.Deref(pl.RuntimeClassName, ""))
	}
	catalog := &v1alpha1.MinecraftRuntimeCatalog{}
	found, err := kube.Get(ctx, c, types.NamespacedName{Name: string(class.Spec.CatalogName)}, catalog)
	if err != nil {
		return s, err
	}
	if found && catalog.Spec.ImagePullSecretRef != nil {
		s.PullSecret = sandbox.PullSecretName(catalog)
	}
	return s, nil
}
