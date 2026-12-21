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
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	agentv1 "github.com/qumine/operator/api/agent/v1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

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
	// APIReader reads Jobs the cache does not hold.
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
	if loc.Spec.Method == v1alpha1.BackupVolumeSnapshot {
		return r.runSnapshot(ctx, &b, srv, loc)
	}
	return r.runObjectStore(ctx, &b)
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
	running := workload.Ready(pod)
	stoppedOnly := b.Spec.Trigger == v1alpha1.BackupBeforeUpdate || b.Spec.Trigger == v1alpha1.BackupBeforeRestore ||
		b.Spec.Trigger == v1alpha1.BackupFinal
	if stoppedOnly && pod != nil {
		return ctrl.Result{RequeueAfter: 5 * time.Second}, r.pending(ctx, b, "waiting for the server to stop")
	}
	sts := &appsv1.StatefulSet{}
	found, err := kube.Get(ctx, r.Client, types.NamespacedName{Namespace: srv.Namespace, Name: workload.StatefulSetName(srv)}, sts)
	if err != nil {
		return ctrl.Result{}, err
	}
	// Neither the agent nor a Job captures a server that starts or stops: a
	// Job only a volume no server is meant to use (without a Pod, replicas
	// may be about to start one). A draining server is about to sleep; an
	// agent capture would keep it up while the gateway treats it as asleep.
	stopping := !running && (pod != nil || found && ptr.Deref(sts.Spec.Replicas, 0) != 0)
	draining := running && found && sts.Annotations[server.AnnotationDrainStarted] != ""
	if stopping || draining {
		return ctrl.Result{RequeueAfter: 5 * time.Second}, r.pending(ctx, b, "waiting for the server to start or stop")
	}
	if sw := offlineBackupType(srv); running && sw != "" {
		return ctrl.Result{RequeueAfter: 30 * time.Second}, r.pending(ctx, b,
			string(sw)+" requires an offline backup. Stop the server or wait for it to sleep.")
	}
	capturedBy, rt := v1alpha1.BackupCapturedByOperator, srv.Status.Runtime
	vol, err := workload.CachedVolumes(ctx, r.Client, srv)
	if err != nil {
		return ctrl.Result{}, err
	}
	if running {
		capturedBy = v1alpha1.BackupCapturedByAgent
	} else {
		var world *v1alpha1.WorldStatus
		if vol.PVC != nil {
			world = workload.RecordedWorld(vol.PVC)
		}
		rt = capturedRuntime(rt, world)
	}
	// An offline world can still belong to the previous version even if
	// the replacement template uses exactly the same data format.
	contentSHA256 := ""
	if saved := workload.RecordedSelection(vol.PVC); saved != nil {
		rt = &saved.Runtime
		contentSHA256 = saved.ContentSHA256
	}

	attempted := false
	if u := srv.Status.Upgrade; u != nil && !running && u.AttemptedContentSHA256 != "" && srv.Status.Runtime != nil &&
		resolve.SelectionSHA256(u.AttemptedContentSHA256, *srv.Status.Runtime) == u.TargetHash {
		rt, contentSHA256, attempted = srv.Status.Runtime, u.AttemptedContentSHA256, true
	}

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
				return ctrl.Result{}, fmt.Errorf("starting the upload: %w", err)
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
		"capturing through the "+map[v1alpha1.BackupCapturer]string{
			v1alpha1.BackupCapturedByAgent: "server's agent", v1alpha1.BackupCapturedByOperator: "stopped volume"}[capturedBy])
	b.Status.ObservedGeneration = b.Generation
	if err := r.Status().Update(ctx, b); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: time.Second}, nil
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
	if b.Status.Phase == v1alpha1.OperationRunning {
		before := b.Status.DeepCopy()
		kube.SetCondition(&b.Status.Conditions, b.Generation, v1alpha1.BackupConditionSucceeded, metav1.ConditionFalse, reason, msg)
		if !equality.Semantic.DeepEqual(before, &b.Status) {
			if err := r.Status().Update(ctx, b); err != nil {
				return err
			}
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
	b.Status.Phase = v1alpha1.OperationFailed
	b.Status.CompletionTime = new(metav1.Now())
	b.Status.ObservedGeneration = b.Generation
	kube.SetCondition(&b.Status.Conditions, b.Generation, v1alpha1.BackupConditionSucceeded, metav1.ConditionFalse, reason, msg)
	exp, err := r.expiration(ctx, b)
	if err != nil {
		return err
	}
	b.Status.ExpirationTime = exp
	return r.Status().Update(ctx, b)
}

func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	c := mgr.GetClient()
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.MinecraftBackup{}).
		Owns(&batchv1.Job{}).
		Watches(&batchv1.Job{}, enqueueBackupOfJob(c)).
		// A Pod change can unblock a backup waiting for startup or shutdown.
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, o client.Object) []reconcile.Request {
			uid := o.GetLabels()[v1alpha1.LabelServerUID]
			if uid == "" || o.GetLabels()[kube.LabelComponent] != "server" {
				return nil
			}
			return backupsOfServer(ctx, c, o.GetNamespace(), uid, unfinishedServerIndex)
		})).
		// A server's deletion bounds the retention of its finished backups,
		// which otherwise wait for no deadline.
		Watches(&v1alpha1.MinecraftServer{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, o client.Object) []reconcile.Request {
			return backupsOfServer(ctx, c, o.GetNamespace(), string(o.GetUID()), queue.ServerUIDIndex)
		}), builder.WithPredicates(predicate.Funcs{
			CreateFunc: func(event.CreateEvent) bool { return false },
			UpdateFunc: func(e event.UpdateEvent) bool {
				return e.ObjectOld.GetDeletionTimestamp().IsZero() && !e.ObjectNew.GetDeletionTimestamp().IsZero()
			},
			GenericFunc: func(event.GenericEvent) bool { return false },
		})).
		Named("minecraftbackup").
		// Workers wait on agents and stores; each backup is reconciled by
		// one at a time, and each server serves one operation (queue.Admit).
		WithOptions(ctrlcontroller.Options{MaxConcurrentReconciles: 4}).
		Complete(r)
}

