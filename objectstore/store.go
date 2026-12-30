// Package objectstore is the operator's view of an S3-compatible backup
// location: multipart uploads through pre-signed part URLs, server-side
// copies, tags and listing. Credentials never leave the operator and its
// Jobs.
package objectstore

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/minio/minio-go/v7/pkg/tags"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
)

var ErrNotFound = errors.New("object not found")

// expiresTag is the tag that recorded when an orphaned archive expires
// (RFC 3339). Only read, for archives of Operator 0.7.0 and older. Retention
// is at most 8760h, so this and taggedExpiry can go once no installation ran
// one of them for a year.
const expiresTag = "qumine-expires-at"

// checksumMeta is the metadata key of a final archive's verified checksum.
const checksumMeta = "Qumine-Checksum"

type Object struct {
	Key          string
	Size         int64
	ETag         string
	LastModified time.Time
	Checksum     string
}

type Config struct {
	// Endpoint is the S3 API URL; empty means AWS S3.
	Endpoint  string
	Bucket    string
	Region    string
	PathStyle bool
	AccessKey string
	SecretKey string
	// CAPEM is trusted in addition to the system roots.
	CAPEM []byte
}

// SecretOpener opens a location's bucket with the credentials and the
// optional caBundle ConfigMap (key ca.crt) from namespace; reader must be
// uncached.
func SecretOpener(reader client.Reader, namespace, caBundle string) func(context.Context, *v1alpha1.MinecraftBackupLocation) (*S3, error) {
	return func(ctx context.Context, loc *v1alpha1.MinecraftBackupLocation) (*S3, error) {
		os := loc.Spec.ObjectStore
		if os == nil {
			return nil, fmt.Errorf("backup location %q has no object store", loc.Name)
		}
		var s corev1.Secret
		if err := reader.Get(ctx, types.NamespacedName{Namespace: namespace, Name: string(os.CredentialsSecretRef.Name)}, &s); err != nil {
			return nil, fmt.Errorf("reading credentials of backup location %q: %w", loc.Name, err)
		}
		cfg := Config{
			Endpoint: string(os.Endpoint), Bucket: os.Bucket, Region: os.Region, PathStyle: os.UsePathStyle,
			AccessKey: string(s.Data["AWS_ACCESS_KEY_ID"]), SecretKey: string(s.Data["AWS_SECRET_ACCESS_KEY"]),
		}
		if caBundle != "" {
			// Optional, as in the Jobs: without it the system roots apply.
			var cm corev1.ConfigMap
			if err := reader.Get(ctx, types.NamespacedName{Namespace: namespace, Name: caBundle}, &cm); client.IgnoreNotFound(err) != nil {
				return nil, fmt.Errorf("reading the CA bundle: %w", err)
			}
			cfg.CAPEM = []byte(cm.Data["ca.crt"])
		}
		return New(cfg)
	}
}

// openTTL is how long an Opener keeps a location's bucket open: rotated
// credentials and CA certificates apply within it.
const openTTL = 5 * time.Minute

// Opener keeps each location's bucket open for openTTL, so passes reuse its
// connections. A change of the location's spec opens it again at once.
type Opener struct {
	open    func(context.Context, *v1alpha1.MinecraftBackupLocation) (*S3, error)
	mu      sync.Mutex
	buckets map[types.UID]openBucket
}

type openBucket struct {
	s3         *S3
	generation int64
	expires    time.Time
}

func NewOpener(open func(context.Context, *v1alpha1.MinecraftBackupLocation) (*S3, error)) *Opener {
	return &Opener{open: open, buckets: map[types.UID]openBucket{}}
}

func (o *Opener) Open(ctx context.Context, loc *v1alpha1.MinecraftBackupLocation) (*S3, error) {
	o.mu.Lock()
	b, ok := o.buckets[loc.UID]
	o.mu.Unlock()
	if ok && b.generation == loc.Generation && time.Now().Before(b.expires) {
		return b.s3, nil
	}
	s, err := o.open(ctx, loc)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	o.mu.Lock()
	defer o.mu.Unlock()
	maps.DeleteFunc(o.buckets, func(_ types.UID, b openBucket) bool { return !now.Before(b.expires) })
	o.buckets[loc.UID] = openBucket{s3: s, generation: loc.Generation, expires: now.Add(openTTL)}
	return s, nil
}

