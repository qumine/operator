package backup

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentv1 "github.com/qumine/operator/api/agent/v1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/agent"
	"github.com/qumine/operator/job"
	"github.com/qumine/operator/kube"
	"github.com/qumine/operator/objectstore"
	"github.com/qumine/operator/sandbox"
	"github.com/qumine/operator/server"
	"github.com/qumine/operator/workload"
)

// Bucket is what backups use of a backup location's bucket (an
// *objectstore.S3).
type Bucket interface {
	StartUpload(ctx context.Context, key string) (uploadID string, err error)
	PresignParts(ctx context.Context, key, uploadID string, n int, ttl time.Duration) ([]string, error)
	CompleteUpload(ctx context.Context, key, uploadID string, maxBytes int64, want objectstore.Uploaded) (size int64, err error)
	AbortUpload(ctx context.Context, key, uploadID string) error
	Uploads(ctx context.Context, key string) ([]string, error)
	Stat(ctx context.Context, key string) (objectstore.Object, error)
	Copy(ctx context.Context, src, srcETag, dst, checksum string) error
	SetExpiry(ctx context.Context, key string, expiry time.Time) error
	Delete(ctx context.Context, key string) error
}

func (r *Reconciler) runObjectStore(ctx context.Context, b *v1alpha1.MinecraftBackup) (ctrl.Result, error) {
	loc := &v1alpha1.MinecraftBackupLocation{}
	found, err := kube.Get(ctx, r.Client, types.NamespacedName{Name: string(b.Status.LocationName)}, loc)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !found {
		return ctrl.Result{}, r.fail(ctx, b, v1alpha1.BackupReasonNoBackupLocation, fmt.Sprintf("MinecraftBackupLocation %q does not exist", b.Status.LocationName))
	}
	store, err := r.Stores(ctx, loc)
	if err != nil {
		return ctrl.Result{}, err
	}
	staging := objectstore.StagingKey(loc, b)
	// Only the operator completes the upload, once the capture finished: the
	// staged object is a checkpoint, and publication resumes from it
	// whatever happened to the server and its class since.
	var size int64
	if obj, err := store.Stat(ctx, staging); errors.Is(err, objectstore.ErrNotFound) {
		staged := false
		if size, staged, err = r.stage(ctx, b, store, staging); err != nil || !staged {
			return ctrl.Result{RequeueAfter: backupPollInterval}, err
		}
	} else if err != nil {
		return ctrl.Result{}, err
	} else {
		size = obj.Size
	}

	verifyJob := VerifyJob(VerifyJobInput{Name: verifyJobName(b), Namespace: r.OperatorNamespace, Operation: string(b.UID),
		Image: r.OperatorImage, Location: loc, Key: staging, CABundle: r.CABundle})
	state, msg, err := job.Ensure(ctx, r.Client, r.APIReader, verifyJob, time.Now())
	if err != nil || state == job.Running {
		return ctrl.Result{RequeueAfter: backupPollInterval}, err
	}
	// A failed Job's result carries its error too.
	var res VerifyResult
	err = json.Unmarshal([]byte(msg), &res)
	if state == job.Failed || err != nil || res.Error != "" || res.SHA256 == "" {
		return ctrl.Result{}, r.fail(ctx, b, v1alpha1.BackupReasonUploadFailed, "verifying the archive failed: "+cmp.Or(res.Error, msg, job.NoResult))
	}
	if res.SizeBytes != size {
		return ctrl.Result{}, r.fail(ctx, b, v1alpha1.BackupReasonUploadFailed,
			fmt.Sprintf("verifying the archive failed: it has %d bytes, the completed upload %d", res.SizeBytes, size))
	}
	// Only what the server or its Job sent may become a backup, since that
	// can push out an older one. An operator from before this check may have
	// completed the upload, and then nothing says what was sent.
	switch c := b.Status.ObjectStore.Captured; {
	case c == nil:
		return ctrl.Result{}, r.fail(ctx, b, v1alpha1.BackupReasonUploadFailed,
			"verifying the archive failed: nothing says what was uploaded, because an older operator completed the upload. Take a new backup")
	case c.SHA256 != res.SHA256 || c.SizeBytes != res.SizeBytes:
		return ctrl.Result{}, r.fail(ctx, b, v1alpha1.BackupReasonUploadFailed, "verifying the archive failed: it is not the one that was uploaded")
	}

	// No URL ever covers the final key. The staged archive and the verifier
	// stay until Completed is recorded, so a failed status write retries the
	// copy instead of the upload.
	checksum := "sha256:" + res.SHA256
	final := b.Status.ObjectStore.Key
	if err := store.Copy(ctx, staging, res.ETag, final, checksum); err != nil {
		return ctrl.Result{}, fmt.Errorf("copying the archive to its final key: %w", err)
	}
	b.Status.Phase = v1alpha1.OperationCompleted
	b.Status.CompletionTime = new(metav1.Now())
	b.Status.ObservedGeneration = b.Generation
	b.Status.UploadedBytes, b.Status.SizeBytes = 0, res.SizeBytes
	b.Status.ObjectStore.Checksum = v1alpha1.Checksum(checksum)
	// The evidence has done its work. The API never lets objectStore change
	// after this, and an operator that doesn't know the field drops it with
	// each status write, so after a downgrade it could write none.
	b.Status.ObjectStore.Captured = nil
	if b.Status.ExpirationTime, err = r.expiration(ctx, b); err != nil {
		return ctrl.Result{}, err
	}
	kube.SetCondition(&b.Status.Conditions, b.Generation, v1alpha1.BackupConditionSucceeded, metav1.ConditionTrue, "Completed", "the archive was verified and stored")
	if err := r.Status().Update(ctx, b); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, r.cleanupPublication(ctx, b, store, staging)
}

