package backup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"testing/iotest"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/job"
	"github.com/qumine/operator/objectstore"
	"github.com/qumine/operator/optest"
	"github.com/qumine/operator/sandbox"
)

// A configured CA bundle may be missing (the operator's ConfigMap was not
// created): Jobs, which run unattended, trust it when it exists and must
// start without it.
func TestJobsDoNotWaitForTheCABundle(t *testing.T) {
	srv := optest.Server()
	agent := job.Agent(job.Input{Name: "j", Namespace: srv.Namespace, Owner: srv, Image: "i", CABundle: sandbox.CABundleName})
	verify := VerifyJob(VerifyJobInput{Name: "v", Image: "i", CABundle: "extra-ca",
		Location: &v1alpha1.MinecraftBackupLocation{Spec: v1alpha1.MinecraftBackupLocationSpec{ObjectStore: &v1alpha1.ObjectStoreLocation{}}}})
	for bundle, candidate := range map[string]*batchv1.Job{sandbox.CABundleName: agent, "extra-ca": verify} {
		spec := candidate.Spec.Template.Spec
		if !slices.ContainsFunc(spec.Volumes, func(v corev1.Volume) bool {
			return v.Name == "ca-bundle" && v.ConfigMap != nil && v.ConfigMap.Name == bundle && ptr.Deref(v.ConfigMap.Optional, false)
		}) {
			t.Errorf("Job %s has volumes %+v, want the optional ConfigMap %s", candidate.Name, spec.Volumes, bundle)
		}
		c := spec.Containers[0]
		if !slices.ContainsFunc(c.VolumeMounts, func(m corev1.VolumeMount) bool { return m.Name == "ca-bundle" && m.MountPath == sandbox.CADir }) ||
			!slices.ContainsFunc(c.Env, func(e corev1.EnvVar) bool {
				return e.Name == "SSL_CERT_DIR" && strings.HasPrefix(e.Value, sandbox.CADir+":")
			}) {
			t.Errorf("Job %s does not trust its CA bundle: mounts %+v, env %+v", candidate.Name, c.VolumeMounts, c.Env)
		}
	}
}

// archives answers Stat with stats in turn and Open with body.
type archives struct {
	stats   []objectstore.Object
	statErr error
	body    io.Reader
	openErr error
}

func (a *archives) Stat(context.Context, string) (objectstore.Object, error) {
	if a.statErr != nil {
		return objectstore.Object{}, a.statErr
	}
	o := a.stats[0]
	if len(a.stats) > 1 {
		a.stats = a.stats[1:]
	}
	return o, nil
}

func (a *archives) Open(context.Context, string) (io.ReadCloser, error) {
	if a.openErr != nil {
		return nil, a.openErr
	}
	return io.NopCloser(a.body), nil
}

// A backup is verified only by a full read of an archive that did not
// change while it was read; its checksum then guards every restore.
func TestVerify(t *testing.T) {
	data := "world-data!"
	sum := sha256.Sum256([]byte(data))
	staged := objectstore.Object{Size: int64(len(data)), ETag: "e1"}
	tests := []struct {
		name     string
		archives *archives
		want     VerifyResult
	}{
		{"a staged archive", &archives{stats: []objectstore.Object{staged}, body: strings.NewReader(data)},
			VerifyResult{SizeBytes: int64(len(data)), SHA256: hex.EncodeToString(sum[:]), ETag: "e1"}},
		{"a missing archive", &archives{statErr: objectstore.ErrNotFound},
			VerifyResult{Error: objectstore.ErrNotFound.Error()}},
		{"an archive that cannot be opened", &archives{stats: []objectstore.Object{staged}, openErr: errors.New("access denied")},
			VerifyResult{Error: "access denied"}},
		{"a read that fails", &archives{stats: []objectstore.Object{staged}, body: iotest.ErrReader(errors.New("connection reset"))},
			VerifyResult{Error: "reading staging/archive: connection reset"}},
		{"an archive replaced while it was read", &archives{stats: []objectstore.Object{staged, {Size: staged.Size, ETag: "e2"}},
			body: strings.NewReader(data)}, VerifyResult{Error: "the archive changed while it was verified"}},
		{"fewer bytes than the archive had", &archives{stats: []objectstore.Object{{Size: 12, ETag: "e1"}}, body: strings.NewReader(data)},
			VerifyResult{Error: "the archive changed while it was verified"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Verify(t.Context(), tt.archives, "staging/archive"); got != tt.want {
				t.Errorf("Verify = %+v, want %+v", got, tt.want)
			}
		})
	}
}
