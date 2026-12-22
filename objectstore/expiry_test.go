package objectstore

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Backblaze B2 ignores the tagging parameter and stores the request's body as
// the object. Recording an expiry must leave the archive as it is there.
func TestExpiryKeepsTheArchive(t *testing.T) {
	const (
		key     = "worlds/ns/11111111-1111-4111-8111-111111111111/22222222-2222-4222-8222-222222222222"
		archive = "the only copy of a world"
	)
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
		if r.URL.Query().Has("tagging") {
			_, _ = io.WriteString(w, "<Tagging><TagSet></TagSet></Tagging>")
			return
		}
		w.Header().Set("ETag", `"e"`)
		w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
		http.ServeContent(w, r, "", time.Time{}, strings.NewReader(body))
	}))
	defer srv.Close()
	s, err := New(Config{Endpoint: srv.URL, Bucket: "worlds-bucket", Region: "us-east-1", PathStyle: true, AccessKey: "k", SecretKey: "s"})
	if err != nil {
		t.Fatal(err)
	}

	if got, err := s.Expiry(t.Context(), key); err != nil || !got.IsZero() {
		t.Fatalf("expiry before one is recorded = %v %v", got, err)
	}
	want := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := s.SetExpiry(t.Context(), key, want); err != nil {
		t.Fatal(err)
	}
	if objects[key] != archive {
		t.Fatalf("recording an expiry replaced the archive with %q", objects[key])
	}
	if got, err := s.Expiry(t.Context(), key); err != nil || !got.Equal(want) {
		t.Fatalf("expiry = %v %v, want %v", got, err, want)
	}
	if err := s.Delete(t.Context(), key); err != nil || len(objects) != 0 {
		t.Fatalf("delete = %v, left %v", err, objects)
	}
	if err := s.SetExpiry(t.Context(), key, want); !errors.Is(err, ErrNotFound) || len(objects) != 0 {
		t.Fatalf("expiry of a deleted archive = %v, left %v; want ErrNotFound and no marker", err, objects)
	}
}