func (r *Reconciler) cleanupPublication(ctx context.Context, b *v1alpha1.MinecraftBackup, store Bucket, staging string) error {
	if err := store.Delete(ctx, staging); err != nil {
		return err
	}
	verifyJob := &batchv1.Job{Namespace: r.OperatorNamespace, Name: verifyJobName(b)}
	return client.IgnoreNotFound(r.Delete(ctx, verifyJob, client.PropagationPolicy(metav1.DeletePropagationBackground)))
}

// stage captures the server's data into the upload and completes it, which
// checks its size against the server's volume.
func (r *Reconciler) stage(ctx context.Context, b *v1alpha1.MinecraftBackup, store Bucket, staging string) (int64, bool, error) {
	srv, class, err := r.subject(ctx, b)
	if err != nil || srv == nil {
		return 0, false, err
	}
	vol, err := workload.CachedVolumes(ctx, r.Client, srv)
	if err != nil {
		return 0, false, err
	}
	limit := workload.Limit(srv, vol)
	maxBytes := limit.Value()
	captured, err := r.capture(ctx, b, srv, class, vol, newStagedUpload(store, staging, maxBytes))
	if errors.Is(err, errUploadGone) {
		return 0, false, r.fail(ctx, b, v1alpha1.BackupReasonUploadFailed, err.Error())
	}
	if err != nil || captured == nil {
		return 0, false, err
	}
	if !validCapture(captured) {
		abortUploads(ctx, store, staging)
		return 0, false, r.fail(ctx, b, v1alpha1.BackupReasonUploadFailed, "the capture reported no valid checksum, size or number of parts")
	}
	// The verifier compares it after the upload is complete, when neither the
	// agent nor the Job may be there to ask.
	if err := r.recordCaptured(ctx, b, captured); err != nil {
		return 0, false, err
	}
	uploadID, err := currentUpload(ctx, store, staging, b)
	if err != nil {
		return 0, false, err
	}
	if uploadID == "" {
		return 0, false, r.fail(ctx, b, v1alpha1.BackupReasonUploadFailed, errUploadGone.Error())
	}
	size, err := store.CompleteUpload(ctx, staging, uploadID, maxBytes, objectstore.Uploaded{Parts: int(captured.Parts), SizeBytes: captured.SizeBytes})
	if err != nil {
		// A completion whose answer was lost may have committed: the staged
		// object it left is checked like the parts, then verified.
		if obj, statErr := store.Stat(ctx, staging); statErr == nil && obj.Size <= maxBytes {
			return obj.Size, true, nil
		} else if statErr != nil && !errors.Is(statErr, objectstore.ErrNotFound) {
			return 0, false, statErr
		}
		abortUploads(ctx, store, staging)
		return 0, false, r.fail(ctx, b, v1alpha1.BackupReasonUploadFailed, "completing the upload: "+err.Error())
	}
	return size, true, nil
}