// S3 is a bucket of an S3-compatible store.
type S3 struct {
	core   *minio.Core
	bucket string
	http   *http.Client
}

func New(cfg Config) (*S3, error) {
	host, secure := "s3.amazonaws.com", true
	if cfg.Endpoint != "" {
		u, err := url.Parse(cfg.Endpoint)
		if err != nil {
			return nil, fmt.Errorf("parsing endpoint: %w", err)
		}
		host, secure = u.Host, u.Scheme != "http"
	}
	lookup := minio.BucketLookupDNS
	if cfg.PathStyle {
		lookup = minio.BucketLookupPath
	}
	opts := &minio.Options{
		Creds:        credentials.NewStaticV4(cfg.AccessKey, cfg.SecretKey, ""),
		Secure:       secure,
		Region:       cfg.Region,
		BucketLookup: lookup,
	}
	tr, err := minio.DefaultTransport(secure)
	if err != nil {
		return nil, err
	}
	if len(cfg.CAPEM) > 0 {
		pool, err := x509.SystemCertPool()
		if err != nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(cfg.CAPEM) {
			return nil, errors.New("the CA bundle contains no certificates")
		}
		tr.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	opts.Transport = tr
	c, err := minio.NewCore(host, opts)
	if err != nil {
		return nil, err
	}
	return &S3{core: c, bucket: cfg.Bucket, http: &http.Client{Transport: tr}}, nil
}

func (s *S3) Check(ctx context.Context) error {
	ok, err := s.core.BucketExists(ctx, s.bucket)
	if err != nil {
		return fmt.Errorf("checking bucket %q: %w", s.bucket, err)
	}
	if !ok {
		return fmt.Errorf("bucket %q does not exist", s.bucket)
	}
	return nil
}

func (s *S3) StartUpload(ctx context.Context, key string) (string, error) {
	id, err := s.core.NewMultipartUpload(ctx, s.bucket, key, minio.PutObjectOptions{ContentType: "application/zstd"})
	if err != nil {
		return "", fmt.Errorf("starting an upload to %s: %w", key, err)
	}
	return id, nil
}

// PresignParts signs PUT URLs for parts 1..n.
func (s *S3) PresignParts(ctx context.Context, key, uploadID string, n int, ttl time.Duration) ([]string, error) {
	urls := make([]string, 0, n)
	for i := range n {
		u, err := s.core.Presign(ctx, http.MethodPut, s.bucket, key, ttl, url.Values{
			"partNumber": {strconv.Itoa(i + 1)}, "uploadId": {uploadID},
		})
		if err != nil {
			return nil, fmt.Errorf("signing part %d of %s: %w", i+1, key, err)
		}
		urls = append(urls, u.String())
	}
	return urls, nil
}

// Uploaded is what a capture says it uploaded.
type Uploaded struct {
	Parts     int
	SizeBytes int64
}

// Check compares it with the parts that the store has. A lost last part would
// otherwise complete as a shorter archive.
func (u Uploaded) Check(parts int, size int64) error {
	if u.Parts != parts || u.SizeBytes != size {
		return fmt.Errorf("the store has %d parts with %d bytes, but %d parts with %d bytes were uploaded", parts, size, u.Parts, u.SizeBytes)
	}
	return nil
}

// CompleteUpload checks the uploaded parts against want and their total size
// against maxBytes.
func (s *S3) CompleteUpload(ctx context.Context, key, uploadID string, maxBytes int64, want Uploaded) (int64, error) {
	var parts []minio.CompletePart
	var size int64
	marker := 0
	for {
		res, err := s.core.ListObjectParts(ctx, s.bucket, key, uploadID, marker, 1000)
		if err != nil {
			return 0, fmt.Errorf("listing the parts of %s: %w", key, err)
		}
		for _, p := range res.ObjectParts {
			parts = append(parts, minio.CompletePart{PartNumber: p.PartNumber, ETag: p.ETag})
			size += p.Size
		}
		if !res.IsTruncated {
			break
		}
		marker = res.NextPartNumberMarker
	}
	if len(parts) == 0 {
		return 0, errors.New("no parts were uploaded")
	}
	if size > maxBytes {
		return size, fmt.Errorf("upload of %d bytes exceeds the limit of %d", size, maxBytes)
	}
	// Parts must be consecutive from 1, so nothing is skipped silently.
	for i, p := range parts {
		if p.PartNumber != i+1 {
			return size, fmt.Errorf("part %d is missing", i+1)
		}
	}
	if err := want.Check(len(parts), size); err != nil {
		return size, err
	}
	if _, err := s.core.CompleteMultipartUpload(ctx, s.bucket, key, uploadID, parts, minio.PutObjectOptions{}); err != nil {
		return size, fmt.Errorf("completing %s: %w", key, err)
	}
	return size, nil
}

func (s *S3) AbortUpload(ctx context.Context, key, uploadID string) error {
	err := s.core.AbortMultipartUpload(ctx, s.bucket, key, uploadID)
	if err != nil && !isNotFound(err) {
		return fmt.Errorf("aborting the upload to %s: %w", key, err)
	}
	return nil
}

// Uploads lists the IDs of the multipart uploads in progress for key,
// oldest first.
func (s *S3) Uploads(ctx context.Context, key string) ([]string, error) {
	var ids []string
	keyMarker, idMarker := "", ""
	for {
		res, err := s.core.ListMultipartUploads(ctx, s.bucket, key, keyMarker, idMarker, "", 1000)
		if err != nil {
			return nil, fmt.Errorf("listing the uploads of %s: %w", key, err)
		}
		for _, u := range res.Uploads {
			if u.Key == key {
				ids = append(ids, u.UploadID)
			}
		}
		if !res.IsTruncated {
			return ids, nil
		}
		keyMarker, idMarker = res.NextKeyMarker, res.NextUploadIDMarker
	}
}

func (s *S3) Stat(ctx context.Context, key string) (Object, error) {
	info, err := s.core.StatObject(ctx, s.bucket, key, minio.StatObjectOptions{})
	if isNotFound(err) {
		err = ErrNotFound
	}
	if err != nil {
		return Object{}, fmt.Errorf("stat %s: %w", key, err)
	}
	return Object{Key: key, Size: info.Size, ETag: info.ETag, LastModified: info.LastModified,
		Checksum: info.UserMetadata[checksumMeta]}, nil
}

func (s *S3) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	obj, err := s.core.Client.GetObject(ctx, s.bucket, key, minio.GetObjectOptions{})
	if err == nil {
		if _, err = obj.Stat(); err != nil {
			_ = obj.Close()
		}
	}
	if isNotFound(err) {
		err = ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("opening %s: %w", key, err)
	}
	return obj, nil
}

