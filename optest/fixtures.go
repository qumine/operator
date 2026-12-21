package optest

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"sync/atomic"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
	runtimev1 "github.com/qumine/operator/api/runtime/v1"

	"github.com/qumine/operator/agent"
	"github.com/qumine/operator/kube"
	"github.com/qumine/operator/resolve"
	"github.com/qumine/operator/workload"
)

const OperatorNamespace = "qumine-system"

var Keyring = agent.NewKeyring([]byte("0123456789abcdef0123456789abcdef"))

const (
	PaperImage = "ghcr.io/qumine/runtime@sha256:1111111111111111111111111111111111111111111111111111111111111111"
	OlderPaper = "ghcr.io/qumine/runtime@sha256:5555555555555555555555555555555555555555555555555555555555555555"
	FoliaImage = "ghcr.io/qumine/runtime@sha256:6666666666666666666666666666666666666666666666666666666666666666"
)

func NewServer(name, className string) *v1alpha1.MinecraftServer {
	return &v1alpha1.MinecraftServer{
		Name: name, Namespace: "games",
		Spec: v1alpha1.MinecraftServerSpec{
			ClassName:   v1alpha1.ObjectName(className),
			EULA:        &v1alpha1.EULA{Accepted: true},
			RunStrategy: v1alpha1.RunAlways,
			Software:    v1alpha1.Software{Type: v1alpha1.SoftwarePaper, Version: "1.21.4"},
			Hostnames:   []gwapiv1.PreciseHostname{gwapiv1.PreciseHostname(name + ".play.example.com")},
		},
	}
}

func Key(name string) types.NamespacedName {
	return types.NamespacedName{Namespace: "games", Name: name}
}

func Condition(s *v1alpha1.MinecraftServer, typ string) metav1.Condition {
	if c := meta.FindStatusCondition(s.Status.Conditions, typ); c != nil {
		return *c
	}
	return metav1.Condition{}
}

// ServerStatefulSet is srv's StatefulSet on volume ("" for none recorded),
// placed on dedicated nodes in one zone.
func ServerStatefulSet(srv *v1alpha1.MinecraftServer, volume string) *appsv1.StatefulSet {
	sts := &appsv1.StatefulSet{Name: srv.Name, Namespace: srv.Namespace,
		OwnerReferences: workload.OwnerReferences(srv)}
	if volume != "" {
		sts.Annotations = map[string]string{workload.AnnotationVolume: volume}
	}
	sts.Spec.Template.Spec = corev1.PodSpec{
		NodeSelector: map[string]string{corev1.LabelTopologyZone: "zone-a"},
		Tolerations:  []corev1.Toleration{{Key: "games", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule}},
		Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
			NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: []corev1.NodeSelectorRequirement{
				{Key: "node-role/games", Operator: corev1.NodeSelectorOpExists}}}}}}},
	}
	return sts
}

// PlacedLikeTheServer checks that job runs where the server of
// [ServerStatefulSet] does: as its claim's first consumer, it decides where
// storage that binds on first use provisions the volume.
func PlacedLikeTheServer(t *testing.T, srv *v1alpha1.MinecraftServer, job *batchv1.Job) {
	t.Helper()
	want, got := ServerStatefulSet(srv, "").Spec.Template.Spec, job.Spec.Template.Spec
	if !equality.Semantic.DeepEqual([]any{want.NodeSelector, want.Tolerations, want.Affinity}, []any{got.NodeSelector, got.Tolerations, got.Affinity}) {
		t.Errorf("Job %s is placed by %v, %v, %+v", job.Name, got.NodeSelector, got.Tolerations, got.Affinity)
	}
}

// FinishedJob is a Job of an operation that succeeded with result, and its
// Pod.
func FinishedJob(ns, name, operation string, result any) (*batchv1.Job, *corev1.Pod) {
	selector := map[string]string{batchv1.ControllerUidLabel: name}
	job := &batchv1.Job{Name: name, Namespace: ns, UID: types.UID(name), Labels: map[string]string{kube.LabelOperation: operation},
		Spec: batchv1.JobSpec{Selector: &metav1.LabelSelector{MatchLabels: selector},
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "job"}}}}},
		Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}}}
	msg, _ := json.Marshal(result)
	pod := &corev1.Pod{Name: name + "-pod", Namespace: ns, Labels: selector,
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(job, batchv1.SchemeGroupVersion.WithKind("Job"))},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: "job",
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: string(msg)}}}}}}
	return job, pod
}

func SnapshotMapper() meta.RESTMapper {
	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.Add(kube.VolumeSnapshotGVK, meta.RESTScopeNamespace)
	mapper.Add(kube.VolumeSnapshotClassGVK, meta.RESTScopeRoot)
	return mapper
}

// VolumeSnapshot is a VolumeSnapshot labelled for operation ("" for none).
func VolumeSnapshot(name, uid, operation string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(kube.VolumeSnapshotGVK)
	u.SetNamespace("games")
	u.SetName(name)
	u.SetUID(types.UID(uid))
	if operation != "" {
		u.SetLabels(map[string]string{kube.LabelOperation: operation})
	}
	return u
}

// RefusedBackups refuses every backup create, as an admission policy that
// does not name the operator does.
func RefusedBackups() interceptor.Funcs {
	return interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
		if _, ok := obj.(*v1alpha1.MinecraftBackup); ok {
			return apierrors.NewForbidden(schema.GroupResource{Group: v1alpha1.GroupName, Resource: "minecraftbackups"}, obj.GetName(),
				errors.New("only the QuMine operator may create backups with a trigger other than Manual"))
		}
		return c.Create(ctx, obj, opts...)
	}}
}

