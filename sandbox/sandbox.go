// Package sandbox is what every Pod that runs tenant code gets: restricted
// security contexts, the operator's CA bundle and image pull secret, and
// NetworkPolicy rules with the egress deny list.
package sandbox

import (
	corev1 "k8s.io/api/core/v1"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
	runtimev1 "github.com/qumine/operator/api/runtime/v1"
)

// RestrictedPodSecurity and RestrictedContainerSecurity apply to every Pod
// that runs plugin, mod or archive code: the server, its Jobs and its files
// Pod.
func RestrictedPodSecurity() *corev1.PodSecurityContext {
	return &corev1.PodSecurityContext{
		RunAsNonRoot:        new(true),
		RunAsUser:           new(int64(runtimev1.RunAsUser)),
		RunAsGroup:          new(int64(runtimev1.RunAsUser)),
		FSGroup:             new(int64(runtimev1.RunAsUser)),
		FSGroupChangePolicy: new(corev1.FSGroupChangeOnRootMismatch),
		SeccompProfile:      &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
}

func RestrictedContainerSecurity() *corev1.SecurityContext {
	return &corev1.SecurityContext{
		AllowPrivilegeEscalation: new(false),
		ReadOnlyRootFilesystem:   new(true),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
	}
}

// CABundleName is the copy of the operator's CA bundle in a server's namespace.
const CABundleName = "qumine-ca-bundle"

// CADir is where a CA bundle is mounted. Go programs (the agent) read it
// through SSL_CERT_DIR in addition to the system roots.
const CADir = "/etc/qumine/ca"

// AddCABundle mounts configMap. Jobs mount it optional: the operator's
// bundle, and so its copy, may be configured but missing, and a Job must
// not wait for it.
func AddCABundle(spec *corev1.PodSpec, configMap string, optional bool) {
	if configMap == "" {
		return
	}
	src := &corev1.ConfigMapVolumeSource{Name: configMap}
	if optional {
		src.Optional = new(true)
	}
	spec.Volumes = append(spec.Volumes, corev1.Volume{Name: "ca-bundle", ConfigMap: src})
	for i := range spec.Containers {
		c := &spec.Containers[i]
		c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: "ca-bundle", MountPath: CADir, ReadOnly: true})
		c.Env = append(c.Env, corev1.EnvVar{Name: "SSL_CERT_DIR", Value: CADir + ":/etc/ssl/certs"})
	}
}

// NamespaceCABundle names the copy the server controller keeps in server
// namespaces.
func NamespaceCABundle(operatorBundle string) string {
	if operatorBundle == "" {
		return ""
	}
	return CABundleName
}

// PullSecretName is the copy of catalog's image pull secret in a server's
// namespace.
func PullSecretName(catalog *v1alpha1.MinecraftRuntimeCatalog) string {
	return "qumine-pull-" + catalog.Name
}
