package objectstore

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/tags"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
)

// An object store with a public certificate opens while the configured CA
// bundle is missing: the operator's ConfigMap is optional, so a deployment
// that names it without creating it keeps its locations working.
func TestSecretOpenerWithoutTheCABundle(t *testing.T) {
	secret := &corev1.Secret{Namespace: "qumine-system", Name: "s3",
		Data: map[string][]byte{"AWS_ACCESS_KEY_ID": []byte("k"), "AWS_SECRET_ACCESS_KEY": []byte("s")}}
	loc := &v1alpha1.MinecraftBackupLocation{Name: "public",
		Spec: v1alpha1.MinecraftBackupLocationSpec{ObjectStore: &v1alpha1.ObjectStoreLocation{Bucket: "b",
			CredentialsSecretRef: v1alpha1.OperatorSecretReference{Name: "s3"}}}}
	open := SecretOpener(fake.NewClientBuilder().WithObjects(secret).Build(), "qumine-system", "qumine-ca-bundle")
	if _, err := open(t.Context(), loc); err != nil {
		t.Errorf("opening the store: %v", err)
	}
}

// Passes reuse a location's open bucket, but rotated credentials reach it
// within openTTL, a spec change at once, and credentials that could not be
// read on the next pass.
func TestOpenerRotatesCredentials(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		key, missing := "old-key", true
		o := NewOpener(func(context.Context, *v1alpha1.MinecraftBackupLocation) (*S3, error) {
			if missing {
				return nil, errors.New("the credentials Secret does not exist")
			}
			return &S3{bucket: key}, nil
		})
		loc := &v1alpha1.MinecraftBackupLocation{UID: "11111111-1111-4111-8111-111111111111", Generation: 1}
		opens := func(want string) {
			t.Helper()
			if s, err := o.Open(t.Context(), loc); err != nil || s.bucket != want {
				t.Fatalf("open = %+v, %v; want the bucket of %s", s, err, want)
			}
		}
		if _, err := o.Open(t.Context(), loc); err == nil {
			t.Fatal("opened without credentials")
		}
		missing = false
		opens("old-key")
		key = "new-key"
		time.Sleep(openTTL - time.Second)
		opens("old-key")
		time.Sleep(time.Second)
		opens("new-key")
		key, loc.Generation = "moved", 2
		opens("moved")
	})
}

