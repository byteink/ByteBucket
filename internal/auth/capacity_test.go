package auth

import (
	"net/http/httptest"
	"strings"
	"testing"

	"ByteBucket/internal/storage"

	"github.com/gin-gonic/gin"
)

func TestUnknownLengthSpoolRespectsDiskReserve(t *testing.T) {
	t.Cleanup(func() {
		if err := storage.ConfigureDiskReserve(); err != nil {
			t.Fatal(err)
		}
	})
	t.Setenv("MIN_FREE_BYTES", "9223372036854775807")
	if err := storage.ConfigureDiskReserve(); err != nil {
		t.Fatal(err)
	}
	old := storage.UploadsRoot
	storage.UploadsRoot = t.TempDir()
	t.Cleanup(func() { storage.UploadsRoot = old })
	resp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(resp)
	c.Request = httptest.NewRequest("PUT", "/bucket/key", strings.NewReader("body"))
	c.Request.ContentLength = -1
	serveVerifiedPayload(c, hashSHA256("body"))
	if resp.Code != 503 || !strings.Contains(resp.Body.String(), "SlowDown") {
		t.Fatalf("expected 503 SlowDown, got %d: %s", resp.Code, resp.Body.String())
	}
}
