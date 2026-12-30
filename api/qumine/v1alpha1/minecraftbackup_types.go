package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// BackupTrigger records why a backup was taken.
// +kubebuilder:validation:Enum=Manual;Scheduled;BeforeUpdate;BeforeRestore;Final
type BackupTrigger string

const (
	// BackupManual was requested by a person or a tool.
	BackupManual BackupTrigger = "Manual"
	// BackupScheduled was created by the server's backup schedule and is
	// pruned according to spec.backups.keep.
	BackupScheduled BackupTrigger = "Scheduled"
	// BackupBeforeUpdate was taken before a software change.
	BackupBeforeUpdate BackupTrigger = "BeforeUpdate"
	// BackupBeforeRestore was taken before a MinecraftRestore replaced the
	// server's data.
	BackupBeforeRestore BackupTrigger = "BeforeRestore"
	// BackupFinal was taken when the server was deleted.
	BackupFinal BackupTrigger = "Final"
)

// BackupCapturer is the component that captured a backup's data.
// +kubebuilder:validation:Enum=Agent;Operator
type BackupCapturer string

const (
	// BackupCapturedByAgent: captured by the agent of the running server.
	BackupCapturedByAgent BackupCapturer = "Agent"
	// BackupCapturedByOperator: captured by an operator Job from the stopped
	// volume.
	BackupCapturedByOperator BackupCapturer = "Operator"
)

// MinecraftBackup is a consistent backup of a server's data directory,
// stored in the MinecraftBackupLocation its server's class names when the
// backup starts. Running servers are backed up without stopping them,
// except Folia, native Bedrock and Pumpkin, whose saves cannot be paused: a
// backup of one of these waits until the server stops or sleeps, and is taken
// from the stopped volume. A restart is not enough, as the new Pod uses
// the volume right away; stop the server to back it up now.
//
// Backups are not owned by their server: they outlive it and are deleted,
// with their stored data, when status.expirationTime passes, when
// backups.keep prunes them, or when deleted. A Completed or Failed phase is
// final, and a Completed backup's artifact never changes. Completed
// ObjectStore backups can be downloaded through the operator's proxy API.
//
// Backups and restores of one server run one at a time, in creation order;
// deleting a Pending one cancels it.
//
// Deleting a namespace: delete its MinecraftServers first and wait until
// they are gone, or no final backups are taken. Object-store archives of
// backups deleted with a namespace are kept until their expirationTime, or
// for the location's orphanRetention; VolumeSnapshots are deleted with the
// namespace.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=mcbackup,categories=qumine;minecraft
// +kubebuilder:printcolumn:name="Server",type=string,JSONPath=`.spec.serverName`
// +kubebuilder:printcolumn:name="Trigger",type=string,JSONPath=`.spec.trigger`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Size",type=integer,JSONPath=`.status.sizeBytes`,priority=1
// +kubebuilder:printcolumn:name="Expires",type=date,JSONPath=`.status.expirationTime`,priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule=`!has(oldSelf.status) || !has(oldSelf.status.phase) || !(oldSelf.status.phase in ['Completed', 'Failed']) || (has(self.status) && has(self.status.phase) && self.status.phase == oldSelf.status.phase)`,message="the phase of a completed or failed backup is final"
// +kubebuilder:validation:XValidation:rule=`!has(oldSelf.spec.serverUID) || has(self.spec.serverUID)`,message="spec.serverUID cannot be removed"
// +kubebuilder:validation:XValidation:rule=`!has(self.status) || !has(self.status.objectStore) || (has(self.spec.serverUID) && self.status.objectStore.key.matches('/' + self.spec.serverUID + '/[^/]+$'))`,message="status.objectStore.key must end in <server UID>/<backup UID> of spec.serverUID"
type MinecraftBackup struct {
	metav1.TypeMeta `json:",inline"`
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// spec describes the backup to take.
	// +required
	Spec MinecraftBackupSpec `json:"spec"`

	// status is the observed state of the backup.
	// +optional
	Status MinecraftBackupStatus `json:"status,omitempty"`
}

