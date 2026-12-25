// Package workload reads what runs on a server's data: its Pod and process,
// its volumes and the active one, the recorded world, whether the volumes
// are idle, and the files Pod.
package workload

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/kube"
	"github.com/qumine/operator/resolve"
)

// ServerPod returns a read-only observation. Copy before mutating it.
func ServerPod(ctx context.Context, c client.Reader, srv *v1alpha1.MinecraftServer) (*corev1.Pod, error) {
	pod := &corev1.Pod{}
	found, err := kube.GetReadOnly(ctx, c, types.NamespacedName{Namespace: srv.Namespace, Name: PodName(srv)}, pod)
	if err != nil || !found || pod.Labels[v1alpha1.LabelServerUID] != string(srv.UID) {
		return nil, err
	}
	return pod, nil
}

// FilesPodGone reports whether the server's files Pod is gone. One that is
// terminating still has the volume mounted.
func FilesPodGone(ctx context.Context, c client.Reader, srv *v1alpha1.MinecraftServer) (bool, error) {
	pod := &corev1.Pod{}
	found, err := kube.Get(ctx, c, types.NamespacedName{Namespace: srv.Namespace, Name: FilesPodName(srv)}, pod)
	return err == nil && (!found || pod.Labels[v1alpha1.LabelServerUID] != string(srv.UID)), err
}

// Idle reports, from c, that nothing runs or is about to run on the
// server's volumes: sts (nil when there is none) wants no replica, so no
// start or wake is pending, and neither the server's Pod nor its files Pod
// exists.
func Idle(ctx context.Context, c client.Reader, srv *v1alpha1.MinecraftServer, sts *appsv1.StatefulSet) (bool, error) {
	if sts != nil && ptr.Deref(sts.Spec.Replicas, 0) != 0 {
		return false, nil
	}
	if pod, err := ServerPod(ctx, c, srv); err != nil || pod != nil {
		return false, err
	}
	return FilesPodGone(ctx, c, srv)
}

type Volume struct {
	StatefulSet *appsv1.StatefulSet            // nil when it does not exist
	Claim       string                         // the active data volume
	PVC         *corev1.PersistentVolumeClaim  // the active claim, nil when it does not exist
	PVCs        []corev1.PersistentVolumeClaim // every data volume of the server
}

// ServerUIDIndex is a cache-only field. Index just the component used by
// each lookup so unrelated ConfigMaps never enter the result.
const ServerUIDIndex = "qumine.io/component-server-uid"

func ComponentIndex(obj client.Object, component string) kube.Index {
	return kube.Index{Object: obj, Field: ServerUIDIndex, Extract: func(o client.Object) []string {
		labels := o.GetLabels()
		if uid := labels[v1alpha1.LabelServerUID]; uid != "" && labels[kube.LabelComponent] == component {
			return []string{uid}
		}
		return nil
	}}
}

// ObserveVolumes borrows the cached objects for server reconciliation.
// A write must first copy its target. Backup and restore Jobs use CachedVolumes
// instead, since their requests inherit mutable fields from the template.
func ObserveVolumes(ctx context.Context, c client.Reader, srv *v1alpha1.MinecraftServer) (Volume, error) {
	return volumes(ctx, c, srv, client.MatchingFields{ServerUIDIndex: string(srv.UID)}, true)
}

func CachedVolumes(ctx context.Context, c client.Reader, srv *v1alpha1.MinecraftServer) (Volume, error) {
	return volumes(ctx, c, srv, client.MatchingFields{ServerUIDIndex: string(srv.UID)}, false)
}

// Volumes also works with a live API reader, including during restore commit.
func Volumes(ctx context.Context, c client.Reader, srv *v1alpha1.MinecraftServer) (Volume, error) {
	return volumes(ctx, c, srv, client.MatchingLabels{v1alpha1.LabelServerUID: string(srv.UID), kube.LabelComponent: "data"}, false)
}

func volumes(ctx context.Context, c client.Reader, srv *v1alpha1.MinecraftServer, owner client.ListOption, readOnly bool) (Volume, error) {
	var v Volume
	get := kube.Get
	opts := make([]client.ListOption, 0, 3)
	opts = append(opts, client.InNamespace(srv.Namespace), owner)
	if readOnly {
		get = kube.GetReadOnly
		opts = append(opts, client.UnsafeDisableDeepCopy)
	}
	sts := &appsv1.StatefulSet{}
	found, err := get(ctx, c, types.NamespacedName{Namespace: srv.Namespace, Name: StatefulSetName(srv)}, sts)
	if err != nil {
		return v, err
	}
	if found {
		v.StatefulSet = sts
	}
	var pvcs corev1.PersistentVolumeClaimList
	if err := c.List(ctx, &pvcs, opts...); err != nil {
		return v, fmt.Errorf("listing the data volumes: %w", err)
	}
	v.PVCs = pvcs.Items
	if v.Claim, err = ActiveClaim(srv, v.StatefulSet, v.PVCs); err != nil {
		return v, err
	}
	for i := range v.PVCs {
		if v.PVCs[i].Name == v.Claim {
			v.PVC = &v.PVCs[i]
		}
	}
	return v, nil
}

