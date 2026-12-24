package server

import (
	"context"
	"encoding/json"
	"strconv"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	gatewayv1alpha1 "github.com/qumine/operator/api/gateway/v1alpha1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
	runtimev1 "github.com/qumine/operator/api/runtime/v1"

	"github.com/qumine/operator/kube"
	"github.com/qumine/operator/resolve"
	"github.com/qumine/operator/serverclass"
	"github.com/qumine/operator/workload"
)

type observed struct {
	accessGeneration int64 // stamped on the access ConfigMap in this pass
	class            *v1alpha1.MinecraftServerClass
	// classProblem explains a missing class.
	classProblem string
	catalog      *v1alpha1.MinecraftRuntimeCatalog
	sts          *appsv1.StatefulSet
	pvc          *corev1.PersistentVolumeClaim
	pod          *corev1.Pod
	route        *gatewayv1alpha1.MinecraftRoute
	svc          *corev1.Service
	// portsSvc is the Service that publishes spec.ports beside a gateway.
	portsSvc *corev1.Service

	// What the StatefulSet's Pod template references.
	applied           *resolve.Applied
	appliedHash       string
	configRevision    configRevision
	appliedGeneration int64
	appliedClass      *v1alpha1.AppliedClassStatus
	// staleTemplate means the live StatefulSet is gone or names another
	// configuration, so the cached one's missing ConfigMap says nothing.
	staleTemplate bool

	// claimName is the active data volume (workload.AnnotationVolume).
	claimName string

	// From the PVC's annotations.
	world           *v1alpha1.WorldStatus
	dataInitialized *metav1.Time
	volumeSize      *resource.Quantity
	newWorld        *v1alpha1.NewWorld
}

func (r *Reconciler) observe(ctx context.Context, srv *v1alpha1.MinecraftServer) (*observed, error) {
	obs := &observed{}
	ns := srv.Namespace
	class, problem, err := serverclass.ResolveCached(ctx, r.Client, srv)
	if err != nil {
		return nil, err
	}

	obs.class, obs.classProblem = class, problem
	if class != nil {
		cat := &v1alpha1.MinecraftRuntimeCatalog{}
		found, err := kube.GetReadOnly(ctx, r.Client, types.NamespacedName{Name: string(class.Spec.CatalogName)}, cat)
		if err != nil {
			return nil, err
		}
		if found {
			obs.catalog = cat
		}
	}
	vol, err := workload.ObserveVolumes(ctx, r.Client, srv)
	if err != nil {
		return nil, err
	}
	obs.sts, obs.claimName, obs.pvc = vol.StatefulSet, vol.Claim, vol.PVC
	if obs.pod, err = workload.ServerPod(ctx, r.Client, srv); err != nil {
		return nil, err
	}
	if r.gatewayProblem == "" {
		route := &gatewayv1alpha1.MinecraftRoute{}
		found, err := kube.GetReadOnly(ctx, r.Client, types.NamespacedName{Namespace: ns, Name: RouteName(srv)}, route)
		if err != nil {
			return nil, err
		}
		if found {
			obs.route = route
		}
	}
	svc := &corev1.Service{}
	found, err := kube.GetReadOnly(ctx, r.Client, types.NamespacedName{Namespace: ns, Name: ServiceName(srv)}, svc)
	if err != nil {
		return nil, err
	}
	if found {
		obs.svc = svc
	}
	portsSvc := &corev1.Service{}
	found, err = kube.GetReadOnly(ctx, r.Client, types.NamespacedName{Namespace: ns, Name: PortsServiceName(srv)}, portsSvc)
	if err != nil {
		return nil, err
	}
	if found && metav1.IsControlledBy(portsSvc, srv) {
		obs.portsSvc = portsSvc
	}

	if obs.sts != nil {
		if err := r.observeTemplate(ctx, srv, obs); err != nil {
			return nil, err
		}
	}
	if obs.pvc != nil {
		observeVolume(obs)
	}
	return obs, nil
}