// MinecraftBackupSpec describes a backup.
type MinecraftBackupSpec struct {
	// serverName is the MinecraftServer in the same namespace to back up.
	// +required
	// +kubebuilder:validation:XValidation:rule=`self == oldSelf`,message="serverName is immutable"
	ServerName ServerName `json:"serverName"`

	// serverUID pins the server: the backup fails if the server named
	// serverName has another UID. When omitted, the operator sets it when it
	// first sees the backup; tools should set it to close that window.
	// Pruning and UIs match backups to servers by it. Once set, it is
	// immutable.
	// +optional
	// +kubebuilder:validation:XValidation:rule=`self == oldSelf`,message="serverUID is immutable"
	ServerUID UID `json:"serverUID,omitempty"`

	// trigger records why the backup was taken. Defaults to Manual. Only the
	// operator may create backups with another trigger (enforced by a
	// ValidatingAdmissionPolicy the operator's installation includes).
	// +optional
	// +kubebuilder:default=Manual
	// +kubebuilder:validation:XValidation:rule=`self == oldSelf`,message="trigger is immutable"
	Trigger BackupTrigger `json:"trigger,omitempty"`

	// retainUntil asks the operator to delete the backup at this time. It may
	// be changed at any time, but cannot extend retention the class bounds
	// (see status.expirationTime). RFC 3339 in UTC or with an offset, with an
	// upper-case T and Z, as typed clients require.
	// +optional
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Format=date-time
	// +kubebuilder:validation:Pattern=`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,9})?(Z|[+-][0-9]{2}:[0-9]{2})$`
	RetainUntil *metav1.Time `json:"retainUntil,omitempty"`

	// holdUntil asks the operator to keep a completed backup until this time,
	// even past status.expirationTime, for example while something still
	// restores from it. A hold lasts at most seven days longer than
	// expirationTime was when the operator confirmed it; a retention of the
	// class shortened later doesn't shorten it. It takes effect once
	// status.heldUntil is set while status.observedGeneration equals
	// metadata.generation. It does not prevent deleting the backup or its
	// namespace. RFC 3339 in UTC or with an offset, with an upper-case T and Z,
	// as typed clients require.
	// +optional
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Format=date-time
	// +kubebuilder:validation:Pattern=`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,9})?(Z|[+-][0-9]{2}:[0-9]{2})$`
	HoldUntil *metav1.Time `json:"holdUntil,omitempty"`
}

// Condition types and reasons of a MinecraftBackup.
const (
	// BackupConditionSucceeded is True once the backup completed and False
	// once it failed.
	BackupConditionSucceeded = "Succeeded"

	BackupReasonServerNotFound    = "ServerNotFound"
	BackupReasonServerUIDMismatch = "ServerUIDMismatch"
	BackupReasonNoBackupLocation  = "NoBackupLocation"
	// BackupReasonUploadFailed is the reason for every other failure,
	// whether or not anything was uploaded: also for a snapshot that failed,
	// an archive that did not verify and a backup deleted while it ran. The
	// condition's message has the cause.
	BackupReasonUploadFailed = "UploadFailed"
)

