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

// Stores without object tags still keep an archive's expiry, so a deleted
// namespace never waits on one and its archives do expire.
func TestExpiryWithoutObjectTags(t *testing.T) {
	const (
		key    = "worlds/ns/11111111-1111-4111-8111-111111111111/22222222-2222-4222-8222-222222222222"
		marker = "worlds/.expiry/ns/11111111-1111-4111-8111-111111111111/22222222-2222-4222-8222-222222222222"
		expiry = "2030-01-01T00:00:00Z"
	)
	for name, tc := range map[string]struct {
		put, get int
		denied   bool
	}{
		"not implemented":  {put: http.StatusNotImplemented, get: http.StatusNotImplemented},
		"bad request":      {put: http.StatusBadRequest, get: http.StatusOK},
		"silently ignored": {put: http.StatusOK, get: http.StatusOK},
		"denied":           {put: http.StatusForbidden, get: http.StatusOK, denied: true},
	} {
		t.Run(name, func(t *testing.T) {
			objects := map[string]string{key: "archive"}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				k := strings.TrimPrefix(r.URL.Path, "/worlds-bucket/")
				if r.URL.Query().Has("tagging") {
					status := tc.get
					if r.Method == http.MethodPut {
						status = tc.put
					}
					w.WriteHeader(status)
					if status == http.StatusOK {
						_, _ = io.WriteString(w, "<Tagging><TagSet></TagSet></Tagging>")
					}
					return
				}
				switch r.Method {
				case http.MethodPut:
					b, _ := io.ReadAll(r.Body)
					body := string(b)
					if strings.HasPrefix(r.Header.Get("X-Amz-Content-Sha256"), "STREAMING-") {
						_, body, _ = strings.Cut(body, "\r\n")
						body, _, _ = strings.Cut(body, "\r\n")
					}
					objects[k] = body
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
				if r.Method != http.MethodPut {
					http.ServeContent(w, r, "", time.Time{}, strings.NewReader(body))
				}
			}))
			defer srv.Close()
			s, err := New(Config{Endpoint: srv.URL, Bucket: "worlds-bucket", Region: "us-east-1", PathStyle: true, AccessKey: "k", SecretKey: "s"})
			if err != nil {
				t.Fatal(err)
			}

			err = s.SetTags(t.Context(), key, map[string]string{ExpiresTag: expiry})
			if tc.denied {
				if err == nil || objects[marker] != "" {
					t.Fatalf("a denied tag = %v with marker %q, want an error and no marker", err, objects[marker])
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got, err := s.Tags(t.Context(), key); err != nil || got[ExpiresTag] != expiry {
				t.Fatalf("tags = %v %v, want the expiry", got, err)
			}
			if err := s.Delete(t.Context(), key); err != nil || len(objects) != 0 {
				t.Fatalf("delete = %v, left %v", err, objects)
			}
			if err := s.SetTags(t.Context(), key, map[string]string{ExpiresTag: expiry}); !errors.Is(err, ErrNotFound) || len(objects) != 0 {
				t.Fatalf("tagging a deleted archive = %v, left %v; want ErrNotFound and no marker", err, objects)
			}
		})
	}
}
