package objectstore

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Backblaze B2 ignores the tagging parameter of a PUT and stores its body as
// the object. This store ignores it on a GET as well, which B2 does not.
// Recording and reading an expiry must neither replace the archive nor
// download it.
func TestExpiryKeepsTheArchive(t *testing.T) {
	const (
		key = "worlds/ns/11111111-1111-4111-8111-111111111111/22222222-2222-4222-8222-222222222222"
	)
	archive := "\x1f\x8b\x08\x00" + strings.Repeat("the only copy of a world", 1<<21)
	var sent atomic.Int64
	objects := map[string]string{key: archive}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		k := strings.TrimPrefix(r.URL.Path, "/worlds-bucket/")
		switch r.Method {
		case http.MethodPut:
			b, _ := io.ReadAll(r.Body)
			body := string(b)
			if strings.HasPrefix(r.Header.Get("X-Amz-Content-Sha256"), "STREAMING-") {
				_, body, _ = strings.Cut(body, "\r\n")
				body, _, _ = strings.Cut(body, "\r\n")
			}
			objects[k] = body
			w.Header().Set("ETag", `"e"`)
			return
		case http.MethodDelete:
			delete(objects, k)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		body, ok := objects[k]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			if r.Method != http.MethodHead {
				_, _ = io.WriteString(w, "<Error><Code>NoSuchKey</Code></Error>")
			}
			return
		}
		w.Header().Set("ETag", `"e"`)
		w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
		http.ServeContent(countingWriter{w, &sent}, r, "", time.Time{}, strings.NewReader(body))
	}))
	defer srv.Close()
	s, err := New(Config{Endpoint: srv.URL, Bucket: "worlds-bucket", Region: "us-east-1", PathStyle: true, AccessKey: "k", SecretKey: "s"})
	if err != nil {
		t.Fatal(err)
	}

	if got, err := s.Expiry(t.Context(), key); err != nil || !got.IsZero() {
		t.Fatalf("expiry before one is recorded = %v %v", got, err)
	}
	if n := sent.Load(); n > int64(len(archive))/2 {
		t.Fatalf("reading the expiry downloaded %d of %d bytes", n, len(archive))
	}
	want := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := s.SetExpiry(t.Context(), key, want); err != nil {
		t.Fatal(err)
	}
	if objects[key] != archive {
		t.Fatalf("recording an expiry replaced the archive with %.200q", objects[key])
	}
	if got, err := s.Expiry(t.Context(), key); err != nil || !got.Equal(want) {
		t.Fatalf("expiry = %v %v, want %v", got, err, want)
	}
	if err := s.Delete(t.Context(), key); err != nil || len(objects) != 0 {
		t.Fatalf("delete = %v, left %d objects", err, len(objects))
	}
	if err := s.SetExpiry(t.Context(), key, want); !errors.Is(err, ErrNotFound) || len(objects) != 0 {
		t.Fatalf("expiry of a deleted archive = %v, left %d objects; want ErrNotFound and no marker", err, len(objects))
	}
}

type countingWriter struct {
	http.ResponseWriter
	n *atomic.Int64
}

func (c countingWriter) Write(b []byte) (int, error) {
	n, err := c.ResponseWriter.Write(b)
	c.n.Add(int64(n))
	return n, err
}

// Archives orphaned under 0.7.0 and older keep the expiry in their tag.
func TestExpiryOfEarlierReleases(t *testing.T) {
	const (
		key = "worlds/ns/11111111-1111-4111-8111-111111111111/22222222-2222-4222-8222-222222222222"
		tag = "<Tagging><TagSet><Tag><Key>" + expiresTag + "</Key><Value>2030-01-01T00:00:00Z</Value></Tag></TagSet></Tagging>"
	)
	for _, tt := range []struct {
		name, body string
		status     int
		cut, fails bool
		want       time.Time
	}{
		{name: "tagged", status: http.StatusOK, body: tag, want: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)},
		{name: "untagged", status: http.StatusOK, body: "<Tagging><TagSet></TagSet></Tagging>"},
		{name: "no tag support", status: http.StatusNotImplemented},
		{name: "denied", status: http.StatusForbidden, fails: true},
		{name: "cut short", status: http.StatusOK, body: tag[:60], cut: true, fails: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !r.URL.Query().Has("tagging") {
					w.WriteHeader(http.StatusNotFound)
					if r.Method != http.MethodHead {
						_, _ = io.WriteString(w, "<Error><Code>NoSuchKey</Code></Error>")
					}
					return
				}
				if tt.cut {
					w.Header().Set("Content-Length", "1000")
				}
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			}))
			defer srv.Close()
			s, err := New(Config{Endpoint: srv.URL, Bucket: "worlds-bucket", Region: "us-east-1", PathStyle: true, AccessKey: "k", SecretKey: "s"})
			if err != nil {
				t.Fatal(err)
			}
			got, err := s.Expiry(t.Context(), key)
			if (err != nil) != tt.fails || !got.Equal(tt.want) {
				t.Errorf("expiry = %v %v, want %v, error %v", got, err, tt.want, tt.fails)
			}
			if err != nil && strings.Contains(err.Error(), "X-Amz-Signature") {
				t.Errorf("the error carries a signed URL: %v", err)
			}
		})
	}
}
