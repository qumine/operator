// Package backup reconciles MinecraftBackups: it captures a server's data
// through its agent, a Job or a CSI snapshot, uploads, verifies and stores
// the archive, and keeps it until it expires.
package backup

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	agentv1 "github.com/qumine/operator/api/agent/v1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
	runtimev1 "github.com/qumine/operator/api/runtime/v1"

	"github.com/qumine/operator/agent"
	"github.com/qumine/operator/kube"
	"github.com/qumine/operator/objectstore"
	"github.com/qumine/operator/queue"
	"github.com/qumine/operator/resolve"
	"github.com/qumine/operator/server"
	"github.com/qumine/operator/serverclass"
	"github.com/qumine/operator/workload"
)

const (
	// Finalizer deletes the backup's data with it.
	Finalizer = "qumine.io/backup"

	// Operator-owned annotations on a MinecraftBackup. Users can write them
	// too, so none of them names storage the operator acts on.
	AnnotationUploadID   = "qumine.io/upload-id"
	annClass             = "qumine.io/class"
	annAgentStarted      = "qumine.io/agent-started"
	AnnotationOrphanedAt = "qumine.io/orphaned-at"

	// partSize is the default part size; uploads over maxParts parts use
	// larger parts, up to agentv1.MaxPartSize.
	partSize     = 64 << 20
	maxParts     = 1000
	uploadURLTTL = 6 * time.Hour

	backupPollInterval = 5 * time.Second

	defaultAutomaticRetention = 168 * time.Hour
	defaultFinalRetention     = 720 * time.Hour
	failedRetention           = 168 * time.Hour
)

var backupGVK = v1alpha1.SchemeGroupVersion.WithKind("MinecraftBackup")

type Reconciler struct {
	client.Client
	// APIReader reads, uncached, Leases and Jobs the cache does not hold, and
	// the Pods and StatefulSet a capture must not see stale.
	APIReader         client.Reader
	Agents            *agent.Keyring
	AgentClient       agentClient
	Stores            func(ctx context.Context, loc *v1alpha1.MinecraftBackupLocation) (Bucket, error)
	OperatorNamespace string
	// OperatorImage runs verification Jobs.
	OperatorImage string
	CABundle      string
}

func (r *Reconciler) Reconcile(ctx context.Context, req reconcile.Request) (ctrl.Result, error) {
	return kube.RequeueOnConflict(r.reconcile(ctx, req))
}

func (r *Reconciler) reconcile(ctx context.Context, req reconcile.Request) (res ctrl.Result, err error) {
	defer func() {
		if errors.Is(err, errCaptureLive) {
			res, err = ctrl.Result{RequeueAfter: backupPollInterval}, nil
		}
	}()
	var b v1alpha1.MinecraftBackup
	if err := r.Get(ctx, req.NamespacedName, &b); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !b.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, &b)
	}
	if queue.Done(b.Status.Phase) {
		return r.retain(ctx, &b)
	}
	if err := kube.SetFinalizer(ctx, r.Client, &b, Finalizer, true); err != nil {
		return ctrl.Result{}, err
	}

	// A failure decided by an earlier pass, whose cleanup is retried.
	if c := meta.FindStatusCondition(b.Status.Conditions, v1alpha1.BackupConditionSucceeded); b.Status.Phase == v1alpha1.OperationRunning &&
		c != nil && c.Status == metav1.ConditionFalse {
		return ctrl.Result{}, r.fail(ctx, &b, c.Reason, c.Message)
	}
	if b.Status.Phase == v1alpha1.OperationRunning && b.Status.Method == v1alpha1.BackupObjectStore {
		return r.runObjectStore(ctx, &b)
	}
	// After the cut the snapshot no longer needs the server, its class or
	// the location.
	if b.Status.Phase == v1alpha1.OperationRunning && b.Status.Method == v1alpha1.BackupVolumeSnapshot && b.Status.VolumeSnapshot != nil {
		return r.runSnapshot(ctx, &b, nil, nil)
	}
	srv, class, err := r.subject(ctx, &b)
	if err != nil || srv == nil {
		return ctrl.Result{}, err
	}
	locName := cmp.Or(b.Status.LocationName, class.Spec.Backups.LocationName)
	loc := &v1alpha1.MinecraftBackupLocation{}
	found, err := kube.Get(ctx, r.Client, types.NamespacedName{Name: string(locName)}, loc)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !found {
		return ctrl.Result{}, r.fail(ctx, &b, v1alpha1.BackupReasonNoBackupLocation, fmt.Sprintf("MinecraftBackupLocation %q does not exist", locName))
	}

	if b.Status.Phase == "" || b.Status.Phase == v1alpha1.OperationPending {
		return r.start(ctx, &b, srv, class, loc)
	}
	return r.runSnapshot(ctx, &b, srv, loc)
}

