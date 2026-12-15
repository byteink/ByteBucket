package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ByteBucket/internal/handlers"
	"ByteBucket/internal/middleware"
	"ByteBucket/internal/storage"

	dto "github.com/prometheus/client_model/go"
)

func TestCapBeforeSpooling(t *testing.T) {
	for _, length := range []int64{-1, handlers.MaxCompletionBytes + 1} {
		req := httptest.NewRequest(http.MethodPost, "/b/k?uploadId=id", strings.NewReader(strings.Repeat("x", handlers.MaxCompletionBytes+1)))
		req.ContentLength = length
		resp := httptest.NewRecorder()
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if n, _ := io.Copy(io.Discard, r.Body); n > handlers.MaxCompletionBytes {
				t.Errorf("spooled %d", n)
			}
			w.WriteHeader(200)
		})
		withBodyLimit(handler, storageBodyLimit).ServeHTTP(resp, req)
		if resp.Code != 413 || !strings.Contains(resp.Body.String(), "EntityTooLarge") {
			t.Errorf("got %d %s", resp.Code, resp.Body.String())
		}
	}
}

func TestStorageMaintenance(t *testing.T) {
	old, uploads := storage.ObjectsRoot, storage.UploadsRoot
	t.Cleanup(func() { storage.ObjectsRoot, storage.UploadsRoot = old, uploads })
	storage.ObjectsRoot, storage.UploadsRoot = t.TempDir(), t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	t.Setenv("MULTIPART_TTL_HOURS", "9999999999999999")
	if startStorage(ctx) == nil {
		t.Error("accepted overflowing TTL")
	}
	t.Setenv("MULTIPART_TTL_HOURS", "1")
	up, err := storage.CreateMultipartUpload("b", "k", nil)
	if err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(filepath.Join(storage.UploadsRoot, "b", up.UploadID), oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	if err := startStorage(ctx); err != nil {
		t.Fatal(err)
	}
	cancel()
	if _, err := storage.GetMultipartUpload("b", "k", up.UploadID); !errors.Is(err, storage.ErrNoSuchUpload) {
		t.Errorf("expired upload retained %v", err)
	}
}

func TestRecoveredSessionGauge(t *testing.T) {
	old, uploads := storage.ObjectsRoot, storage.UploadsRoot
	t.Cleanup(func() { storage.ObjectsRoot, storage.UploadsRoot = old, uploads })
	storage.ObjectsRoot, storage.UploadsRoot = t.TempDir(), t.TempDir()
	if _, err := storage.CreateMultipartUpload("b", "pending", nil); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := startStorage(ctx); err != nil {
		t.Fatal(err)
	}
	var m dto.Metric
	if err := middleware.MultipartUploadsInProgress.Write(&m); err != nil {
		t.Fatal(err)
	}
	if m.GetGauge().GetValue() != 1 {
		t.Fatalf("expected one pending session: %v", m.GetGauge())
	}
}

func TestInvalidUploadSettings(t *testing.T) {
	for _, key := range []string{"MAX_CONCURRENT_UPLOADS", "MULTIPART_TTL_HOURS"} {
		t.Run(key, func(t *testing.T) {
			t.Setenv(key, "0")
			if startStorage(t.Context()) == nil {
				t.Fatal("invalid storage setting accepted")
			}
		})
	}
}

func TestRecoveryPrecedesTraffic(t *testing.T) {
	old, uploads := storage.ObjectsRoot, storage.UploadsRoot
	t.Cleanup(func() { storage.ObjectsRoot, storage.UploadsRoot = old, uploads })
	storage.ObjectsRoot, storage.UploadsRoot = t.TempDir(), t.TempDir()
	dir := filepath.Join(storage.ObjectsRoot, storage.JournalDir)
	if err := os.WriteFile(dir, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if startStorage(t.Context()) == nil {
		t.Fatal("ignored journal error")
	}
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	storage.UploadsRoot = filepath.Join(storage.UploadsRoot, "file")
	if err := os.WriteFile(storage.UploadsRoot, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if startStorage(t.Context()) == nil {
		t.Fatal("ignored upload directory error")
	}
}
