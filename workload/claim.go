package workload

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
)

// AnnotationVolume on the StatefulSet names the server's active data
// volume. Switching it is the commit point of a restore.
const AnnotationVolume = "qumine.io/volume"

var ErrAmbiguousClaim = errors.New("cannot tell which data volume is in use")

// ActiveClaim names the server's data volume (sts is nil when it does not
// exist): AnnotationVolume, else the Pod template's claim; without a
// StatefulSet (a foreground cascade), status.storage.claimName, then the
// only data PVC. It never guesses between several restored volumes.
func ActiveClaim(srv *v1alpha1.MinecraftServer, sts *appsv1.StatefulSet, pvcs []corev1.PersistentVolumeClaim) (string, error) {
	if claim := StatefulSetClaim(sts); claim != "" {
		return claim, nil
	}
	var live []string
	for _, p := range pvcs {
		if p.DeletionTimestamp.IsZero() {
			live = append(live, p.Name)
		}
	}
	if s := srv.Status.Storage; s != nil && s.ClaimName != "" && slices.Contains(live, string(s.ClaimName)) {
		return string(s.ClaimName), nil
	}
	switch {
	case len(live) == 0 || slices.Contains(live, PVCName(srv)):
		return PVCName(srv), nil
	case len(live) == 1:
		return live[0], nil
	}
	return "", fmt.Errorf("%w: %s", ErrAmbiguousClaim, strings.Join(live, ", "))
}

// TemplateClaim is the data volume sts's Pod template mounts, "" for none.
// StatefulSetClaim gives the restore commit marker precedence over the
// Pod template, which may still reference the replaced volume.
func StatefulSetClaim(sts *appsv1.StatefulSet) string {
	if sts == nil {
		return ""
	}
	if name := sts.Annotations[AnnotationVolume]; name != "" {
		return name
	}
	return TemplateClaim(sts)
}

func TemplateClaim(sts *appsv1.StatefulSet) string {
	for _, v := range sts.Spec.Template.Spec.Volumes {
		if v.Name == "data" && v.PersistentVolumeClaim != nil {
			return v.PersistentVolumeClaim.ClaimName
		}
	}
	return ""
}