// subject reads the server and class a backup is taken of, and fails the
// backup when they are gone. A nil server also ends the pass after UID pinning.
func (r *Reconciler) subject(ctx context.Context, b *v1alpha1.MinecraftBackup) (*v1alpha1.MinecraftServer, *v1alpha1.MinecraftServerClass, error) {
	srv := &v1alpha1.MinecraftServer{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: b.Namespace, Name: string(b.Spec.ServerName)}, srv); apierrors.IsNotFound(err) {
		return nil, nil, r.fail(ctx, b, v1alpha1.BackupReasonServerNotFound, fmt.Sprintf("MinecraftServer %q does not exist", b.Spec.ServerName))
	} else if err != nil {
		return nil, nil, err
	}
	if b.Spec.ServerUID == "" {
		// Pin the server this backup belongs to, so a server recreated
		// under the same name never picks it up.
		patch := client.MergeFromWithOptions(b.DeepCopy(), client.MergeFromWithOptimisticLock{})
		b.Spec.ServerUID = v1alpha1.UID(srv.UID)
		return nil, nil, r.Patch(ctx, b, patch)
	}
	if string(srv.UID) != string(b.Spec.ServerUID) {
		return nil, nil, r.fail(ctx, b, v1alpha1.BackupReasonServerUIDMismatch, "the server was deleted and recreated")
	}
	class, problem, err := serverclass.ResolveCached(ctx, r.Client, srv)
	if err != nil {
		return nil, nil, err
	}
	if class == nil {
		return nil, nil, r.fail(ctx, b, v1alpha1.BackupReasonNoBackupLocation, problem)
	}
	if class.Spec.Backups == nil {
		return nil, nil, r.fail(ctx, b, v1alpha1.BackupReasonNoBackupLocation, fmt.Sprintf("class %q has no backup location", class.Name))
	}
	return srv, class, nil
}

func (r *Reconciler) start(ctx context.Context, b *v1alpha1.MinecraftBackup, srv *v1alpha1.MinecraftServer,
	class *v1alpha1.MinecraftServerClass, loc *v1alpha1.MinecraftBackupLocation) (ctrl.Result, error) {
	turn, waitingFor, err := queue.Admit(ctx, r.Client, r.APIReader, srv, b)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !turn {
		return ctrl.Result{RequeueAfter: 10 * time.Second}, r.pending(ctx, b, "waiting for "+waitingFor)
	}

	pod, err := workload.ServerPod(ctx, r.APIReader, srv)
	if err != nil {
		return ctrl.Result{}, err
	}
	if wait, why, err := r.captureWait(ctx, b, srv, pod); err != nil {
		return ctrl.Result{}, err
	} else if why != "" {
		return ctrl.Result{RequeueAfter: wait}, r.pending(ctx, b, why)
	}
	vol, err := workload.CachedVolumes(ctx, r.Client, srv)
	if err != nil {
		return ctrl.Result{}, err
	}
	running := workload.Ready(pod)
	if !running && loc.Spec.Method == v1alpha1.BackupObjectStore {
		if vol.PVC == nil || !vol.PVC.DeletionTimestamp.IsZero() {
			// The cache can lag behind a new volume, or one that a restore put
			// in the place of another.
			if vol, err = workload.Volumes(ctx, r.APIReader, srv); err != nil {
				return ctrl.Result{}, err
			}
		}
		if vol.PVC == nil && time.Since(srv.CreationTimestamp.Time) < volumeWait {
			return ctrl.Result{RequeueAfter: 5 * time.Second}, r.pending(ctx, b, "waiting for the server's volume")
		}
		if vol.PVC == nil || !vol.PVC.DeletionTimestamp.IsZero() {
			return ctrl.Result{}, r.fail(ctx, b, v1alpha1.BackupReasonUploadFailed, fmt.Sprintf("the server's volume %q does not exist", vol.Claim))
		}
		if has, err := server.HasPolicy(ctx, r.APIReader, srv, "job"); err != nil {
			return ctrl.Result{}, err
		} else if !has {
			return ctrl.Result{RequeueAfter: 5 * time.Second}, r.pending(ctx, b, waitsForPolicy)
		}
	}
	capturedBy, through := v1alpha1.BackupCapturedByOperator, "stopped volume"
	if running {
		capturedBy, through = v1alpha1.BackupCapturedByAgent, "server's agent"
	}
	rt, contentSHA256, attempted := capturedContent(srv, vol, running)

	uploadID := ""
	if loc.Spec.Method == v1alpha1.BackupObjectStore {
		store, err := r.Stores(ctx, loc)
		if err != nil {
			return ctrl.Result{}, err
		}
		// A start whose writes failed already started the upload.
		staging := objectstore.StagingKey(loc, b)
		if uploadID, err = currentUpload(ctx, store, staging, b); err != nil {
			return ctrl.Result{}, err
		}
		if uploadID == "" {
			if uploadID, err = store.StartUpload(ctx, staging); err != nil {
				return ctrl.Result{}, err
			}
		}
	}
	if err := kube.PatchAnnotations(ctx, r.Client, b, func(a map[string]string) {
		// A backup copied from another (kubectl get -o yaml) carries its run
		// state, which would end the run early.
		delete(a, annAgentStarted)
		delete(a, AnnotationOrphanedAt)
		a[annClass] = class.Name
		if uploadID != "" {
			a[AnnotationUploadID] = uploadID
		}
	}); err != nil {
		return ctrl.Result{}, err
	}

	b.Status.Phase = v1alpha1.OperationRunning
	b.Status.StartTime = new(metav1.Now())
	b.Status.LocationName = v1alpha1.ObjectName(loc.Name)
	b.Status.Method = loc.Spec.Method
	b.Status.CapturedBy = capturedBy
	b.Status.Runtime = rt
	b.Status.ContentSHA256 = contentSHA256
	b.Status.Unready = attempted
	if loc.Spec.Method == v1alpha1.BackupObjectStore {
		b.Status.ObjectStore = &v1alpha1.BackupObjectStatus{Key: objectstore.FinalKey(loc, b)}
	}
	kube.SetCondition(&b.Status.Conditions, b.Generation, v1alpha1.BackupConditionSucceeded, metav1.ConditionUnknown, "Running",
		"capturing through the "+through)
	b.Status.ObservedGeneration = b.Generation
	if err := r.Status().Update(ctx, b); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: time.Second}, nil
}

