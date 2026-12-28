package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// MinecraftRuntimeCatalog maps software versions to runtime images, each
// including the agent and the selected server runtime. Replacing the
// image of an entry rolls it out to the servers that use it, according to
// their class's lifecycle.updatePolicy.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,shortName=mcrc;mccatalog,categories=qumine;minecraft
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type MinecraftRuntimeCatalog struct {
	metav1.TypeMeta `json:",inline"`
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// spec lists the images of the catalog.
	// +required
	Spec MinecraftRuntimeCatalogSpec `json:"spec"`
}

// MinecraftRuntimeCatalogSpec lists the images of a catalog.
type MinecraftRuntimeCatalogSpec struct {
	// images provides one default per distribution and game version.
	// With javaRuntimes, other versions and loader builds may be resolved.
	// Publish curated versions (releases and the snapshots you support),
	// not every version Mojang ever released; a class family that needs
	// more uses several catalogs.
	// +required
	// +listType=map
	// +listMapKey=type
	// +listMapKey=version
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=1024
	Images []RuntimeImage `json:"images"`

	// javaRuntimes opts this catalog into on-demand resolution of versions
	// and loader builds that images does not list. It covers the Java
	// software types that have an entry in images that is not deprecated. Any
	// javaRuntimes entry also permits other Pumpkin versions, which run in
	// the image of the catalog's own Pumpkin entry. Omit this field to permit
	// only the exact entries of images.
	// +optional
	// +listType=map
	// +listMapKey=javaMajor
	// +kubebuilder:validation:MaxItems=16
	JavaRuntimes []JavaRuntime `json:"javaRuntimes,omitempty"`

	// imagePullSecretRef references a kubernetes.io/dockerconfigjson Secret
	// in the operator's namespace, for a private registry. The operator
	// copies it into every namespace that runs an image from this catalog,
	// where anyone with access to the namespace can read it (server Pods
	// cannot): use a pull-only token.
	// +optional
	ImagePullSecretRef *OperatorSecretReference `json:"imagePullSecretRef,omitempty"`
}

// JavaRuntime is a digest-pinned image capable of checking an unlisted
// selection and reporting its exact installation without starting a game.
type JavaRuntime struct {
	// javaMajor is the Java major version of the image. The image serves the
	// game versions that need this Java version.
	// +required
	// +kubebuilder:validation:Minimum=8
	// +kubebuilder:validation:Maximum=255
	JavaMajor int32 `json:"javaMajor"`
	// image reference, pinned by digest.
	// +required
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:Pattern=`^[\x21-\x3f\x41-\x7e]+@sha256:[a-f0-9]{64}$`
	Image string `json:"image"`
}

// RuntimeImage is the runtime image of one software type and version. An
// entry's dataVersion cannot decrease.
// +kubebuilder:validation:XValidation:rule=`self.dataVersion >= oldSelf.dataVersion`,message="dataVersion of a catalog entry must not decrease"
// +kubebuilder:validation:XValidation:rule=`has(self.loaderVersion) == (self.type in ['Fabric', 'Quilt', 'Forge', 'NeoForge'])`,message="loaderVersion is required for Fabric, Quilt, Forge and NeoForge and forbidden otherwise"
// +kubebuilder:validation:XValidation:rule=`(self.type in ['Bedrock', 'Pumpkin']) == (self.dataVersion == 0)`,message="dataVersion must be zero for native worlds and positive for Java worlds"
type RuntimeImage struct {
	// type of the server software.
	// +required
	Type SoftwareType `json:"type"`

	// version of the game.
	// +required
	Version GameVersion `json:"version"`

	// image reference, pinned by digest.
	// +required
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:Pattern=`^[\x21-\x3f\x41-\x7e]+@sha256:[a-f0-9]{64}$`
	Image string `json:"image"`

	// dataVersion is the world data version this game version writes
	// (Minecraft's DataVersion). The operator uses it to refuse world
	// downgrades. Bedrock and Pumpkin have separate world formats and use zero.
	// +required
	// +kubebuilder:validation:Minimum=0
	DataVersion int32 `json:"dataVersion"`

	// loaderVersion pins the Fabric, Quilt, Forge or NeoForge loader. Required
	// for these software types and forbidden for others. Different games
	// may use the same image digest and have different loader pins.
	// +optional
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^[0-9A-Za-z][0-9A-Za-z._+-]*$`
	LoaderVersion string `json:"loaderVersion,omitempty"`

	// build identifies the exact bundled distribution build, if known.
	// +optional
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^[0-9A-Za-z][0-9A-Za-z._+-]*$`
	Build string `json:"build,omitempty"`

	// deprecated entries cannot be selected by new servers or by a change of
	// spec.software. Servers already on them keep working, and edits to
	// their other fields are still accepted. An entry that is removed
	// altogether behaves the same for servers already on it: they keep
	// starting from status.runtime.image.
	// +optional
	Deprecated bool `json:"deprecated,omitempty"`
}

// MinecraftRuntimeCatalogList is a list of MinecraftRuntimeCatalog.
// +kubebuilder:object:root=true
type MinecraftRuntimeCatalogList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []MinecraftRuntimeCatalog `json:"items"`
}
