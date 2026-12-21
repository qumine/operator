// Package v1alpha1 contains the gateway.qumine.io/v1alpha1 API.
//
// The gateway routes Minecraft: Java Edition connections by the hostname in
// the client's handshake. It follows the Gateway API model: the platform team
// owns the GatewayClass and Gateway (listeners, addresses), and
// MinecraftRoutes attach to a Gateway through parentRefs. The gateway does not
// depend on the qumine.io API; the operator creates MinecraftRoutes for
// MinecraftServers, and self-hosters can write them by hand.
//
// +kubebuilder:object:generate=true
// +groupName=gateway.qumine.io
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// GroupName is the API group of this package.
const GroupName = "gateway.qumine.io"

var (
	// SchemeGroupVersion is the group version used to register these objects.
	SchemeGroupVersion = schema.GroupVersion{Group: GroupName, Version: "v1alpha1"}

	// SchemeBuilder registers the types of this package with a scheme.
	SchemeBuilder = runtime.NewSchemeBuilder(addKnownTypes)

	// AddToScheme adds the types of this package to a scheme.
	AddToScheme = SchemeBuilder.AddToScheme
)

func addKnownTypes(scheme *runtime.Scheme) error {
	scheme.AddKnownTypes(SchemeGroupVersion, &MinecraftRoute{}, &MinecraftRouteList{})
	metav1.AddToGroupVersion(scheme, SchemeGroupVersion)
	return nil
}