// volumeWait is how long after a server's creation a backup waits for its
// volume. A restore that creates the first one waits behind the backup.
const volumeWait = 2 * time.Minute

const waitsForPolicy = "waiting for the NetworkPolicy of the server's Jobs, which the operator applies. If this stays, its log says why it can't"

// captureWait says why srv cannot be captured yet, "" when it can, and when
// to look again.
func (r *Reconciler) captureWait(ctx context.Context, b *v1alpha1.MinecraftBackup, srv *v1alpha1.MinecraftServer, pod *corev1.Pod) (wait time.Duration, why string, err error) {
	stoppedOnly := b.Spec.Trigger == v1alpha1.BackupBeforeUpdate || b.Spec.Trigger == v1alpha1.BackupBeforeRestore ||
		b.Spec.Trigger == v1alpha1.BackupFinal
	if stoppedOnly && pod != nil {
		return 5 * time.Second, "waiting for the server to stop", nil
	}
	sts := &appsv1.StatefulSet{}
	found, err := kube.Get(ctx, r.Client, types.NamespacedName{Namespace: srv.Namespace, Name: workload.StatefulSetName(srv)}, sts)
	if err != nil {
		return 0, "", err
	}
	// Neither the agent nor a Job captures a server that starts or stops: a
	// Job only a volume no server is meant to use (without a Pod, replicas
	// may be about to start one). A draining server is about to sleep; an
	// agent capture would keep it up while the gateway treats it as asleep.
	running := workload.Ready(pod)
	stopping := !running && (pod != nil || found && ptr.Deref(sts.Spec.Replicas, 0) != 0)
	draining := running && found && sts.Annotations[server.AnnotationDrainStarted] != ""
	if stopping || draining {
		return 5 * time.Second, "waiting for the server to start or stop", nil
	}
	if sw := offlineBackupType(srv); running && sw != "" {
		return 30 * time.Second, string(sw) + " requires an offline backup. Stop the server or wait for it to sleep.", nil
	}
	return 0, "", nil
}

// capturedContent is the runtime and managed content a capture of vol
// records. attempted means an update tried to start on the volume and did
// not become ready.
func capturedContent(srv *v1alpha1.MinecraftServer, vol workload.Volume, running bool) (rt *v1alpha1.RuntimeStatus, contentSHA256 string, attempted bool) {
	rt = srv.Status.Runtime
	if u := srv.Status.Upgrade; u != nil && !running && u.AttemptedContentSHA256 != "" && rt != nil &&
		resolve.SelectionSHA256(u.AttemptedContentSHA256, *rt) == u.TargetHash {
		return rt, u.AttemptedContentSHA256, true
	}
	// An offline world can still belong to the previous version even if
	// the replacement template uses exactly the same data format.
	if saved := workload.RecordedSelection(vol.PVC); saved != nil {
		return &saved.Runtime, saved.ContentSHA256, false
	}
	if running {
		return rt, "", false
	}
	var world *v1alpha1.WorldStatus
	if vol.PVC != nil {
		world = workload.RecordedWorld(vol.PVC)
	}
	return capturedRuntime(rt, world), "", false
}

