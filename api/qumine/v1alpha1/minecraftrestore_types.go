package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// MinecraftRestore replaces the data directory of an existing server: from a
// backup, from an archive, or with a new world ("reset").
//
// The operator stops the server, takes a safety backup (unless disabled) and
// restores into a new volume, so the old data stays intact until the
// restored data is in place; then the server returns to its runStrategy.
// Operations on one server run one at a time, in creation order. A
// Completed or Failed phase is final; the object can be deleted afterwards.
//
// Before replacing anything, the operator checks the server's spec.software
// against the restored world with the rules of a software change, and fails
// the restore (IncompatibleSoftware, DowngradeRejected) if it does not fit.
// To restore a backup made with other software or an older version, first
// set spec.software to match it (it is held back while the current world is
// in place), then restore, for example to roll back an upgrade from its
// BeforeUpdate backup. A reset to a new world accepts any software.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=mcrestore,categories=qumine;minecraft
// +kubebuilder:printcolumn:name="Server",type=string,JSONPath=`.spec.serverName`
// +kubebuilder:printcolumn:name="Backup",type=string,JSONPath=`.spec.source.backup.name`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule=`!has(oldSelf.status) || !has(oldSelf.status.phase) || !(oldSelf.status.phase in ['Completed', 'Failed']) || (has(self.status) && has(self.status.phase) && self.status.phase == oldSelf.status.phase)`,message="the phase of a completed or failed restore is final"
type MinecraftRestore struct {
	metav1.TypeMeta `json:",inline"`
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// spec describes the restore. It is immutable.
	// +required
	Spec MinecraftRestoreSpec `json:"spec"`

	// status is the observed state of the restore.
	// +optional
	Status MinecraftRestoreStatus `json:"status,omitempty"`
}

// MinecraftRestoreSpec describes a restore. A restore destroys data, so the
// server and a backup source are pinned by UID.
// +kubebuilder:validation:XValidation:rule=`self.serverName == oldSelf.serverName && self.source == oldSelf.source && has(self.expectedSelection) == has(oldSelf.expectedSelection) && (!has(self.expectedSelection) || self.expectedSelection == oldSelf.expectedSelection) && has(self.safetyBackup) == has(oldSelf.safetyBackup) && (!has(self.safetyBackup) || self.safetyBackup == oldSelf.safetyBackup) && (!has(oldSelf.serverUID) || (has(self.serverUID) && self.serverUID == oldSelf.serverUID))`,message="spec is immutable (serverUID can only be set once); create a new MinecraftRestore instead"
// +kubebuilder:validation:XValidation:rule=`!has(self.resetDimension) || (has(self.source.backup) && has(self.safetyBackup) && self.safetyBackup && !has(self.expectedSelection))`,message="terrain reset requires a backup source and safety backup outside version recovery"
// +kubebuilder:validation:XValidation:rule=`has(self.resetDimension) == has(oldSelf.resetDimension) && (!has(self.resetDimension) || self.resetDimension == oldSelf.resetDimension)`,message="resetDimension is immutable"
// +kubebuilder:validation:XValidation:rule=`!has(self.expectedPackImportClaim) || has(self.expectedSelection)`,message="expectedPackImportClaim requires expectedSelection"
// +kubebuilder:validation:XValidation:rule=`has(self.expectedPackImportClaim) == has(oldSelf.expectedPackImportClaim) && (!has(self.expectedPackImportClaim) || self.expectedPackImportClaim == oldSelf.expectedPackImportClaim)`,message="expectedPackImportClaim is immutable"
type MinecraftRestoreSpec struct {
	// resetDimension regenerates terrain, entities and points of interest
	// in one dimension of a restored Java archive. The saved copy is unchanged.
	// +optional
	// +kubebuilder:validation:Enum=nether;end
	ResetDimension string `json:"resetDimension,omitempty"`

	// serverName is the MinecraftServer in the same namespace whose data is
	// replaced.
	// +required
	ServerName ServerName `json:"serverName"`

	// serverUID pins the server: the restore fails if the server named
	// serverName has another UID, checked again right before data is
	// replaced. When omitted, the operator sets it when it first sees the
	// restore; tools should set it to close that window.
	// +optional
	ServerUID UID `json:"serverUID,omitempty"`

	// source of the new data.
	// +required
	Source DataSource `json:"source"`

	// expectedSelection is set by spec.recovery. The controller rechecks the
	// authorized runtime and managed content immediately before commitment.
	// +optional
	// +kubebuilder:validation:Pattern=`^[a-f0-9]{64}$`
	ExpectedSelection string `json:"expectedSelection,omitempty"`

	// expectedPackImportClaim pins the class-selected ZIP source verified
	// before recovery. It is independent of the saved content identity.
	// +optional
	ExpectedPackImportClaim ObjectName `json:"expectedPackImportClaim,omitempty"`

	// safetyBackup first takes a MinecraftBackup (trigger BeforeRestore) of
	// the current data from the stopped volume. Defaults to true. Without a
	// backup location in the server's class, the restore then fails
	// (NoBackupLocation) before touching any data; set it to false to
	// restore anyway.
	// +optional
	// +kubebuilder:default=true
	SafetyBackup *bool `json:"safetyBackup,omitempty"`
}

// Condition types and reasons of a MinecraftRestore.
const (
	// RestoreConditionSucceeded is True once the restore completed and False
	// once it failed.
	RestoreConditionSucceeded = "Succeeded"

	RestoreReasonServerNotFound     = "ServerNotFound"
	RestoreReasonServerUIDMismatch  = "ServerUIDMismatch"
	RestoreReasonBackupNotFound     = "BackupNotFound"
	RestoreReasonBackupUIDMismatch  = "BackupUIDMismatch"
	RestoreReasonBackupNotComplete  = "BackupNotComplete"
	RestoreReasonNoBackupLocation   = "NoBackupLocation"
	RestoreReasonSafetyBackupFailed = "SafetyBackupFailed"
	RestoreReasonDownloadFailed     = "DownloadFailed"
	// RestoreReasonDowngradeRejected: the restored world was saved with a
	// newer data version than the server's spec.software writes.
	RestoreReasonDowngradeRejected = "DowngradeRejected"
	// RestoreReasonIncompatibleSoftware: the restored world was saved by
	// software that the server's spec.software cannot run without corrupting
	// it (the same rules as for software.type changes).
	RestoreReasonIncompatibleSoftware = "IncompatibleSoftware"
	RestoreReasonChecksumMismatch     = "ChecksumMismatch"
)

// MinecraftRestoreStatus is the observed state of a MinecraftRestore.
type MinecraftRestoreStatus struct {
	// observedGeneration is the spec generation the status was computed for.
	// +optional
	// +kubebuilder:validation:Minimum=0
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// phase of the restore.
	// +optional
	Phase OperationPhase `json:"phase,omitempty"`

	// conditions describe the restore state.
	// +optional
	// +listType=map
	// +listMapKey=type
	// +kubebuilder:validation:MaxItems=8
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// startTime is when the restore started.
	// +optional
	StartTime *metav1.Time `json:"startTime,omitempty"`

	// completionTime is when the restore completed or failed.
	// +optional
	CompletionTime *metav1.Time `json:"completionTime,omitempty"`

	// safetyBackup is the backup taken before the data was replaced.
	// +optional
	SafetyBackup *BackupReferenceStatus `json:"safetyBackup,omitempty"`
}

// MinecraftRestoreList is a list of MinecraftRestore.
// +kubebuilder:object:root=true
type MinecraftRestoreList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []MinecraftRestore `json:"items"`
}