func backupsOfServer(ctx context.Context, c client.Reader, namespace, uid, index string) []reconcile.Request {
	var list v1alpha1.MinecraftBackupList
	if c.List(ctx, &list, client.InNamespace(namespace), client.MatchingFields{index: uid}, client.UnsafeDisableDeepCopy) != nil {
		return nil
	}
	reqs := make([]reconcile.Request, 0, len(list.Items))
	for i := range list.Items {
		b := &list.Items[i]
		reqs = append(reqs, reconcile.Request{Namespace: b.Namespace, Name: b.Name})
	}
	return reqs
}

// offlineBackupType reports software without Java save-and-flush support, whose live
// data cannot be captured consistently.
func offlineBackupType(srv *v1alpha1.MinecraftServer) v1alpha1.SoftwareType {
	t := srv.Spec.Software.Type
	if rt := srv.Status.Runtime; rt != nil && rt.Type != "" {
		t = rt.Type
	}
	if t == v1alpha1.SoftwareFolia || t == v1alpha1.SoftwareBedrock || t == v1alpha1.SoftwarePumpkin {
		return t
	}
	return ""
}

// setAnnotation records now under key, an operator annotation of b.
func (r *Reconciler) setAnnotation(ctx context.Context, b *v1alpha1.MinecraftBackup, key string) error {
	return kube.PatchAnnotations(ctx, r.Client, b, func(a map[string]string) { a[key] = time.Now().UTC().Format(time.RFC3339) })
}

// agentClient is what backups use of the agent API.
type agentClient interface {
	PauseSaves(ctx context.Context, ep agent.Endpoint, req agentv1.PauseRequest) (agentv1.PauseResponse, error)
	ResumeSaves(ctx context.Context, ep agent.Endpoint, id string) (agentv1.ResumeResponse, error)
	StartBackup(ctx context.Context, ep agent.Endpoint, req agentv1.BackupRequest) (agentv1.BackupOperation, error)
	GetBackup(ctx context.Context, ep agent.Endpoint, id string) (agentv1.BackupOperation, error)
}

// UIDIndex lets verification Jobs in the operator namespace find their
// backup without a cross-namespace owner reference.
const UIDIndex = "metadata.uid"

// Pod events can unblock pending work but cannot change retained history.
// Server deletion still needs the full queue.ServerUIDIndex for expiration.
const unfinishedServerIndex = "unfinished.serverUID"

// Indexes are the backup indexes Reconciler reads.
var Indexes = []kube.Index{
	{Object: &v1alpha1.MinecraftBackup{}, Field: unfinishedServerIndex, Extract: func(o client.Object) []string {
		b := o.(*v1alpha1.MinecraftBackup)
		if b.Spec.ServerUID == "" || queue.Done(b.Status.Phase) {
			return nil
		}
		return []string{string(b.Spec.ServerUID)}
	}},
	{Object: &v1alpha1.MinecraftBackup{}, Field: UIDIndex, Extract: func(o client.Object) []string { return []string{string(o.GetUID())} }},
}

func CaptureJobName(b *v1alpha1.MinecraftBackup) string { return "qumine-backup-" + string(b.UID)[:13] }
func verifyJobName(b *v1alpha1.MinecraftBackup) string  { return "qumine-verify-" + string(b.UID)[:13] }

// enqueueBackupOfJob maps a Job to its backup by label: verification Jobs
// live in another namespace and have no owner reference.
func enqueueBackupOfJob(c client.Client) handler.EventHandler {
	return handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, o client.Object) []reconcile.Request {
		uid := o.GetLabels()[kube.LabelOperation]
		if uid == "" || o.GetLabels()[kube.LabelComponent] != "verify" {
			return nil
		}
		var list v1alpha1.MinecraftBackupList
		if c.List(ctx, &list, client.MatchingFields{UIDIndex: uid}, client.UnsafeDisableDeepCopy) != nil {
			return nil
		}
		reqs := make([]reconcile.Request, 0, len(list.Items))
		for i := range list.Items {
			b := &list.Items[i]
			reqs = append(reqs, reconcile.Request{Namespace: b.Namespace, Name: b.Name})
		}
		return reqs
	})
}