// Copy copies src, which must still have srcETag, to dst server-side and
// records checksum as metadata. It fails if dst exists with another
// checksum, and succeeds without copying if it exists with the same.
func (s *S3) Copy(ctx context.Context, src, srcETag, dst, checksum string) error {
	if existing, err := s.Stat(ctx, dst); err == nil {
		if existing.Checksum == checksum {
			return nil
		}
		return fmt.Errorf("final key %q already exists with another checksum", dst)
	} else if !errors.Is(err, ErrNotFound) {
		return err
	}
	_, err := s.core.ComposeObject(ctx,
		minio.CopyDestOptions{Bucket: s.bucket, Object: dst, ReplaceMetadata: true,
			UserMetadata: map[string]string{checksumMeta: checksum}},
		minio.CopySrcOptions{Bucket: s.bucket, Object: src, MatchETag: srcETag})
	if err != nil {
		return fmt.Errorf("copying %s to %s: %w", src, dst, err)
	}
	return nil
}

func (s *S3) PresignGet(ctx context.Context, key string, ttl time.Duration) (string, error) {
	u, err := s.core.PresignedGetObject(ctx, s.bucket, key, ttl, nil)
	if err != nil {
		return "", fmt.Errorf("signing a download of %s: %w", key, err)
	}
	return u.String(), nil
}

// Expiry is when an orphaned archive may be deleted, or zero when none is
// recorded. Operator 0.7.0 and older recorded it in the archive's expiresTag.
func (s *S3) Expiry(ctx context.Context, key string) (time.Time, error) {
	marker, ok := expiryKey(key)
	if !ok {
		return time.Time{}, fmt.Errorf("%s is not an archive", key)
	}
	r, err := s.Open(ctx, marker)
	if errors.Is(err, ErrNotFound) {
		return s.taggedExpiry(ctx, key)
	}
	if err != nil {
		return time.Time{}, err
	}
	defer func() { _ = r.Close() }()
	raw, err := io.ReadAll(io.LimitReader(r, 64))
	if err != nil {
		return time.Time{}, fmt.Errorf("reading %s: %w", marker, err)
	}
	return parseExpiry(string(raw)), nil
}

