package workload

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/kube"
)

func StatefulSetName(srv *v1alpha1.MinecraftServer) string { return srv.Name }
func PVCName(srv *v1alpha1.MinecraftServer) string         { return srv.Name + "-data" }
func AgentTokenName(srv *v1alpha1.MinecraftServer) string  { return srv.Name + "-agent" }
func PodName(srv *v1alpha1.MinecraftServer) string         { return srv.Name + "-0" }

// Selector includes the UID, so a recreated server with the same name never
// adopts the old server's Pod.
func Selector(srv *v1alpha1.MinecraftServer) map[string]string {
	return map[string]string{
		v1alpha1.LabelServerName: srv.Name,
		v1alpha1.LabelServerUID:  string(srv.UID),
	}
}

// OwnerReferences binds disposable resources to this server instance.
// World volumes have their own retention policy and must stay unowned.
func OwnerReferences(srv *v1alpha1.MinecraftServer) []metav1.OwnerReference {
	return []metav1.OwnerReference{*metav1.NewControllerRef(srv, v1alpha1.SchemeGroupVersion.WithKind("MinecraftServer"))}
}

func ObjectLabels(srv *v1alpha1.MinecraftServer, component string) map[string]string {
	l := Selector(srv)
	l[kube.LabelManagedBy] = kube.ManagedBy
	l[kube.LabelComponent] = component
	return l
}

func ObjectMeta(srv *v1alpha1.MinecraftServer, name, component string, owned bool) metav1.ObjectMeta {
	m := metav1.ObjectMeta{Name: name, Namespace: srv.Namespace, Labels: ObjectLabels(srv, component)}
	if owned {
		m.OwnerReferences = OwnerReferences(srv)
	}
	return m
}
