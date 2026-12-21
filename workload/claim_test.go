package workload_test

import (
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/optest"
	"github.com/qumine/operator/workload"
)

// ActiveClaim decides which volume the server runs on, is backed up from
// and keeps at deletion; a wrong answer points the server at an empty
// volume or deletes the world.
func TestActiveClaim(t *testing.T) {
	pvc := func(name string) corev1.PersistentVolumeClaim {
		return corev1.PersistentVolumeClaim{Name: name}
	}
	gone := pvc("srv-data")
	gone.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	switched := &appsv1.StatefulSet{Annotations: map[string]string{workload.AnnotationVolume: "srv-data-aaaa"}}
	// Created on a restored volume, which sets no annotation.
	mounting := &appsv1.StatefulSet{Spec: appsv1.StatefulSetSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Volumes: []corev1.Volume{
		{Name: "data", PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "srv-data-aaaa"}}}}}}}
	tests := []struct {
		name    string
		sts     *appsv1.StatefulSet
		status  string
		pvcs    []corev1.PersistentVolumeClaim
		want    string
		wantErr bool
	}{
		{"the annotation decides", switched, "srv-data", []corev1.PersistentVolumeClaim{pvc("srv-data"), pvc("srv-data-aaaa")}, "srv-data-aaaa", false},
		{"a new server", nil, "", nil, "srv-data", false},
		{"a restore before its commit", &appsv1.StatefulSet{}, "", []corev1.PersistentVolumeClaim{pvc("srv-data"), pvc("srv-data-bbbb")}, "srv-data", false},
		{"a StatefulSet without the annotation", mounting, "", []corev1.PersistentVolumeClaim{pvc("srv-data-aaaa"), pvc("srv-data-bbbb")}, "srv-data-aaaa", false},
		{"a StatefulSet lost after a restore", nil, "srv-data-aaaa", []corev1.PersistentVolumeClaim{pvc("srv-data-aaaa"), pvc("srv-data-bbbb")}, "srv-data-aaaa", false},
		{"lost StatefulSet and status", nil, "", []corev1.PersistentVolumeClaim{gone, pvc("srv-data-aaaa")}, "srv-data-aaaa", false},
		{"a stale status", &appsv1.StatefulSet{}, "srv-data-cccc", []corev1.PersistentVolumeClaim{pvc("srv-data")}, "srv-data", false},
		{"several restored volumes", nil, "", []corev1.PersistentVolumeClaim{pvc("srv-data-aaaa"), pvc("srv-data-bbbb")}, "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := optest.Server()
			if tt.status != "" {
				srv.Status.Storage = &v1alpha1.StorageStatus{ClaimName: v1alpha1.ObjectName(tt.status)}
			}
			got, err := workload.ActiveClaim(srv, tt.sts, tt.pvcs)
			if got != tt.want || (err != nil) != tt.wantErr {
				t.Errorf("ActiveClaim = %q, %v; want %q", got, err, tt.want)
			}
		})
	}
}