// TestMinIO runs S3 against the real S3 API at QUMINE_S3_TEST_ENDPOINT, for
// example RustFS at http://localhost:9000:
//
//	docker run -d -p 9000:9000 -e RUSTFS_ACCESS_KEY=qumine -e RUSTFS_SECRET_KEY=qumine-secret rustfs/rustfs /data
func TestMinIO(t *testing.T) {
	endpoint := os.Getenv("QUMINE_S3_TEST_ENDPOINT")
	if endpoint == "" {
		t.Skip("QUMINE_S3_TEST_ENDPOINT is not set")
	}
	ctx := t.Context()
	cfg := Config{Endpoint: endpoint, Bucket: "qumine-test", Region: "us-east-1", PathStyle: true,
		AccessKey: cmp.Or(os.Getenv("QUMINE_S3_TEST_ACCESS_KEY"), "qumine"), SecretKey: cmp.Or(os.Getenv("QUMINE_S3_TEST_SECRET_KEY"), "qumine-secret")}
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.core.MakeBucket(ctx, cfg.Bucket, minio.MakeBucketOptions{Region: cfg.Region}); err != nil {
		if r := minio.ToErrorResponse(err); r.Code != "BucketAlreadyOwnedByYou" && r.Code != "BucketAlreadyExists" {
			t.Fatal(err)
		}
	}
	if err := s.Check(ctx); err != nil {
		t.Fatal(err)
	}

	// Keys of this run only, removed afterwards, so a failed run never
	// poisons the next.
	prefix := "test-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	staging, final := prefix+"/.staging/b1/archive", prefix+"/ns/11111111-1111-4111-8111-111111111111/22222222-2222-4222-8222-222222222222"
	id, err := s.StartUpload(ctx, staging)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = s.AbortUpload(ctx, staging, id)
		for _, k := range []string{staging, final} {
			_ = s.Delete(ctx, k)
		}
	})

	// The operator trusts an upload ID only when the store lists it for the
	// exact key, not for a key that merely shares the prefix.
	other, err := s.StartUpload(ctx, staging+"-other")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.AbortUpload(context.Background(), staging+"-other", other) })
	if ids, err := s.Uploads(ctx, staging); err != nil || len(ids) != 1 || ids[0] != id {
		t.Fatalf("uploads of %s = %v %v, want [%s]", staging, ids, err, id)
	}

	// An uploader without credentials fills a multipart upload through the
	// pre-signed part URLs (parts other than the last must be >= 5 MiB).
	urls, err := s.PresignParts(ctx, staging, id, 3, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	part1 := bytes.Repeat([]byte("a"), 5<<20)
	part2 := []byte("tail")
	want := sha256.New()
	for i, data := range [][]byte{part1, part2} {
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, urls[i], bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("uploading part %d: %v", i+1, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("uploading part %d: %s", i+1, resp.Status)
		}
		want.Write(data)
	}
	if _, err := s.CompleteUpload(ctx, staging, id, 1024, Uploaded{}); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("an upload over the limit must be refused: %v", err)
	}
	total := int64(len(part1) + len(part2))
	for _, want := range []Uploaded{{Parts: 3, SizeBytes: total + 5}, {Parts: 2, SizeBytes: total - 1}, {}} {
		if _, err := s.CompleteUpload(ctx, staging, id, 10<<20, want); err == nil || !strings.Contains(err.Error(), "the store has 2 parts") {
			t.Fatalf("an upload that is not %+v must be refused: %v", want, err)
		}
	}
	size, err := s.CompleteUpload(ctx, staging, id, 10<<20, Uploaded{Parts: 2, SizeBytes: total})
	if err != nil || size != total {
		t.Fatalf("completing: %d %v", size, err)
	}
	if ids, err := s.Uploads(ctx, staging); err != nil || len(ids) != 0 {
		t.Errorf("uploads after completion = %v %v", ids, err)
	}

	obj, err := s.Stat(ctx, staging)
	if err != nil {
		t.Fatal(err)
	}
	r, err := s.Open(ctx, staging)
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.New()
	n, err := io.Copy(h, r)
	_ = r.Close()
	if err != nil || n != size {
		t.Fatalf("reading staged archive: got %d of %d bytes, err = %v", n, size, err)
	}
	if !bytes.Equal(h.Sum(nil), want.Sum(nil)) {
		t.Fatal("staged archive differs from the uploaded parts")
	}
	sum := "sha256:" + hex.EncodeToString(h.Sum(nil))

	if err := s.Copy(ctx, staging, "wrong-etag", final, sum); err == nil {
		t.Fatal("a copy of a changed source must fail")
	}
	if err := s.Copy(ctx, staging, obj.ETag, final, sum); err != nil {
		t.Fatalf("copying: %v", err)
	}
	if err := s.Copy(ctx, staging, obj.ETag, final, sum); err != nil {
		t.Fatalf("a repeated copy is idempotent: %v", err)
	}
	if err := s.Copy(ctx, staging, obj.ETag, final, "sha256:other"); err == nil {
		t.Fatal("a final key must never be replaced")
	}
	if got, err := s.Stat(ctx, final); err != nil || got.Checksum != sum || got.Size != size {
		t.Fatalf("final = %+v %v", got, err)
	}
	// Older operators tagged the archive. A marker replaces that expiry.
	older, err := tags.NewTags(map[string]string{expiresTag: "2029-01-01T00:00:00Z"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.core.PutObjectTagging(ctx, cfg.Bucket, final, older, minio.PutObjectTaggingOptions{}); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Expiry(ctx, final); err != nil || got.Year() != 2029 {
		t.Fatalf("expiry of a tagged archive = %v %v", got, err)
	}
	expiry := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := s.SetExpiry(ctx, final, expiry); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Expiry(ctx, final); err != nil || !got.Equal(expiry) {
		t.Fatalf("expiry = %v %v", got, err)
	}
	if got, err := s.Stat(ctx, final); err != nil || got.Size != size || got.Checksum != sum {
		t.Fatalf("recording an expiry changed the archive: %+v %v", got, err)
	}
	var keys []string
	if err := s.List(ctx, prefix, func(o Object) error { keys = append(keys, o.Key); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(keys) != 3 {
		t.Errorf("listed %v", keys)
	}
	u, err := s.PresignGet(ctx, final, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.ContentLength != size {
		t.Fatalf("download: got %s and %d bytes, want 200 OK and %d bytes", resp.Status, resp.ContentLength, size)
	}
	for _, k := range []string{staging, final, prefix + "/missing"} {
		if err := s.Delete(ctx, k); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Stat(ctx, final); !errors.Is(err, ErrNotFound) {
		t.Errorf("stat after delete = %v", err)
	}
	// A backup's finalizer records the expiry in a terminating namespace and
	// moves on when someone already deleted it.
	if err := s.SetExpiry(ctx, final, expiry); !errors.Is(err, ErrNotFound) {
		t.Errorf("expiry of a deleted archive = %v, want ErrNotFound", err)
	}
}
