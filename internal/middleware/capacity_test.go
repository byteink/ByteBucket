package middleware

import (
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"ByteBucket/internal/storage"
	"github.com/gin-gonic/gin"
)

func isolatedVolume(t *testing.T) {
	obj, up := storage.ObjectsRoot, storage.UploadsRoot
	storage.ObjectsRoot, storage.UploadsRoot = t.TempDir(), t.TempDir()
	t.Cleanup(func() {
		storage.ObjectsRoot, storage.UploadsRoot = obj, up
		if err := ConfigureCapacity(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestSharedAdmission(t *testing.T) {
	isolatedVolume(t)
	t.Setenv("MAX_CONCURRENT_UPLOADS", "1")
	if err := ConfigureCapacity(); err != nil {
		t.Fatal(err)
	}
	admin := gin.New()
	admin.Use(UploadAdmission(true))
	admin.Any("/api/s3/b/k", func(c *gin.Context) { c.Status(204) })
	check := func(method string, status int) {
		resp := httptest.NewRecorder()
		admin.ServeHTTP(resp, httptest.NewRequest(method, "/api/s3/b/k", nil))
		if resp.Code != status || (status == 503 && (!strings.Contains(resp.Body.String(), "SlowDown") || resp.Header().Get("Retry-After") == "")) {
			t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
		}
	}
	s3 := gin.New()
	s3.Use(UploadAdmission(false))
	s3.PUT("/b/k", func(c *gin.Context) { check("POST", 503); check("GET", 204); check("DELETE", 204) })
	s3.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("PUT", "/b/k", nil))
	check("POST", 204)
	t.Setenv("MIN_FREE_BYTES", "9223372036854775807")
	if err := ConfigureCapacity(); err != nil {
		t.Fatal(err)
	}
	check("PUT", 503)
	check("DELETE", 204)
	if StorageReady() {
		t.Fatal("ready below disk threshold")
	}
}

func TestCapacityConfig(t *testing.T) {
	isolatedVolume(t)
	for _, key := range []string{"MAX_CONCURRENT_UPLOADS", "MIN_FREE_BYTES", "MIN_FREE_INODES"} {
		t.Run(key, func(t *testing.T) {
			for _, value := range []string{"0", "-1", "abc", "9223372036854775808"} {
				t.Setenv(key, value)
				if ConfigureCapacity() == nil {
					t.Fatalf("accepted %s=%s", key, value)
				}
			}
		})
	}
}

func TestWritableVolume(t *testing.T) {
	isolatedVolume(t)
	if err := ConfigureCapacity(); err != nil {
		t.Fatal(err)
	}
	if !StorageReady() {
		t.Fatal("healthy data volume rejected")
	}
	for _, root := range []string{storage.UploadsRoot, storage.ObjectsRoot} {
		entries, err := os.ReadDir(root)
		if err != nil || len(entries) > 0 {
			t.Fatalf("probe leftovers %v %v", entries, err)
		}
	}
	if err := os.Remove(storage.ObjectsRoot); err != nil {
		t.Fatal(err)
	}
	if StorageReady() {
		t.Fatal("missing volume reported ready")
	}
}

func TestAdmissionExcludesAdminControlPlane(t *testing.T) {
	isolatedVolume(t)
	t.Setenv("MAX_CONCURRENT_UPLOADS", "4097")
	if ConfigureCapacity() == nil {
		t.Fatal("accepted oversized concurrency")
	}
	t.Setenv("MAX_CONCURRENT_UPLOADS", "1")
	t.Setenv("MIN_FREE_BYTES", "9223372036854775807")
	if err := ConfigureCapacity(); err != nil {
		t.Fatal(err)
	}
	admin := gin.New()
	admin.Use(UploadAdmission(true))
	admin.PUT("/api/config", func(c *gin.Context) { c.Status(204) })
	resp := httptest.NewRecorder()
	admin.ServeHTTP(resp, httptest.NewRequest("PUT", "/api/config", nil))
	if resp.Code != 204 {
		t.Fatalf("control plane refused: %d", resp.Code)
	}
}

func TestStorageCapacityMetrics(t *testing.T) {
	isolatedVolume(t)
	t.Setenv("MIN_FREE_INODES", "17")
	if err := ConfigureCapacity(); err != nil {
		t.Fatal(err)
	}
	scrape := func() string {
		resp := httptest.NewRecorder()
		PrometheusHandler().ServeHTTP(resp, httptest.NewRequest("GET", "/metrics", nil))
		if resp.Code != 200 {
			t.Fatal(resp.Code)
		}
		return resp.Body.String()
	}
	data := scrape()
	for _, want := range []string{"bytebucket_storage_ready 1", "bytebucket_storage_min_free_inodes 17", "bytebucket_storage_available_bytes ", "bytebucket_storage_available_inodes ", "bytebucket_uploads_rejected_total "} {
		if !strings.Contains(data, "\n"+want) {
			t.Fatalf("missing metric %s", want)
		}
	}
	if err := os.Remove(storage.UploadsRoot); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(scrape(), "\nbytebucket_storage_ready 0") {
		t.Fatal("missing volume was reported ready")
	}
}