func capturedBy(op agentv1.BackupOperation) *v1alpha1.CapturedArchive {
	return &v1alpha1.CapturedArchive{SHA256: op.SHA256, SizeBytes: op.SizeBytes, Parts: int32(min(op.Parts, math.MaxInt32))}
}

// validCapture reports whether the API accepts c, which comes from the
// server: a refused status would be written again for ever.
func validCapture(c *v1alpha1.CapturedArchive) bool {
	sum, err := hex.DecodeString(c.SHA256)
	return err == nil && len(sum) == sha256.Size && c.SHA256 == strings.ToLower(c.SHA256) &&
		c.SizeBytes > 0 && c.Parts > 0 && c.Parts <= 10000
}

// recordCaptured keeps what was uploaded in the status, which users and GitOps
// tools don't clear, unlike annotations. An API server whose CRD doesn't know
// the field drops it. Then the upload waits for the new CRD.
func (r *Reconciler) recordCaptured(ctx context.Context, b *v1alpha1.MinecraftBackup, c *v1alpha1.CapturedArchive) error {
	if have := b.Status.ObjectStore.Captured; have != nil && *have == *c {
		return nil
	}
	b.Status.ObjectStore.Captured = c
	if err := r.Status().Update(ctx, b); err != nil {
		return err
	}
	if b.Status.ObjectStore.Captured == nil {
		return errors.New("the MinecraftBackup CRD is older than the operator and drops status.objectStore.captured, so no backup can complete: update the CRDs")
	}
	return nil
}

// stagedUpload is a backup's multipart upload to its staging key.
type stagedUpload struct {
	store    Bucket
	key      string
	partSize int64
	maxBytes int64
}

// newStagedUpload picks a part size for at most maxParts URLs: Job requests
// travel in a Secret (1 MiB).
func newStagedUpload(store Bucket, key string, maxBytes int64) stagedUpload {
	u := stagedUpload{store: store, key: key, partSize: partSize, maxBytes: maxBytes}
	if u.parts() > maxParts {
		u.partSize = (maxBytes + maxParts - 1) / maxParts
	}
	return u
}

func (u stagedUpload) parts() int64 { return (u.maxBytes + u.partSize - 1) / u.partSize }

// presign signs the part URLs a capture uploads to.
func (u stagedUpload) presign(ctx context.Context, b *v1alpha1.MinecraftBackup) (agentv1.Upload, error) {
	id, err := currentUpload(ctx, u.store, u.key, b)
	if err != nil {
		return agentv1.Upload{}, err
	}
	if id == "" {
		return agentv1.Upload{}, errUploadGone
	}
	urls, err := u.store.PresignParts(ctx, u.key, id, int(u.parts()), uploadURLTTL)
	return agentv1.Upload{PartURLs: urls, PartSize: u.partSize, MaxBytes: u.maxBytes}, err
}

// problem says why the volume is too large to upload. It is checked only
// where parts are requested: a capture that has its parts goes on when its
// volume grows past the limit.
func (u stagedUpload) problem() string {
	if u.partSize <= agentv1.MaxPartSize {
		return ""
	}
	return fmt.Sprintf("the server's volume of %s is larger than the %s an object-store backup holds (%d parts of at most %s)",
		resource.NewQuantity(u.maxBytes, resource.BinarySI), resource.NewQuantity(maxParts*agentv1.MaxPartSize, resource.BinarySI),
		maxParts, resource.NewQuantity(agentv1.MaxPartSize, resource.BinarySI))
}

// failCapture aborts the upload and fails b.
func (r *Reconciler) failCapture(ctx context.Context, b *v1alpha1.MinecraftBackup, u stagedUpload, msg string) error {
	abortUploads(ctx, u.store, u.key)
	return r.fail(ctx, b, v1alpha1.BackupReasonUploadFailed, msg)
}

// capture returns the archive once every part of it is uploaded, nil before.
func (r *Reconciler) capture(ctx context.Context, b *v1alpha1.MinecraftBackup, srv *v1alpha1.MinecraftServer,
	class *v1alpha1.MinecraftServerClass, vol workload.Volume, u stagedUpload) (*v1alpha1.CapturedArchive, error) {
	pod, err := workload.ServerPod(ctx, r.APIReader, srv)
	if err != nil {
		return nil, err
	}
	if b.Status.CapturedBy == v1alpha1.BackupCapturedByAgent {
		return r.captureThroughAgent(ctx, b, srv, pod, u)
	}
	return r.captureStopped(ctx, b, srv, class, vol, pod, u)
}

