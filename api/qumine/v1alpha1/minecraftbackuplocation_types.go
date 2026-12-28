package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// MinecraftBackupLocation is where backups are stored: an S3-compatible
// bucket or CSI volume snapshots. Backups record only the location's name
// and their own key, so editing a location applies to every backup in it:
// to migrate, copy the objects with their keys unchanged, then point the
// location at the new store. To send only new backups elsewhere, create a
// second location and change the classes. A location in use cannot be
// deleted.
//
// Only the operator and its Jobs in its own namespace read the credentials;
// whatever touches a server's data gets pre-signed URLs for a single object.
// The store must support multipart uploads, pre-signed URLs and server-side
// copy. Once a day the operator deletes archives that no MinecraftBackup in
// this cluster references and whose expiry has passed, so never share a
// bucket and prefix between operator installations.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=mcbl;mclocation,categories=qumine;minecraft
// +kubebuilder:printcolumn:name="Method",type=string,JSONPath=`.spec.method`
// +kubebuilder:printcolumn:name="Bucket",type=string,JSONPath=`.spec.objectStore.bucket`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type MinecraftBackupLocation struct {
	metav1.TypeMeta `json:",inline"`
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// spec defines the location.
	// +required
	Spec MinecraftBackupLocationSpec `json:"spec"`

	// status is the observed state of the location.
	// +optional
	Status MinecraftBackupLocationStatus `json:"status,omitempty"`
}

// MinecraftBackupLocationSpec defines a backup location.
// +kubebuilder:validation:XValidation:rule=`(self.method == 'ObjectStore') == has(self.objectStore)`,message="objectStore must be set if and only if method is ObjectStore"
// +kubebuilder:validation:XValidation:rule=`self.method == 'VolumeSnapshot' || !has(self.volumeSnapshotClassName)`,message="volumeSnapshotClassName is only valid for method VolumeSnapshot"
type MinecraftBackupLocationSpec struct {
	// method is how backups are stored: ObjectStore archives them in an
	// S3-compatible bucket, and VolumeSnapshot takes CSI snapshots, which stay
	// in the cluster's storage. It is immutable, because the backups stored in a
	// location record its method.
	// +required
	// +kubebuilder:validation:XValidation:rule=`self == oldSelf`,message="method is immutable"
	Method BackupMethod `json:"method"`

	// objectStore is the bucket for method ObjectStore.
	// +optional
	ObjectStore *ObjectStoreLocation `json:"objectStore,omitempty"`

	// volumeSnapshotClassName for method VolumeSnapshot. When omitted, the
	// default VolumeSnapshotClass of the volume's driver is used.
	// +optional
	VolumeSnapshotClassName *ObjectName `json:"volumeSnapshotClassName,omitempty"`

	// orphanRetention is how long an archive whose MinecraftBackup
	// disappeared without an expiration (its namespace was deleted before
	// its server) is kept before the sweep deletes it. Defaults to 720h
	// (30 days).
	// +optional
	// +kubebuilder:default="720h0m0s"
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:XValidation:rule=`duration(self) >= duration('1h') && duration(self) <= duration('8760h')`,message="orphanRetention must be between 1h and 8760h"
	OrphanRetention *metav1.Duration `json:"orphanRetention,omitempty"`
}

// ObjectStoreLocation is an S3-compatible bucket, a key prefix and the
// credentials to reach them.
type ObjectStoreLocation struct {
	// endpoint of the S3-compatible API. When omitted, AWS S3 is used.
	// Pre-signed URLs point at it, so server Pods must reach it: under the
	// Internet egress policy, through a public address or one the operator's
	// --egress-allow-cidrs permits.
	// +optional
	Endpoint HTTPSURL `json:"endpoint,omitempty"`

	// bucket name.
	// +required
	// +kubebuilder:validation:MinLength=3
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9][a-z0-9.-]*[a-z0-9]$`
	// +kubebuilder:validation:XValidation:rule=`!self.contains('..')`,message="bucket must not contain consecutive dots"
	Bucket string `json:"bucket"`

	// region of the bucket.
	// +optional
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^[a-z0-9-]+$`
	Region string `json:"region,omitempty"`

	// usePathStyle addresses the bucket in the path instead of the host
	// name, as most self-hosted S3-compatible stores require.
	// +optional
	UsePathStyle bool `json:"usePathStyle,omitempty"`

	// prefix of the object keys of new backups, without a trailing slash and
	// without "." or ".." segments. Backups record their complete key, so
	// changing the prefix only affects new backups. Never share a bucket and
	// prefix between operator installations: each deletes the other's archives.
	// +optional
	// +kubebuilder:validation:MaxLength=256
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9!_.*'()-]+(/[A-Za-z0-9!_.*'()-]+)*$`
	// +kubebuilder:validation:XValidation:rule=`!self.split('/').exists(s, s == '.' || s == '..')`,message="prefix must not contain . or .. segments"
	Prefix string `json:"prefix,omitempty"`

	// credentialsSecretRef references a Secret in the operator's namespace
	// with the keys AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY. Only the
	// operator and its Jobs there read it. Backups do not record it, so it
	// can be rotated at any time.
	// +required
	CredentialsSecretRef OperatorSecretReference `json:"credentialsSecretRef"`
}

// OperatorSecretReference references a Secret in the operator's namespace
// (qumine-system by default), so the operator never needs to read Secrets
// elsewhere.
type OperatorSecretReference struct {
	// name of the Secret.
	// +required
	Name ObjectName `json:"name"`
}

// Condition types and reasons of a MinecraftBackupLocation.
const (
	// BackupLocationConditionReady is True when the operator can reach the
	// bucket with the credentials, or the VolumeSnapshotClass exists.
	BackupLocationConditionReady = "Ready"

	// BackupLocationConditionSwept is False when the last sweep for expired
	// archives failed.
	BackupLocationConditionSwept = "Swept"

	BackupLocationReasonCredentialsMissing    = "CredentialsMissing"
	BackupLocationReasonBucketUnreachable     = "BucketUnreachable"
	BackupLocationReasonSnapshotClassNotFound = "SnapshotClassNotFound"
	BackupLocationReasonSweepFailed           = "SweepFailed"
)

// MinecraftBackupLocationStatus is the observed state of a
// MinecraftBackupLocation.
type MinecraftBackupLocationStatus struct {
	// observedGeneration is the spec generation the status was computed for.
	// +optional
	// +kubebuilder:validation:Minimum=0
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// conditions describe the location state.
	// +optional
	// +listType=map
	// +listMapKey=type
	// +kubebuilder:validation:MaxItems=8
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// lastSweepTime is when the last sweep for expired archives completed.
	// +optional
	LastSweepTime *metav1.Time `json:"lastSweepTime,omitempty"`

	// orphanedArchives is the number of archives the last sweep found
	// without a MinecraftBackup and kept because they had not expired.
	// +optional
	// +kubebuilder:validation:Minimum=0
	OrphanedArchives int64 `json:"orphanedArchives,omitempty"`
}

// MinecraftBackupLocationList is a list of MinecraftBackupLocation.
// +kubebuilder:object:root=true
type MinecraftBackupLocationList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []MinecraftBackupLocation `json:"items"`
}
