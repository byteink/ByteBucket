package handlers

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ByteBucket/internal/storage"

	"github.com/gin-gonic/gin"
)

func TestStaleAnonymousGrant(t *testing.T) {
	dir := seedACLBucket(t, "bkt")
	path := filepath.Join(dir, "bkt", "key")
	if err := os.WriteFile(path, []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".meta", []byte(`{"acl":"private"}`), 0600); err != nil {
		t.Fatal(err)
	}
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("authMethod", "anonymous") })
	r.GET("/:bucket/*objectKey", DownloadObjectHandler)
	r.HEAD("/:bucket/*objectKey", GetObjectMetadataHandler)
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(method, "/bkt/key", nil))
		if w.Code != http.StatusForbidden {
			t.Errorf("%s returned %d, want 403", method, w.Code)
		}
	}
	if err := storage.SetObjectACL(path, storage.ACLPublicRead); err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(method, "/bkt/key", nil))
		if w.Code != http.StatusOK {
			t.Errorf("%s returned %d, want 200", method, w.Code)
		}
	}
}

func TestBackfillPreservesOpenMetadata(t *testing.T) {
	dir := seedACLBucket(t, "bkt")
	path := filepath.Join(dir, "bkt", "key")
	if err := os.WriteFile(path, []byte("payload"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".meta", []byte(`{"acl":"private"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(path+".meta", path+".old"); err != nil {
		t.Fatal(err)
	}
	if _, err := loadOrBackfillETag(path); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(path + ".old"); err != nil || string(data) != `{"acl":"private"}` {
		t.Fatalf("backfill mutated old snapshot: %s %v", data, err)
	}
}

type deleteBeforeACL struct {
	path string
	body *strings.Reader
}

func (r *deleteBeforeACL) Read(b []byte) (int, error) {
	if r.path != "" {
		if err := os.Remove(r.path); err != nil {
			return 0, err
		}
		r.path = ""
	}
	return r.body.Read(b)
}

func TestACLRechecksExistenceAfterBody(t *testing.T) {
	dir := seedACLBucket(t, "bkt")
	path := filepath.Join(dir, "bkt", "key")
	writeObj(t, dir, "bkt", "key", "data")
	req := httptest.NewRequest("PUT", "/bkt/key?acl", &deleteBeforeACL{path, strings.NewReader(`{"canned":"public-read"}`)})
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	newACLTestEngine().ServeHTTP(w, req)
	if w.Code != 404 {
		t.Fatalf("ACL update after deletion: %d", w.Code)
	}
}

func TestCopyWaitsForSourcePublication(t *testing.T) {
	dir := seedACLBucket(t, "bkt")
	writeObj(t, dir, "bkt", "key", "data")
	path := filepath.Join(dir, "bkt", "key")
	r := newCopyEngine()
	req := httptest.NewRequest("PUT", "/bkt/destination", nil)
	req.Header.Set("x-amz-copy-source", "/bkt/key")
	w := httptest.NewRecorder()
	done := make(chan struct{})
	unlock := lockObjectPath(path)
	go func() { defer close(done); r.ServeHTTP(w, req) }()
	select {
	case <-done:
		unlock()
		t.Fatalf("copy read incomplete publication, status %d", w.Code)
	case <-time.After(50 * time.Millisecond):
	}
	err := os.WriteFile(path+".meta", []byte(`{"Content-Type":"text/csv"}`), 0600)
	unlock()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("copy blocked after publication")
	}
	if err != nil {
		t.Fatal(err)
	}
	if w.Code != 200 || readMeta(t, dir, "bkt", "destination")["Content-Type"] != "text/csv" {
		t.Fatalf("copy lost metadata: %d", w.Code)
	}
}

func TestHeadReflectsDataFile(t *testing.T) {
	dir := seedACLBucket(t, "bkt")
	path := filepath.Join(dir, "bkt", "key")
	r := gin.New()
	r.HEAD("/:bucket/*objectKey", GetObjectMetadataHandler)
	if err := os.WriteFile(path+".meta", []byte(`{"ETag":"old"}`), 0600); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodHead, "/bkt/key", nil))
	if w.Code != 404 {
		t.Errorf("orphan metadata returned %d", w.Code)
	}
	if err := os.Remove(path + ".meta"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodHead, "/bkt/key", nil))
	if w.Code != 200 || w.Header().Get("ETag") != expectedETag([]byte("data")) {
		t.Errorf("legacy payload returned %d %s", w.Code, w.Header().Get("ETag"))
	}
}