// captureThroughAgent has the agent of the running server upload its data.
func (r *Reconciler) captureThroughAgent(ctx context.Context, b *v1alpha1.MinecraftBackup, srv *v1alpha1.MinecraftServer,
	pod *corev1.Pod, u stagedUpload) (*v1alpha1.CapturedArchive, error) {
	ep, err := agent.EndpointFor(pod, r.Agents.Token(srv))
	if err != nil || !workload.Ready(pod) {
		return nil, r.failCapture(ctx, b, u, "the server stopped during the backup")
	}
	if b.Annotations[annAgentStarted] == "" {
		return nil, r.startOnAgent(ctx, b, srv, ep, u)
	}
	op, err := r.AgentClient.GetBackup(ctx, ep, string(b.UID))
	switch {
	case errors.Is(err, agent.ErrNotFound):
		return nil, r.failCapture(ctx, b, u, "the agent restarted during the backup")
	case err != nil:
		return nil, err
	case op.Phase == agentv1.PhaseFailed:
		return nil, r.failCapture(ctx, b, u, "the agent failed: "+op.Message)
	case op.Phase == agentv1.PhaseRunning && op.SizeBytes != b.Status.UploadedBytes:
		b.Status.UploadedBytes = op.SizeBytes
		return nil, r.Status().Update(ctx, b)
	}
	if op.Phase != agentv1.PhaseSucceeded {
		return nil, nil
	}
	return capturedBy(op), nil
}

func (r *Reconciler) startOnAgent(ctx context.Context, b *v1alpha1.MinecraftBackup, srv *v1alpha1.MinecraftServer,
	ep agent.Endpoint, u stagedUpload) error {
	if msg := u.problem(); msg != "" {
		return r.failCapture(ctx, b, u, msg)
	}
	up, err := u.presign(ctx, b)
	if err != nil {
		return err
	}
	origin, err := uploadOrigin(up.PartURLs)
	if err != nil {
		return err
	}
	if err := r.pinUploadOrigin(ctx, srv, string(b.UID), origin); err != nil {
		return err
	}
	if _, err := r.AgentClient.StartBackup(ctx, ep, agentv1.BackupRequest{ID: string(b.UID), Upload: up}); err != nil {
		// Secret projections arrive asynchronously on existing Pods.
		if status, ok := errors.AsType[*agent.StatusError](err); ok && status.Code == http.StatusConflict {
			return nil
		}
		return fmt.Errorf("starting the backup on the agent: %w", err)
	}
	return r.setAnnotation(ctx, b, annAgentStarted)
}