// capturedRuntime is what a capture of a stopped volume records: the world
// format recorded on it, with the details of rt, the server's runtime,
// only when rt saved that world. The server applies a runtime while it
// stays stopped, which never opened the volume.
func capturedRuntime(rt *v1alpha1.RuntimeStatus, world *v1alpha1.WorldStatus) *v1alpha1.RuntimeStatus {
	if world == nil {
		return nil
	}
	if rt != nil && rt.Type == world.SoftwareType && rt.DataVersion == world.DataVersion {
		return rt
	}
	return &v1alpha1.RuntimeStatus{Type: world.SoftwareType, DataVersion: world.DataVersion}
}

func (r *Reconciler) pending(ctx context.Context, b *v1alpha1.MinecraftBackup, msg string) error {
	before := b.Status.DeepCopy()
	b.Status.Phase = v1alpha1.OperationPending
	b.Status.ObservedGeneration = b.Generation
	kube.SetCondition(&b.Status.Conditions, b.Generation, v1alpha1.BackupConditionSucceeded, metav1.ConditionUnknown, "Pending", msg)
	if equality.Semantic.DeepEqual(before, &b.Status) {
		return nil
	}
	return r.Status().Update(ctx, b)
}

var errCaptureLive = errors.New("a Pod of the capture Job still runs")

// fail ends b. A running b records the failure in its condition first, so
// passes that retry the cleanup never complete it. A capture Job's Pod can
// still read the volume once its Job is deleted: until an uncached read
// shows none runs, b stays Running, holding its server stopped and its turn.
func (r *Reconciler) fail(ctx context.Context, b *v1alpha1.MinecraftBackup, reason, msg string) error {
	before := b.Status.DeepCopy()
	kube.SetCondition(&b.Status.Conditions, b.Generation, v1alpha1.BackupConditionSucceeded, metav1.ConditionFalse, reason, msg)
	if b.Status.Phase == v1alpha1.OperationRunning && !equality.Semantic.DeepEqual(before, &b.Status) {
		if err := r.Status().Update(ctx, b); err != nil {
			return err
		}
	}
	if b.Status.Phase == v1alpha1.OperationRunning && usesCaptureJob(b) {
		if err := r.cleanupCaptureJob(ctx, b); err != nil {
			return err
		}
		if live, err := r.captureLive(ctx, b); err != nil {
			return err
		} else if live {
			return errCaptureLive
		}
	}
	if _, err := r.resumeSaves(ctx, b); err != nil && !errors.Is(err, errSavesPending) {
		// retain retries it.
		logf.FromContext(ctx).Error(err, "resuming saves of a failed backup")
	}
	if b.Status.Method == v1alpha1.BackupVolumeSnapshot {
		if err := r.deleteSnapshot(ctx, b); err != nil {
			return err
		}
	}
	b.Status.Phase, b.Status.UploadedBytes = v1alpha1.OperationFailed, 0
	b.Status.CompletionTime = new(metav1.Now())
	b.Status.ObservedGeneration = b.Generation
	exp, err := r.expiration(ctx, b)
	if err != nil {
		return err
	}
	b.Status.ExpirationTime = exp
	return r.Status().Update(ctx, b)
}

// offlineBackupType is srv's software when it lacks Java save-and-flush
// support, so its live data cannot be captured consistently, else "".
func offlineBackupType(srv *v1alpha1.MinecraftServer) v1alpha1.SoftwareType {
	t := resolve.SoftwareType(srv)
	if runtimev1.SoftwareType(t).Native() || t == v1alpha1.SoftwareFolia {
		return t
	}
	return ""
}

// setAnnotation records now under key, an operator annotation of b.
func (r *Reconciler) setAnnotation(ctx context.Context, b *v1alpha1.MinecraftBackup, key string) error {
	return kube.PatchAnnotations(ctx, r.Client, b, func(a map[string]string) { a[key] = time.Now().UTC().Format(time.RFC3339) })
}

type agentClient interface {
	PauseSaves(ctx context.Context, ep agent.Endpoint, req agentv1.PauseRequest) (agentv1.PauseResponse, error)
	ResumeSaves(ctx context.Context, ep agent.Endpoint, id string) (agentv1.ResumeResponse, error)
	StartBackup(ctx context.Context, ep agent.Endpoint, req agentv1.BackupRequest) (agentv1.BackupOperation, error)
	GetBackup(ctx context.Context, ep agent.Endpoint, id string) (agentv1.BackupOperation, error)
}

func CaptureJobName(b *v1alpha1.MinecraftBackup) string { return "qumine-backup-" + string(b.UID)[:13] }
func verifyJobName(b *v1alpha1.MinecraftBackup) string  { return "qumine-verify-" + string(b.UID)[:13] }
