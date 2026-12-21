// Package v1alpha1 contains the qumine.io/v1alpha1 API.
//
// Users (people with kubectl, GitOps, UIs or control planes) write
// MinecraftServer, MinecraftBackup and MinecraftRestore objects and read
// their status; they never need to touch the Pods, StatefulSets, Services or
// PersistentVolumeClaims the operator creates. Cluster admins own the
// cluster-scoped MinecraftServerClass (infrastructure profiles),
// MinecraftRuntimeCatalog (runtime images) and MinecraftBackupLocation
// (backup storage) objects.
//
// +kubebuilder:object:generate=true
// +groupName=qumine.io
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// GroupName is the API group of this package.
const GroupName = "qumine.io"

var (
	// SchemeGroupVersion is the group version used to register these objects.
	SchemeGroupVersion = schema.GroupVersion{Group: GroupName, Version: "v1alpha1"}

	// SchemeBuilder registers the types of this package with a scheme.
	SchemeBuilder = runtime.NewSchemeBuilder(addKnownTypes)

	// AddToScheme adds the types of this package to a scheme.
	AddToScheme = SchemeBuilder.AddToScheme
)

func addKnownTypes(scheme *runtime.Scheme) error {
	scheme.AddKnownTypes(SchemeGroupVersion,
		&MinecraftServer{}, &MinecraftServerList{},
		&MinecraftServerClass{}, &MinecraftServerClassList{},
		&MinecraftRuntimeCatalog{}, &MinecraftRuntimeCatalogList{},
		&MinecraftBackupLocation{}, &MinecraftBackupLocationList{},
		&MinecraftBackup{}, &MinecraftBackupList{},
		&MinecraftRestore{}, &MinecraftRestoreList{},
	)
	metav1.AddToGroupVersion(scheme, SchemeGroupVersion)
	return nil
}