// captureStopped has a Job upload the stopped server's volume. The server
// controller keeps the server stopped while the Job runs.
func (r *Reconciler) captureStopped(ctx context.Context, b *v1alpha1.MinecraftBackup, srv *v1alpha1.MinecraftServer,
	class *v1alpha1.MinecraftServerClass, vol workload.Volume, pod *corev1.Pod, u stagedUpload) (*v1alpha1.CapturedArchive, error) {
	// The policy was there when b began, but can be deleted since.
	protected := func() (bool, error) {
		has, err := server.HasPolicy(ctx, r.APIReader, srv, "job")
		if err != nil {
			return false, err
		}
		msg := "capturing through the stopped volume"
		if !has {
			msg = waitsForPolicy
		}
		return has, r.capturing(ctx, b, msg)
	}
	name := CaptureJobName(b)
	started, err := kube.Get(ctx, r.Client, types.NamespacedName{Namespace: b.Namespace, Name: name}, &batchv1.Job{})
	if err != nil {
		return nil, err
	}
	if started && pod != nil {
		return nil, r.failCapture(ctx, b, u, "the server started while the backup Job read its volume")
	}
	if !started {
		if msg := u.problem(); msg != "" {
			return nil, r.failCapture(ctx, b, u, msg)
		}
		if pod != nil {
			return nil, nil // the server stops before the Job starts
		}
		if alone, err := r.volumeAlone(ctx, srv); err != nil || !alone {
			return nil, err
		}
		if ok, err := protected(); err != nil || !ok {
			return nil, err
		}
		if err := r.createCaptureRequest(ctx, b, srv, name, u); err != nil {
			return nil, err
		}
	}
	settings, err := job.PodSettingsFor(ctx, r.Client, srv, class, vol)
	if err != nil {
		return nil, err
	}
	captureJob := job.Agent(job.Input{
		Name: name, Namespace: b.Namespace, Owner: b, OwnerKind: backupGVK,
		ServerUID: string(srv.UID), Server: srv.Name, Operation: string(b.UID),
		ClaimName: vol.Claim, RequestSecret: name, CABundle: sandbox.NamespaceCABundle(r.CABundle), PodSettings: settings,
	})
	container := &captureJob.Spec.Template.Spec.Containers[0]
	container.Env = append(container.Env, corev1.EnvVar{
		Name:      "QUMINE_BACKUP_ORIGIN",
		ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{Name: name, Key: originKey}},
	})
	state, msg, err := job.EnsureIf(ctx, r.Client, r.APIReader, captureJob, time.Now(), protected)
	if err != nil || state == job.Running {
		return nil, err
	}
	var res agentv1.JobResult
	parseErr := json.Unmarshal([]byte(msg), &res)
	if state == job.Failed {
		return nil, r.failCapture(ctx, b, u, "the backup Job failed: "+cmp.Or(res.Message, msg, job.NoResult))
	}
	if parseErr != nil || res.Phase != agentv1.PhaseSucceeded {
		return nil, r.failCapture(ctx, b, u, "the backup Job "+job.Unsucceeded(res))
	}
	if res.Backup == nil {
		return nil, r.failCapture(ctx, b, u, "the backup Job reported no archive")
	}
	return capturedBy(*res.Backup), nil
}

// capturing says in the condition of a running b what it does now.
func (r *Reconciler) capturing(ctx context.Context, b *v1alpha1.MinecraftBackup, msg string) error {
	if c := meta.FindStatusCondition(b.Status.Conditions, v1alpha1.BackupConditionSucceeded); c != nil && c.Message == msg {
		return nil
	}
	kube.SetCondition(&b.Status.Conditions, b.Generation, v1alpha1.BackupConditionSucceeded, metav1.ConditionUnknown, "Running", msg)
	return r.Status().Update(ctx, b)
}

// createCaptureRequest signs the part URLs once, for the capture Job's
// request Secret.
func (r *Reconciler) createCaptureRequest(ctx context.Context, b *v1alpha1.MinecraftBackup, srv *v1alpha1.MinecraftServer, name string, u stagedUpload) error {
	up, err := u.presign(ctx, b)
	if err != nil {
		return err
	}
	labels := job.PodLabels(string(srv.UID), srv.Name, string(b.UID))
	secret, err := job.RequestSecret(name, b.Namespace, b, backupGVK, labels, agentv1.JobRequest{
		Backup: &agentv1.BackupRequest{ID: string(b.UID), Upload: up},
	})
	if err != nil {
		return err
	}
	origin, err := uploadOrigin(up.PartURLs)
	if err != nil {
		return err
	}
	secret.Data[originKey] = []byte(origin)
	if err := r.Create(ctx, secret); err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}
	return nil
}

var errUploadGone = errors.New("the upload no longer exists")

// currentUpload is the staging key's multipart upload, "" when there is
// none. Only the operator holds the location's credentials and the key
// carries the backup's UID, so every upload the store lists for it is this
// backup's; the annotation, which users can write, only picks among them.
func currentUpload(ctx context.Context, store Bucket, staging string, b *v1alpha1.MinecraftBackup) (string, error) {
	ids, err := store.Uploads(ctx, staging)
	if err != nil || len(ids) == 0 {
		return "", err
	}
	if id := b.Annotations[AnnotationUploadID]; slices.Contains(ids, id) {
		return id, nil
	}
	return ids[0], nil
}

// abortUploads is best effort: the bucket's lifecycle rule aborts what is
// left.
func abortUploads(ctx context.Context, store Bucket, staging string) {
	ids, _ := store.Uploads(ctx, staging)
	for _, id := range ids {
		_ = store.AbortUpload(ctx, staging, id)
	}
}
