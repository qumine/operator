package backup

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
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
	"github.com/qumine/operator/workload"
)

// Bucket is what backups use of a backup location's bucket (an
// *objectstore.S3).
type Bucket interface {
	StartUpload(ctx context.Context, key string) (uploadID string, err error)
	PresignParts(ctx context.Context, key, uploadID string, n int, ttl time.Duration) ([]string, error)
	CompleteUpload(ctx context.Context, key, uploadID string, maxBytes int64) (size int64, err error)
	AbortUpload(ctx context.Context, key, uploadID string) error
	Uploads(ctx context.Context, key string) ([]string, error)
	Stat(ctx context.Context, key string) (objectstore.Object, error)
	Copy(ctx context.Context, src, srcETag, dst, checksum string) error
	SetTags(ctx context.Context, key string, t map[string]string) error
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

	// A Job verifies, so backup data never passes through the operator.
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
	b.Status.SizeBytes = res.SizeBytes
	b.Status.ObjectStore.Checksum = v1alpha1.Checksum(checksum)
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
		return fmt.Errorf("deleting the staged archive: %w", err)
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
	captured, err := r.capture(ctx, b, srv, class, vol, store, staging, maxBytes)
	if errors.Is(err, errUploadGone) {
		return 0, false, r.fail(ctx, b, v1alpha1.BackupReasonUploadFailed, err.Error())
	}
	if err != nil || !captured {
		return 0, false, err
	}
	uploadID, err := currentUpload(ctx, store, staging, b)
	if err != nil {
		return 0, false, err
	}
	if uploadID == "" {
		return 0, false, r.fail(ctx, b, v1alpha1.BackupReasonUploadFailed, errUploadGone.Error())
	}
	size, err := store.CompleteUpload(ctx, staging, uploadID, maxBytes)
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

func (r *Reconciler) capture(ctx context.Context, b *v1alpha1.MinecraftBackup, srv *v1alpha1.MinecraftServer,
	class *v1alpha1.MinecraftServerClass, vol workload.Volume, store Bucket, staging string, maxBytes int64) (bool, error) {
	// At most maxParts URLs: Job requests travel in a Secret (1 MiB).
	size := int64(partSize)
	if parts := (maxBytes + size - 1) / size; parts > maxParts {
		size = (maxBytes + maxParts - 1) / maxParts
	}
	// Checked only where parts are requested: a capture that has its parts
	// goes on when its volume grows past the limit.
	overLimit := func() error {
		abortUploads(ctx, store, staging)
		return r.fail(ctx, b, v1alpha1.BackupReasonUploadFailed, fmt.Sprintf(
			"the server's volume of %s is larger than the %s an object-store backup holds (%d parts of at most %s)",
			resource.NewQuantity(maxBytes, resource.BinarySI), resource.NewQuantity(maxParts*agentv1.MaxPartSize, resource.BinarySI),
			maxParts, resource.NewQuantity(agentv1.MaxPartSize, resource.BinarySI)))
	}
	parts := int((maxBytes + size - 1) / size)
	upload := func() (agentv1.Upload, error) {
		uploadID, err := currentUpload(ctx, store, staging, b)
		if err != nil {
			return agentv1.Upload{}, err
		}
		if uploadID == "" {
			return agentv1.Upload{}, errUploadGone
		}
		urls, err := store.PresignParts(ctx, staging, uploadID, parts, uploadURLTTL)
		return agentv1.Upload{PartURLs: urls, PartSize: size, MaxBytes: maxBytes}, err
	}

	pod, err := workload.ServerPod(ctx, r.APIReader, srv)
	if err != nil {
		return false, err
	}
	if b.Status.CapturedBy == v1alpha1.BackupCapturedByAgent {
		ep, err := agent.EndpointFor(pod, r.Agents.Token(srv))
		if err != nil || !workload.Ready(pod) {
			abortUploads(ctx, store, staging)
			return false, r.fail(ctx, b, v1alpha1.BackupReasonUploadFailed, "the server stopped during the backup")
		}
		if b.Annotations[annAgentStarted] == "" {
			if size > agentv1.MaxPartSize {
				return false, overLimit()
			}
			up, err := upload()
			if err != nil {
				return false, err
			}
			origin, err := uploadOrigin(up.PartURLs)
			if err != nil {
				return false, err
			}
			if err := r.pinUploadOrigin(ctx, srv, string(b.UID), origin); err != nil {
				return false, err
			}
			if _, err := r.AgentClient.StartBackup(ctx, ep, agentv1.BackupRequest{ID: string(b.UID), Upload: up}); err != nil {
				// Secret projections arrive asynchronously on existing Pods.
				if status, ok := errors.AsType[*agent.StatusError](err); ok && status.Code == http.StatusConflict {
					return false, nil
				}
				return false, fmt.Errorf("starting the backup on the agent: %w", err)
			}
			return false, r.setAnnotation(ctx, b, annAgentStarted)
		}
		op, err := r.AgentClient.GetBackup(ctx, ep, string(b.UID))
		switch {
		case errors.Is(err, agent.ErrNotFound):
			abortUploads(ctx, store, staging)
			return false, r.fail(ctx, b, v1alpha1.BackupReasonUploadFailed, "the agent restarted during the backup")
		case err != nil:
			return false, err
		case op.Phase == agentv1.PhaseFailed:
			abortUploads(ctx, store, staging)
			return false, r.fail(ctx, b, v1alpha1.BackupReasonUploadFailed, "the agent failed: "+op.Message)
		}
		return op.Phase == agentv1.PhaseSucceeded, nil
	}

	// The server controller keeps the server stopped while the Job runs.
	name := CaptureJobName(b)
	started, err := kube.Get(ctx, r.Client, types.NamespacedName{Namespace: b.Namespace, Name: name}, &batchv1.Job{})
	if err != nil {
		return false, err
	}
	if !started && size > agentv1.MaxPartSize {
		return false, overLimit()
	}
	if pod != nil {
		if !started {
			return false, nil // the server stops before the Job starts
		}
		abortUploads(ctx, store, staging)
		return false, r.fail(ctx, b, v1alpha1.BackupReasonUploadFailed, "the server started while the backup Job read its volume")
	}
	if !started {
		if alone, err := r.volumeAlone(ctx, srv); err != nil || !alone {
			return false, err
		}
		// The part URLs are signed once, for the request Secret.
		up, err := upload()
		if err != nil {
			return false, err
		}
		labels := job.PodLabels(string(srv.UID), srv.Name, string(b.UID))
		secret, err := job.RequestSecret(name, b.Namespace, b, backupGVK, labels, agentv1.JobRequest{
			Backup: &agentv1.BackupRequest{ID: string(b.UID), Upload: up},
		})
		if err != nil {
			return false, err
		}
		origin, err := uploadOrigin(up.PartURLs)
		if err != nil {
			return false, err
		}
		secret.Data[originKey] = []byte(origin)
		if err := r.Create(ctx, secret); err != nil && !apierrors.IsAlreadyExists(err) {
			return false, err
		}
	}
	image, err := job.Image(ctx, r.Client, srv, class)
	if err != nil {
		return false, err
	}
	settings, err := job.PodSettingsFor(ctx, r.Client, class, vol)
	if err != nil {
		return false, err
	}
	captureJob := job.Agent(job.Input{
		Name: name, Namespace: b.Namespace, Owner: b, OwnerKind: backupGVK,
		ServerUID: string(srv.UID), Server: srv.Name, Operation: string(b.UID),
		Image: image, ClaimName: vol.Claim, RequestSecret: name, CABundle: sandbox.NamespaceCABundle(r.CABundle), PodSettings: settings,
	})
	container := &captureJob.Spec.Template.Spec.Containers[0]
	container.Env = append(container.Env, corev1.EnvVar{
		Name:      "QUMINE_BACKUP_ORIGIN",
		ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{Name: name, Key: originKey}},
	})
	state, msg, err := job.Ensure(ctx, r.Client, r.APIReader, captureJob, time.Now())
	switch {
	case err != nil:
		return false, err
	case state == job.Running:
		return false, nil
	case state == job.Failed:
		abortUploads(ctx, store, staging)
		var res agentv1.JobResult
		_ = json.Unmarshal([]byte(msg), &res)
		return false, r.fail(ctx, b, v1alpha1.BackupReasonUploadFailed, "the backup Job failed: "+cmp.Or(res.Message, msg, job.NoResult))
	}
	var res agentv1.JobResult
	if err := json.Unmarshal([]byte(msg), &res); err != nil || res.Phase != agentv1.PhaseSucceeded {
		abortUploads(ctx, store, staging)
		return false, r.fail(ctx, b, v1alpha1.BackupReasonUploadFailed, "the backup Job "+job.Unsucceeded(res))
	}
	return true, nil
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
