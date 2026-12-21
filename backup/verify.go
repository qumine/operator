package backup

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/kube"
	"github.com/qumine/operator/objectstore"
	"github.com/qumine/operator/sandbox"
)

// The verification Job's environment.
const (
	EnvS3Endpoint  = "QUMINE_S3_ENDPOINT"
	EnvS3Bucket    = "QUMINE_S3_BUCKET"
	EnvS3Region    = "QUMINE_S3_REGION"
	EnvS3PathStyle = "QUMINE_S3_PATH_STYLE"
	EnvS3Key       = "QUMINE_S3_KEY"
)

type VerifyJobInput struct {
	Name      string
	Namespace string
	Operation string
	Image     string
	Location  *v1alpha1.MinecraftBackupLocation
	Key       string
	CABundle  string
}

// VerifyJob hashes a staged archive with the location's credentials, so
// backup data never streams through the operator process.
func VerifyJob(in VerifyJobInput) *batchv1.Job {
	store := in.Location.Spec.ObjectStore
	labels := map[string]string{kube.LabelManagedBy: kube.ManagedBy, kube.LabelComponent: "verify", kube.LabelOperation: in.Operation}
	credential := func(key string) *corev1.EnvVarSource {
		return &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			Name: string(store.CredentialsSecretRef.Name), Key: key}}
	}
	job := &batchv1.Job{
		APIVersion: "batch/v1", Kind: "Job",
		Name: in.Name, Namespace: in.Namespace, Labels: labels,
		Spec: batchv1.JobSpec{
			BackoffLimit:            new(int32(2)),
			ActiveDeadlineSeconds:   new(int64(6 * 3600)),
			TTLSecondsAfterFinished: new(int32(24 * 3600)),
			Template: corev1.PodTemplateSpec{
				Labels: labels,
				Spec: corev1.PodSpec{
					RestartPolicy:                corev1.RestartPolicyNever,
					AutomountServiceAccountToken: new(false),
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot: new(true), SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
					},
					Containers: []corev1.Container{{
						Name:  "verify",
						Image: in.Image,
						Args:  []string{"verify"},
						Env: []corev1.EnvVar{
							{Name: EnvS3Endpoint, Value: string(store.Endpoint)},
							{Name: EnvS3Bucket, Value: store.Bucket},
							{Name: EnvS3Region, Value: store.Region},
							{Name: EnvS3PathStyle, Value: strconv.FormatBool(store.UsePathStyle)},
							{Name: EnvS3Key, Value: in.Key},
							{Name: "AWS_ACCESS_KEY_ID", ValueFrom: credential("AWS_ACCESS_KEY_ID")},
							{Name: "AWS_SECRET_ACCESS_KEY", ValueFrom: credential("AWS_SECRET_ACCESS_KEY")},
						},
						TerminationMessagePolicy: corev1.TerminationMessageReadFile,
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("64Mi")},
							Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("256Mi")},
						},
						SecurityContext: sandbox.RestrictedContainerSecurity(),
					}},
				},
			},
		},
	}
	sandbox.AddCABundle(&job.Spec.Template.Spec, in.CABundle, true)
	return job
}

// VerifyResult is what the verification Job writes to its termination log.
type VerifyResult struct {
	SizeBytes int64  `json:"sizeBytes"`
	SHA256    string `json:"sha256"`
	ETag      string `json:"etag"`
	Error     string `json:"error,omitempty"`
}

// Archives is what Verify reads of a bucket.
type Archives interface {
	Stat(ctx context.Context, key string) (objectstore.Object, error)
	Open(ctx context.Context, key string) (io.ReadCloser, error)
}

// Verify hashes the archive at key, and fails when it changed while it was
// read.
func Verify(ctx context.Context, store Archives, key string) VerifyResult {
	before, err := store.Stat(ctx, key)
	if err != nil {
		return VerifyResult{Error: err.Error()}
	}
	r, err := store.Open(ctx, key)
	if err != nil {
		return VerifyResult{Error: err.Error()}
	}
	defer func() { _ = r.Close() }()
	h := sha256.New()
	n, err := io.Copy(h, r)
	if err != nil {
		return VerifyResult{Error: fmt.Sprintf("reading %s: %v", key, err)}
	}
	after, err := store.Stat(ctx, key)
	if err != nil {
		return VerifyResult{Error: err.Error()}
	}
	if n != before.Size || after.ETag != before.ETag {
		return VerifyResult{Error: "the archive changed while it was verified"}
	}
	return VerifyResult{SizeBytes: n, SHA256: hex.EncodeToString(h.Sum(nil)), ETag: before.ETag}
}

// VerifyMain runs as the verification Job (VerifyJob): it verifies the
// staged archive its environment names and writes the VerifyResult to the
// termination log and stdout. It returns the result's error.
func VerifyMain(ctx context.Context, getenv func(string) string, stdout, stderr io.Writer) error {
	res := verifyFromEnv(ctx, getenv)
	data, _ := json.Marshal(res)
	path := cmp.Or(getenv("TERMINATION_LOG"), "/dev/termination-log")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		fmt.Fprintln(stderr, "writing the result:", err)
	}
	fmt.Fprintln(stdout, string(data))
	if res.Error != "" {
		return errors.New(res.Error)
	}
	return nil
}

func verifyFromEnv(ctx context.Context, getenv func(string) string) VerifyResult {
	ctx, cancel := context.WithTimeout(ctx, 6*time.Hour)
	defer cancel()
	store, err := objectstore.New(objectstore.Config{
		Endpoint:  getenv(EnvS3Endpoint),
		Bucket:    getenv(EnvS3Bucket),
		Region:    getenv(EnvS3Region),
		PathStyle: getenv(EnvS3PathStyle) == "true",
		AccessKey: getenv("AWS_ACCESS_KEY_ID"),
		SecretKey: getenv("AWS_SECRET_ACCESS_KEY"),
	})
	if err != nil {
		return VerifyResult{Error: err.Error()}
	}
	return Verify(ctx, store, getenv(EnvS3Key))
}
