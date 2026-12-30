package kube

// Labels of the objects the operator creates.
const (
	LabelComponent = "app.kubernetes.io/component"
	LabelManagedBy = "app.kubernetes.io/managed-by"
	ManagedBy      = "qumine-operator"

	// LabelOperation holds the UID of the backup or restore a Job works for.
	LabelOperation = "qumine.io/operation"
	// LabelJobServer names the server a Job works on. Job Pods do not carry
	// the server's selector labels, so its Service never routes players to
	// them and its NetworkPolicy does not apply to them.
	LabelJobServer = "qumine.io/job-server"

	// LabelDownloads is DownloadsCache on Pods that ask the download cache, so
	// that its own NetworkPolicy can admit those alone.
	LabelDownloads = "qumine.io/downloads"
	DownloadsCache = "cache"
)
