package backup

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/klauspost/compress/zstd"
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

func tarZst(t *testing.T, files map[string]string) string {
	t.Helper()
	var b bytes.Buffer
	zw, err := zstd.NewWriter(&b)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(zw)
	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Size: int64(len(body)), Mode: 0o644}); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(tw, body); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(tw.Close(), zw.Close()); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// The checksums of an archive that arrived as it was sent say nothing about
// whether it can be restored.
func TestVerifyRefusesADamagedArchive(t *testing.T) {
	data := tarZst(t, map[string]string{"world/level.dat": strings.Repeat("level", 1000)})
	var plain bytes.Buffer
	zw, _ := zstd.NewWriter(&plain)
	_, _ = zw.Write(make([]byte, 700)) // ends within a tar block
	_ = zw.Close()
	unended := func(file string, blocks int) string {
		var b bytes.Buffer
		zw, _ := zstd.NewWriter(&b)
		tw := tar.NewWriter(zw)
		_ = tw.WriteHeader(&tar.Header{Name: "level.dat", Size: int64(len(file)), Mode: 0o644})
		_, _ = tw.Write([]byte(file))
		_ = tw.Flush()
		_, _ = zw.Write(make([]byte, blocks*512))
		_ = zw.Close()
		return b.String()
	}
	for name, body := range map[string]string{
		"a tar that stops after a file":      unended("level", 0),
		"one that stops after zeros":         unended(strings.Repeat("\x00", 4096), 0),
		"one that stops after an empty file": unended("", 0),
		"one with half of its end":           unended(strings.Repeat("\x00", 700), 1),
		"empty":                              "", "cut": data[:len(data)-3], "a flipped bit": data[:20] + string(data[20]^1) + data[21:],
		"no tar.zst": "world-data!", "something after it": data + "more", "a cut tar in a whole zstd": plain.String(),
	} {
		t.Run(name, func(t *testing.T) {
			a := &archives{stats: []objectstore.Object{{Size: int64(len(body)), ETag: "e1"}}, body: strings.NewReader(body)}
			if got := Verify(t.Context(), a, "staging/archive"); !strings.HasPrefix(got.Error, "the archive is damaged: ") || got.SHA256 != "" {
				t.Errorf("Verify = %+v", got)
			}
		})
	}
}

// A backup is verified only by a full read of an archive that did not
// change while it was read; its checksum then guards every restore.
func TestVerify(t *testing.T) {
	data := tarZst(t, map[string]string{"world/level.dat": "level", "world/region/r.0.0.mca": strings.Repeat("terrain", 1000)})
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
		{"fewer bytes than the archive had", &archives{stats: []objectstore.Object{{Size: staged.Size + 1, ETag: "e1"}}, body: strings.NewReader(data)},
			VerifyResult{Error: "the archive changed while it was verified"}},
	}
	// Its last file ends with zeros, like many region files.
	zeros := tarZst(t, map[string]string{"r.0.0.mca": strings.Repeat("\x00", 4096)})
	whole := &archives{stats: []objectstore.Object{{Size: int64(len(zeros)), ETag: "e1"}}, body: strings.NewReader(zeros)}
	if got := Verify(t.Context(), whole, "staging/archive"); got.Error != "" {
		t.Errorf("a whole archive that ends with zeros: %s", got.Error)
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Verify(t.Context(), tt.archives, "staging/archive"); got != tt.want {
				t.Errorf("Verify = %+v, want %+v", got, tt.want)
			}
		})
	}
}
