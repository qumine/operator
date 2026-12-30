package optest

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/qumine/operator/objectstore"
)

// MemoryStore is the backup bucket of the tests. Uploaders write parts with
// PutPart instead of the pre-signed URLs.
type MemoryStore struct {
	mu      sync.Mutex
	objects map[string]*memObject
	uploads map[string]*memUpload
	nextID  int
	// used records every key an operation named.
	used map[string]bool
}

type memObject struct {
	data     []byte
	checksum string
	expiry   time.Time
	modified time.Time
}

type memUpload struct {
	key   string
	parts map[int][]byte
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{objects: map[string]*memObject{}, uploads: map[string]*memUpload{}, used: map[string]bool{}}
}

// Used reports whether any operation named key.
func (m *MemoryStore) Used(key string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.used[key]
}

func etag(b []byte) string { s := md5.Sum(b); return hex.EncodeToString(s[:]) }

func (m *MemoryStore) PutPart(uploadID string, n int, data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	u, ok := m.uploads[uploadID]
	if !ok {
		return fmt.Errorf("upload %s: %w", uploadID, objectstore.ErrNotFound)
	}
	u.parts[n] = data
	return nil
}

func (m *MemoryStore) Put(key string, data []byte, checksum string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objects[key] = &memObject{data: data, checksum: checksum, modified: time.Now()}
}

func (m *MemoryStore) OpenUploads() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.uploads)
}

func (m *MemoryStore) SetModified(key string, t time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if o, ok := m.objects[key]; ok {
		o.modified = t
	}
}

func (m *MemoryStore) Check(context.Context) error { return nil }

func (m *MemoryStore) StartUpload(_ context.Context, key string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.used[key] = true
	m.nextID++
	id := fmt.Sprintf("upload-%06d", m.nextID)
	m.uploads[id] = &memUpload{key: key, parts: map[int][]byte{}}
	return id, nil
}

func (m *MemoryStore) PresignParts(_ context.Context, key, uploadID string, n int, _ time.Duration) ([]string, error) {
	m.mu.Lock()
	m.used[key] = true
	m.mu.Unlock()
	urls := make([]string, n)
	for i := range urls {
		urls[i] = fmt.Sprintf("https://store.example/%s?uploadId=%s&partNumber=%d", key, uploadID, i+1)
	}
	return urls, nil
}

func (m *MemoryStore) CompleteUpload(_ context.Context, key, uploadID string, maxBytes int64, want objectstore.Uploaded) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.used[key] = true
	u, ok := m.uploads[uploadID]
	if !ok || u.key != key {
		return 0, fmt.Errorf("upload %s: %w", uploadID, objectstore.ErrNotFound)
	}
	var buf bytes.Buffer
	for i := 1; i <= len(u.parts); i++ {
		p, ok := u.parts[i]
		if !ok {
			return 0, fmt.Errorf("part %d is missing", i)
		}
		buf.Write(p)
	}
	if len(u.parts) == 0 {
		return 0, errors.New("no parts were uploaded")
	}
	if int64(buf.Len()) > maxBytes {
		return int64(buf.Len()), fmt.Errorf("upload of %d bytes exceeds the limit of %d", buf.Len(), maxBytes)
	}
	if err := want.Check(len(u.parts), int64(buf.Len())); err != nil {
		return int64(buf.Len()), err
	}
	m.objects[key] = &memObject{data: buf.Bytes(), modified: time.Now()}
	delete(m.uploads, uploadID)
	return int64(buf.Len()), nil
}

func (m *MemoryStore) AbortUpload(_ context.Context, key, uploadID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.used[key] = true
	delete(m.uploads, uploadID)
	return nil
}

func (m *MemoryStore) Uploads(_ context.Context, key string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.used[key] = true
	var ids []string
	for id, u := range m.uploads {
		if u.key == key {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids, nil
}

func (m *MemoryStore) Stat(_ context.Context, key string) (objectstore.Object, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.used[key] = true
	o, ok := m.objects[key]
	if !ok {
		return objectstore.Object{}, objectstore.ErrNotFound
	}
	return objectstore.Object{Key: key, Size: int64(len(o.data)), ETag: etag(o.data), LastModified: o.modified, Checksum: o.checksum}, nil
}

func (m *MemoryStore) Open(_ context.Context, key string) (io.ReadCloser, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.used[key] = true
	o, ok := m.objects[key]
	if !ok {
		return nil, objectstore.ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(o.data)), nil
}

func (m *MemoryStore) Copy(_ context.Context, src, srcETag, dst, checksum string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.used[src] = true
	m.used[dst] = true
	if d, ok := m.objects[dst]; ok {
		if d.checksum == checksum {
			return nil
		}
		return fmt.Errorf("final key %q already exists with another checksum", dst)
	}
	s, ok := m.objects[src]
	if !ok {
		return objectstore.ErrNotFound
	}
	if etag(s.data) != srcETag {
		return fmt.Errorf("source %q changed", src)
	}
	m.objects[dst] = &memObject{data: s.data, checksum: checksum, modified: time.Now()}
	return nil
}

func (m *MemoryStore) PresignGet(_ context.Context, key string, _ time.Duration) (string, error) {
	m.mu.Lock()
	m.used[key] = true
	m.mu.Unlock()
	return "memory://" + key, nil
}

func (m *MemoryStore) Expiry(_ context.Context, key string) (time.Time, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.used[key] = true
	o, ok := m.objects[key]
	if !ok {
		return time.Time{}, objectstore.ErrNotFound
	}
	return o.expiry, nil
}

func (m *MemoryStore) SetExpiry(_ context.Context, key string, expiry time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.used[key] = true
	o, ok := m.objects[key]
	if !ok {
		return objectstore.ErrNotFound
	}
	o.expiry = expiry
	return nil
}

func (m *MemoryStore) Delete(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.used[key] = true
	delete(m.objects, key)
	return nil
}

func (m *MemoryStore) List(_ context.Context, prefix string, fn func(objectstore.Object) error) error {
	if prefix != "" && !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	m.mu.Lock()
	var objs []objectstore.Object
	for k, o := range m.objects {
		if strings.HasPrefix(k, prefix) {
			objs = append(objs, objectstore.Object{Key: k, Size: int64(len(o.data)), ETag: etag(o.data), LastModified: o.modified, Checksum: o.checksum})
		}
	}
	m.mu.Unlock()
	slices.SortFunc(objs, func(a, b objectstore.Object) int { return strings.Compare(a.Key, b.Key) })
	for _, o := range objs {
		if err := fn(o); err != nil {
			return err
		}
	}
	return nil
}