// taggedExpiry reads the tag of earlier releases. It avoids the client's own
// call: a store that ignores the tagging parameter would answer with the
// archive, which that call downloads to the end and then fails to parse.
func (s *S3) taggedExpiry(ctx context.Context, key string) (time.Time, error) {
	fail := func(err error) (time.Time, error) {
		return time.Time{}, fmt.Errorf("reading the tags of %s: %w", key, err)
	}
	u, err := s.core.Presign(ctx, http.MethodGet, s.bucket, key, time.Minute, url.Values{"tagging": {""}})
	if err != nil {
		return fail(err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return fail(err)
	}
	resp, err := s.http.Do(req)
	if err != nil {
		// The error's URL carries the signature.
		if ue, ok := errors.AsType[*url.Error](err); ok {
			err = ue.Err
		}
		return fail(err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusBadRequest, http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotImplemented:
		// Stores disagree on how to refuse. Recording an expiry notices a
		// missing archive.
		return time.Time{}, nil
	default:
		return fail(errors.New(resp.Status))
	}
	// Ten tags of the largest size fit many times over. An answer cut short
	// is an error: a new expiry could be earlier than the recorded one.
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return fail(err)
	}
	t, err := tags.ParseObjectXML(bytes.NewReader(raw))
	if err != nil {
		return time.Time{}, nil // not a tag set, so the archive
	}
	return parseExpiry(t.ToMap()[expiresTag]), nil
}

// parseExpiry returns zero for a value it cannot read, so that the sweep
// records a new expiry instead of deleting the archive.
func parseExpiry(raw string) time.Time {
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}
	}
	return t
}

// SetExpiry records when an orphaned archive may be deleted, in a marker next
// to the archives. It never writes object tags: a store without them can take
// the request for an upload and replace the archive, as Backblaze B2 does.
func (s *S3) SetExpiry(ctx context.Context, key string, expiry time.Time) error {
	marker, ok := expiryKey(key)
	if !ok {
		return fmt.Errorf("%s is not an archive", key)
	}
	// Without the archive, nothing would ever remove its marker.
	if _, err := s.Stat(ctx, key); err != nil {
		return err
	}
	raw := expiry.UTC().Format(time.RFC3339)
	if _, err := s.core.Client.PutObject(ctx, s.bucket, marker, strings.NewReader(raw), int64(len(raw)),
		minio.PutObjectOptions{ContentType: "text/plain"}); err != nil {
		return fmt.Errorf("recording the expiry of %s: %w", key, err)
	}
	return nil
}

// Delete succeeds for a missing object. An archive's expiry marker goes last,
// so an interrupted deletion never makes the archive look unmarked.
func (s *S3) Delete(ctx context.Context, key string) error {
	keys := []string{key}
	if marker, ok := expiryKey(key); ok {
		keys = append(keys, marker)
	}
	for _, k := range keys {
		err := s.core.RemoveObject(ctx, s.bucket, k, minio.RemoveObjectOptions{})
		if err != nil && !isNotFound(err) {
			return fmt.Errorf("deleting %s: %w", k, err)
		}
	}
	return nil
}

func (s *S3) List(ctx context.Context, prefix string, fn func(Object) error) error {
	if prefix != "" && !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	// The iterator stops listing when the loop ends early; the channel
	// listing's goroutine would block until ctx ends.
	for info := range s.core.ListObjectsIter(ctx, s.bucket, minio.ListObjectsOptions{Prefix: prefix, Recursive: true}) {
		if info.Err != nil {
			return fmt.Errorf("listing %s: %w", prefix, info.Err)
		}
		if err := fn(Object{Key: info.Key, Size: info.Size, ETag: info.ETag, LastModified: info.LastModified}); err != nil {
			return err
		}
	}
	return nil
}

func isNotFound(err error) bool {
	code := minio.ToErrorResponse(err).Code
	return code == "NoSuchKey" || code == "NoSuchUpload" || code == "NotFound"
}