// FailingStatusWrite makes the first status write of a backup fail, as a
// conflict with another writer does.
func FailingStatusWrite() interceptor.Funcs {
	var failed atomic.Bool
	return interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
		if _, ok := obj.(*v1alpha1.MinecraftBackup); ok && !failed.Swap(true) {
			return apierrors.NewConflict(schema.GroupResource{Group: v1alpha1.GroupName, Resource: "minecraftbackups"}, obj.GetName(), errors.New("modified"))
		}
		return c.SubResource(sub).Update(ctx, obj, opts...)
	}}
}

func VolumeExists(t *testing.T, c client.Reader, name string) bool {
	t.Helper()
	var pvc corev1.PersistentVolumeClaim
	err := c.Get(t.Context(), Key(name), &pvc)
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	return err == nil && pvc.DeletionTimestamp == nil
}

func GetBackupFrom(t *testing.T, c client.Reader, k types.NamespacedName) *v1alpha1.MinecraftBackup {
	t.Helper()
	var b v1alpha1.MinecraftBackup
	if err := c.Get(t.Context(), k, &b); err != nil {
		t.Fatal(err)
	}
	return &b
}

// WithoutJob drops the restore's finished Job and its Pod: the state before
// the Job was created.
func WithoutJob(objs []client.Object) []client.Object {
	return slices.DeleteFunc(slices.Clone(objs), func(o client.Object) bool {
		_, job := o.(*batchv1.Job)
		_, pod := o.(*corev1.Pod)
		return job || pod
	})
}

// SavesLeftOff reports whether the last call a server's agent got paused
// its saves.
func SavesLeftOff(cmds []string) bool {
	for _, cmd := range slices.Backward(cmds) {
		switch cmd {
		case "resume":
			return false
		case "pause":
			return true
		}
	}
	return false
}

// FailingReads builds b with the snapshot API, failing every read of
// failing's kind as an unavailable API server does.
func FailingReads(t *testing.T, b *fake.ClientBuilder, failing client.Object) client.Client {
	t.Helper()
	kind := reflect.TypeOf(failing).Elem().Name()
	unavailable := apierrors.NewServiceUnavailable("the API server is unavailable")
	return b.WithRESTMapper(SnapshotMapper()).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if reflect.TypeOf(obj).Elem().Name() == kind {
				return unavailable
			}
			return c.Get(ctx, key, obj, opts...)
		},
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if reflect.TypeOf(list).Elem().Name() == kind+"List" {
				return unavailable
			}
			return c.List(ctx, list, opts...)
		},
	}).Build()
}

func Server() *v1alpha1.MinecraftServer {
	return &v1alpha1.MinecraftServer{
		Name: "srv", Namespace: "games", UID: "8f2b9a1e-4c3d-4e5f-9a6b-7c8d9e0f1a2b",
		Spec: v1alpha1.MinecraftServerSpec{ClassName: "standard", RunStrategy: v1alpha1.RunAlways},
	}
}

func Class() *v1alpha1.MinecraftServerClass {
	return &v1alpha1.MinecraftServerClass{
		Name: "standard",
		Spec: v1alpha1.MinecraftServerClassSpec{Exposure: &v1alpha1.Exposure{Gateway: &v1alpha1.ExposureGateway{ParentRef: gwapiv1.ParentReference{
			Name: "minecraft", Namespace: new(gwapiv1.Namespace("qumine-system")), SectionName: new(gwapiv1.SectionName("java")),
		}}}},
	}
}

func Applied() *resolve.Applied {
	return &resolve.Applied{
		Runtime: runtimev1.Runtime{Type: runtimev1.SoftwarePaper, Version: "1.21.4", Image: "ghcr.io/qumine/runtime@sha256:abc"},
		Server:  runtimev1.ServerConfig{TimeZone: "Europe/Berlin"},
		Pod: resolve.PodSettings{
			Memory: resource.MustParse("4Gi"), CPU: resource.MustParse("1"), EphemeralStorage: resource.MustParse("2Gi"),
			StopGracePeriodSeconds: 120, StartupTimeoutSeconds: 605, RuntimeClassName: "gvisor", ImagePullSecret: "qumine-pull-default",
		},
	}
}

// BackupObjects are a running server whose class backs up to an object
// store, and a manual backup of it.
func BackupObjects() (*v1alpha1.MinecraftBackup, []client.Object) {
	srv := NewServer("publishing", "publishing")
	srv.UID = "8f2b9a1e-4c3d-4e5f-9a6b-7c8d9e0f1a2b"
	pod := &corev1.Pod{Name: "publishing-0", Namespace: "games", UID: "77777777-8888-4999-8aaa-bbbbbbbbbbbb",
		Labels: map[string]string{v1alpha1.LabelServerUID: string(srv.UID), kube.LabelComponent: "server"},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.0.0.12",
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			ContainerStatuses: []corev1.ContainerStatus{{Name: "server", Ready: true,
				State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}}}
	class := &v1alpha1.MinecraftServerClass{Name: "publishing",
		Spec: v1alpha1.MinecraftServerClassSpec{CatalogName: "publishing", Backups: &v1alpha1.ClassBackups{LocationName: "publishing"}}}
	loc := &v1alpha1.MinecraftBackupLocation{Name: "publishing",
		Spec: v1alpha1.MinecraftBackupLocationSpec{Method: v1alpha1.BackupObjectStore, ObjectStore: &v1alpha1.ObjectStoreLocation{Bucket: "b"}}}
	b := &v1alpha1.MinecraftBackup{
		Name: "publishing-manual", Namespace: "games", UID: "33333333-4444-4555-8666-777777777777",
		Spec: v1alpha1.MinecraftBackupSpec{ServerName: "publishing", ServerUID: v1alpha1.UID(srv.UID)},
	}
	return b, []client.Object{srv, pod, class, loc}
}