// observeTemplate reads what the StatefulSet's Pod template runs.
func (r *Reconciler) observeTemplate(ctx context.Context, srv *v1alpha1.MinecraftServer, obs *observed) error {
	a := obs.sts.Annotations
	obs.appliedGeneration, _ = strconv.ParseInt(a[AnnotationAppliedGeneration], 10, 64)
	obs.appliedClass = decodeAnnotation[v1alpha1.AppliedClassStatus](a[AnnotationAppliedClass])
	var err error
	if obs.applied, obs.appliedHash, err = readAppliedConfig(ctx, r.Client, srv, obs.sts, &obs.configRevision); err != nil || obs.applied != nil {
		return err
	}
	// The cache can lag behind the ConfigMap just applied, and an
	// update from a configuration that is gone waits for a backup.
	// It can lag behind the StatefulSet too, whose earlier ConfigMap
	// was collected since.
	if obs.applied, obs.appliedHash, err = AppliedConfig(ctx, r.APIReader, srv, obs.sts); err != nil || obs.applied != nil {
		return err
	}
	live := &appsv1.StatefulSet{}
	found, err := kube.Get(ctx, r.APIReader, client.ObjectKeyFromObject(obs.sts), live)
	if err != nil {
		return err
	}
	obs.staleTemplate = !found ||
		live.Spec.Template.Annotations[AnnotationConfigHash] != obs.sts.Spec.Template.Annotations[AnnotationConfigHash]
	return nil
}

// observeVolume reads what the active volume records about its world.
func observeVolume(obs *observed) {
	obs.dataInitialized = workload.InitializedTime(obs.pvc)
	obs.world = workload.RecordedWorld(obs.pvc)
	if q, ok := obs.pvc.Spec.Resources.Requests[corev1.ResourceStorage]; ok {
		obs.volumeSize = &q
	}
	obs.newWorld = decodeAnnotation[v1alpha1.NewWorld](obs.pvc.Annotations[workload.AnnotationNewWorld])
}

// decodeAnnotation is the JSON value of an annotation, nil when it is unset
// or cannot be read.
func decodeAnnotation[T any](raw string) *T {
	var v T
	if raw == "" || json.Unmarshal([]byte(raw), &v) != nil {
		return nil
	}
	return &v
}

// configurationUnknown is why a template stays stopped when AppliedConfig
// cannot read its configuration.
const configurationUnknown = "the configuration it last applied is missing or was edited"

// AppliedConfig is the configuration sts's Pod template starts from and its
// hash, nil when it references none that can be read and matches its hash.
// Namespace editors can edit the ConfigMap; the hash is an integrity check
// against that, not a security boundary.
func AppliedConfig(ctx context.Context, c client.Reader, srv *v1alpha1.MinecraftServer, sts *appsv1.StatefulSet) (*resolve.Applied, string, error) {
	return readAppliedConfig(ctx, c, srv, sts, nil)
}

func readAppliedConfig(ctx context.Context, c client.Reader, srv *v1alpha1.MinecraftServer, sts *appsv1.StatefulSet, revision *configRevision) (*resolve.Applied, string, error) {
	hash := sts.Spec.Template.Annotations[AnnotationConfigHash]
	if hash == "" {
		return nil, "", nil
	}
	cm := &corev1.ConfigMap{}
	found, err := kube.GetReadOnly(ctx, c, types.NamespacedName{Namespace: srv.Namespace, Name: ConfigName(srv, hash)}, cm)
	if err != nil || !found {
		return nil, "", err
	}
	// The stored text is checked, not a re-encoding: a field added to or
	// removed from Applied since it was written must not invalidate it.
	raw := []byte(cm.Data[ConfigFile])
	if resolve.HashOf(raw) != hash {
		return nil, "", nil
	}
	var applied resolve.Applied
	// The requested count is only a capacity hint. The stored version may
	// differ, for example when a managed addon replaced a legacy plugin.
	if n := len(srv.Spec.Addons); n > 0 && srv.Status.AppliedGeneration == srv.Generation {
		applied.Server.Addons = make([]runtimev1.Addon, 0, n)
	}
	if json.Unmarshal(raw, &applied) != nil {
		return nil, "", nil
	}
	// Unmarshal replaces an explicit [] with a new empty slice. Only an
	// omitted field leaves the empty preallocated slice untouched.
	if len(applied.Server.Addons) == 0 && cap(applied.Server.Addons) > 0 {
		applied.Server.Addons = nil
	}
	if revision != nil {
		*revision = configRevision{uid: cm.UID, resourceVersion: cm.ResourceVersion}
	}
	return &applied, hash, nil
}