func (v Volume) Initialized() bool {
	return v.PVC != nil && InitializedTime(v.PVC) != nil
}

// InitializedTime is when the data on pvc was initialized, nil when it was
// not. Every reader goes through it, so the server's observe and
// Initialized agree. A value that does not parse still means data: its time
// is the claim's.
func InitializedTime(pvc *corev1.PersistentVolumeClaim) *metav1.Time {
	raw := pvc.Annotations[AnnotationDataInitializedTime]
	if raw == "" {
		return nil
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return &metav1.Time{Time: t}
	}
	return pvc.CreationTimestamp.DeepCopy()
}

// Selection belongs to a volume, not to the latest requested spec. It is
// advanced only by a ready game or a completed restore into a new claim.
type Selection struct {
	Runtime       v1alpha1.RuntimeStatus `json:"runtime"`
	ContentSHA256 string                 `json:"contentSHA256"`
}

// AnnotationPreparedSelection belongs only to a replacement volume until
// the recovered game first reaches readiness.
const AnnotationPreparedSelection = "qumine.io/prepared-selection"

const AnnotationSelection = "qumine.io/world-selection"

func (s Selection) Encode() string {
	raw, _ := json.Marshal(s)
	return string(raw)
}

// RecordedSelection ignores incomplete markers and markers for a different
// world format. They never authorize an image or a download.
func RecordedSelection(pvc *corev1.PersistentVolumeClaim) *Selection {
	if pvc == nil {
		return nil
	}
	var out Selection
	if json.Unmarshal([]byte(pvc.Annotations[AnnotationSelection]), &out) != nil {
		return nil
	}
	digest, err := hex.DecodeString(out.ContentSHA256)
	world := RecordedWorld(pvc)
	if err != nil || len(digest) != 32 || hex.EncodeToString(digest) != out.ContentSHA256 || world == nil ||
		out.Runtime.Type != world.SoftwareType || out.Runtime.DataVersion != world.DataVersion ||
		out.Runtime.Version == "" || out.Runtime.Image == "" {
		return nil
	}
	return &out
}

// RecordedWorld is the world format recorded on a data volume, nil when it
// records none.
func RecordedWorld(pvc *corev1.PersistentVolumeClaim) *v1alpha1.WorldStatus {
	t := pvc.Annotations[AnnotationWorldSoftwareType]
	if t == "" {
		return nil
	}
	dv, _ := strconv.ParseInt(pvc.Annotations[AnnotationWorldDataVersion], 10, 32)
	return &v1alpha1.WorldStatus{SoftwareType: v1alpha1.SoftwareType(t), DataVersion: int32(dv)}
}

func (v Volume) AnyInitialized() bool {
	for i := range v.PVCs {
		if InitializedTime(&v.PVCs[i]) != nil {
			return true
		}
	}
	return false
}

// Limit caps backups and sizes restore volumes: the current volume,
// or the spec's size when larger (the volume grows to it).
func Limit(srv *v1alpha1.MinecraftServer, v Volume) resource.Quantity {
	size := resolve.StorageSize(srv)
	if v.PVC != nil {
		if q, ok := v.PVC.Spec.Resources.Requests[corev1.ResourceStorage]; ok && q.Cmp(size) > 0 {
			size = q
		}
	}
	return size
}

const (
	// PVC annotations mirror decision state that status could lose.
	AnnotationDataInitializedTime = "qumine.io/data-initialized-time"
	AnnotationWorldSoftwareType   = "qumine.io/world-software-type"
	AnnotationWorldDataVersion    = "qumine.io/world-data-version"
	// AnnotationNewWorld holds the settings (JSON) of the newWorld restore
	// that created the volume; they replace spec.bootstrap for it.
	AnnotationNewWorld = "qumine.io/new-world"
)

// PersistentVolumeClaim has no owner reference: the operator deletes it
// itself once the final backup is verified.
func PersistentVolumeClaim(srv *v1alpha1.MinecraftServer, size resource.Quantity, storageClassName *string) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		APIVersion: "v1", Kind: "PersistentVolumeClaim",
		ObjectMeta: ObjectMeta(srv, PVCName(srv), "data", false),
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			StorageClassName: storageClassName,
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: size},
			},
		},
	}
}