// MinecraftBackupStatus is the observed state of a MinecraftBackup. A
// Completed backup always records what a restore needs.
// +kubebuilder:validation:XValidation:rule=`!has(self.phase) || self.phase != 'Completed' || (has(self.locationName) && has(self.capturedBy) && has(self.method))`,message="a completed backup must record locationName, capturedBy and method"
// +kubebuilder:validation:XValidation:rule=`!has(self.phase) || self.phase != 'Completed' || !has(self.method) || self.method != 'ObjectStore' || (has(self.objectStore) && has(self.objectStore.checksum) && !has(self.volumeSnapshot))`,message="a completed object-store backup must record its location and verified checksum, and no snapshot"
// +kubebuilder:validation:XValidation:rule=`!has(self.phase) || self.phase != 'Completed' || !has(self.method) || self.method != 'VolumeSnapshot' || (has(self.volumeSnapshot) && !has(self.objectStore))`,message="a completed snapshot backup must record its VolumeSnapshot, and no object-store location"
// +kubebuilder:validation:XValidation:rule=`!has(oldSelf.phase) || oldSelf.phase != 'Completed' || (self.locationName == oldSelf.locationName && self.capturedBy == oldSelf.capturedBy && self.method == oldSelf.method && (!has(oldSelf.objectStore) || self.objectStore == oldSelf.objectStore) && (!has(oldSelf.volumeSnapshot) || self.volumeSnapshot == oldSelf.volumeSnapshot) && has(self.runtime) == has(oldSelf.runtime) && (!has(self.runtime) || self.runtime == oldSelf.runtime) && has(self.sizeBytes) == has(oldSelf.sizeBytes) && (!has(self.sizeBytes) || self.sizeBytes == oldSelf.sizeBytes))`,message="the artifact of a completed backup cannot change"
type MinecraftBackupStatus struct {
	// observedGeneration is the spec generation the status was computed for.
	// +optional
	// +kubebuilder:validation:Minimum=0
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// phase of the backup.
	// +optional
	Phase OperationPhase `json:"phase,omitempty"`

	// conditions describe the backup state.
	// +optional
	// +listType=map
	// +listMapKey=type
	// +kubebuilder:validation:MaxItems=8
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// startTime is when the backup started.
	// +optional
	StartTime *metav1.Time `json:"startTime,omitempty"`

	// completionTime is when the backup completed or failed.
	// +optional
	CompletionTime *metav1.Time `json:"completionTime,omitempty"`

	// expirationTime is when the operator deletes the backup: the earliest of
	// spec.retainUntil and the class's bound, which is completionTime plus
	// automaticBackupRetention for BeforeUpdate and BeforeRestore backups,
	// completionTime plus finalBackupRetention for Final backups, and the
	// server's deletion plus finalBackupRetention for other backups of a
	// deleted server. Failed backups expire a week after they failed. Unset
	// when none applies: the backup is kept until deleted or, if Scheduled,
	// pruned by backups.keep.
	// +optional
	ExpirationTime *metav1.Time `json:"expirationTime,omitempty"`

	// heldUntil is how long the operator holds the backup for spec.holdUntil:
	// it neither expires nor is pruned before. It can be earlier than
	// spec.holdUntil, which is bounded. Unset without a hold that lasts.
	// +optional
	HeldUntil *metav1.Time `json:"heldUntil,omitempty"`

	// capturedBy records who captured the data: the agent of the running server
	// (Agent), or the operator from the stopped volume (Operator). Only Operator
	// backups are independent of the server's plugin and mod code.
	// +optional
	CapturedBy BackupCapturer `json:"capturedBy,omitempty"`

	// locationName is the MinecraftBackupLocation the backup is stored in,
	// taken from the class when the backup started.
	// +optional
	LocationName ObjectName `json:"locationName,omitempty"`

	// method of the location, recorded when the backup started.
	// +optional
	Method BackupMethod `json:"method,omitempty"`

	// objectStore is the archive, for method ObjectStore.
	// +optional
	ObjectStore *BackupObjectStatus `json:"objectStore,omitempty"`

	// volumeSnapshot is the VolumeSnapshot, for method VolumeSnapshot,
	// pinned by UID. It lives in the backup's namespace and is deleted with
	// it.
	// +optional
	VolumeSnapshot *VolumeSnapshotReference `json:"volumeSnapshot,omitempty"`

	// uploadedBytes is how much of the archive of a running server its agent
	// has uploaded so far. It grows by whole parts, so a small archive has none
	// until it is complete, and says nothing of the archive's final size. Only
	// set while the backup runs.
	// +optional
	// +kubebuilder:validation:Minimum=0
	UploadedBytes int64 `json:"uploadedBytes,omitempty"`

	// sizeBytes is the size of the stored backup.
	// +optional
	// +kubebuilder:validation:Minimum=0
	SizeBytes int64 `json:"sizeBytes,omitempty"`

	// runtime that last ran the world. Restoring requires a runtime with at
	// least runtime.dataVersion.
	// +optional
	Runtime *RuntimeStatus `json:"runtime,omitempty"`

	// contentSHA256 is the fingerprint of the software, addons and packs that
	// last ran this world successfully, or of the failed update if unready is
	// true. spec.recovery needs a server spec that matches it. It contains no
	// URLs or credentials.
	// +optional
	// +kubebuilder:validation:Pattern=`^[a-f0-9]{64}$`
	ContentSHA256 string `json:"contentSHA256,omitempty"`

	// unready is true if an update had started on the world without accepting
	// players. Use such a backup for diagnosis, not as a known-good version.
	// +optional
	Unready bool `json:"unready,omitempty"`
}

// VolumeSnapshotReference identifies a VolumeSnapshot in the backup's
// namespace.
type VolumeSnapshotReference struct {
	// name of the VolumeSnapshot.
	// +required
	Name ObjectName `json:"name"`

	// uid of the VolumeSnapshot.
	// +required
	UID UID `json:"uid"`
}

// BackupObjectStatus is a backup archive in the bucket of the backup's
// location.
type BackupObjectStatus struct {
	// key is the complete object key,
	// <prefix>/<namespace>/<server UID>/<backup UID>, with the location's
	// prefix as it was when the backup started; nothing is prepended to it.
	// +required
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:Pattern=`^([A-Za-z0-9!_.*'()-]+/)*[a-z0-9]([-a-z0-9]*[a-z0-9])?/[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}/[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`
	// +kubebuilder:validation:XValidation:rule=`!self.split('/').exists(s, s == '.' || s == '..')`,message="key must not contain . or .. segments"
	Key string `json:"key"`

	// captured is the archive that the server's agent or the backup Job says it
	// uploaded, recorded before the upload was completed. The backup completes
	// only if the verified archive is the same. It is gone once the backup is
	// completed.
	// +optional
	Captured *CapturedArchive `json:"captured,omitempty"`

	// checksum of the archive as verified by the operator before it marked
	// the backup Completed. Restores verify it again before replacing data.
	// +optional
	Checksum Checksum `json:"checksum,omitempty"`
}

// CapturedArchive describes an uploaded archive.
type CapturedArchive struct {
	// sha256 of the archive.
	// +required
	// +kubebuilder:validation:Pattern=`^[a-f0-9]{64}$`
	SHA256 string `json:"sha256"`

	// sizeBytes is the archive's size.
	// +required
	// +kubebuilder:validation:Minimum=1
	SizeBytes int64 `json:"sizeBytes"`

	// parts is how many parts it was uploaded in.
	// +required
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=10000
	Parts int32 `json:"parts"`
}

// MinecraftBackupList is a list of MinecraftBackup.
// +kubebuilder:object:root=true
type MinecraftBackupList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []MinecraftBackup `json:"items"`
}
