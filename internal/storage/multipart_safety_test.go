package storage

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func testUpload(t *testing.T) *MultipartUpload {
	t.Helper()
	up, err := CreateMultipartUpload("audit", "report", nil)
	if err != nil {
		t.Fatal(err)
	}
	return up
}

func TestMultipartPreservesDistinctObject(t *testing.T) {
	root, _ := withTempRoots(t)
	original := filepath.Join(root, "audit", "report.mpu.tmp")
	if err := os.MkdirAll(filepath.Dir(original), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(original, []byte("original"), 0644); err != nil {
		t.Fatal(err)
	}
	up := testUpload(t)
	p, err := UploadPart(up.Bucket, up.Key, up.UploadID, 1, strings.NewReader("new"))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := CompleteMultipartUpload(up.Bucket, up.Key, up.UploadID, []UploadedPart{*p}); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(original); err != nil || string(b) != "original" {
		t.Fatalf("unrelated object %q, %v", b, err)
	}
}

func TestMultipartSamePartConcurrent(t *testing.T) {
	withTempRoots(t)
	up := testUpload(t)
	r, w := io.Pipe()
	defer func() {
		if err := w.Close(); err != nil {
			t.Error(err)
		}
	}()
	done := make(chan error, 1)
	go func() {
		defer func() {
			if err := r.Close(); err != nil {
				t.Error(err)
			}
		}()
		_, err := UploadPart(up.Bucket, up.Key, up.UploadID, 1, r)
		done <- err
	}()
	if _, err := io.WriteString(w, "first"); err != nil {
		t.Fatal(err)
	}
	second, err := UploadPart(up.Bucket, up.Key, up.UploadID, 1, strings.NewReader("second"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(w, "overlap"); err != nil {
		t.Fatal(err)
	}
	if err := w.CloseWithError(io.ErrUnexpectedEOF); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal(err)
	}
	assertPublishedPart(t, up, second.ETag)
}

func assertPublishedPart(t *testing.T, up *MultipartUpload, etag string) {
	t.Helper()
	listed, err := ListParts(up.Bucket, up.Key, up.UploadID)
	if err != nil || len(listed) != 1 || listed[0].ETag != etag {
		t.Fatalf("concurrent write corrupted successful part: %v %v", listed, err)
	}
}

func TestMultipartRejectsAlias(t *testing.T) {
	withTempRoots(t)
	up := testUpload(t)
	if err := AbortMultipartUpload(up.Bucket, up.Key, "./"+up.UploadID); !errors.Is(err, ErrNoSuchUpload) {
		t.Fatalf("alias bypasses coordination: %v", err)
	}
}

func TestMultipartSessionCap(t *testing.T) {
	_, root := withTempRoots(t)
	for i := 0; i < maxUploadsPerBucket; i++ {
		if err := os.MkdirAll(filepath.Join(root, "audit", uuid.NewString()), 0755); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := CreateMultipartUpload("audit", "report", nil); !errors.Is(err, ErrTooManyUploads) {
		t.Fatal("unbounded creation")
	}
}

func TestMultipartPartCount(t *testing.T) {
	withTempRoots(t)
	up := testUpload(t)
	if _, _, err := CompleteMultipartUpload(up.Bucket, up.Key, up.UploadID, make([]UploadedPart, MaxPartNumber+1)); !errors.Is(err, ErrTooManyParts) {
		t.Fatalf("invalid count: %v", err)
	}
}

func TestMultipartIgnoresUnselectedParts(t *testing.T) {
	_, root := withTempRoots(t)
	up := testUpload(t)
	p, err := UploadPart(up.Bucket, up.Key, up.UploadID, 1, strings.NewReader("selected"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing", filepath.Join(root, "audit", up.UploadID, "00002")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := CompleteMultipartUpload(up.Bucket, up.Key, up.UploadID, []UploadedPart{*p}); err != nil {
		t.Fatal(err)
	}
}

func TestMultipartBudget(t *testing.T) {
	withTempRoots(t)
	up := testUpload(t)
	p, err := UploadPart(up.Bucket, up.Key, up.UploadID, 1, strings.NewReader("existing"))
	if err != nil {
		t.Fatal(err)
	}
	old := volume.minBytes
	volume.minBytes = ^uint64(0)
	t.Cleanup(func() { volume.minBytes = old })
	if _, err := CreateMultipartUpload("audit", "other", nil); !IsCapacityError(err) {
		t.Errorf("manifest budget: %v", err)
	}
	if _, err := UploadPart(up.Bucket, up.Key, up.UploadID, 2, strings.NewReader("other")); !IsCapacityError(err) {
		t.Errorf("part budget: %v", err)
	}
	if _, _, err := CompleteMultipartUpload(up.Bucket, up.Key, up.UploadID, []UploadedPart{*p}); !IsCapacityError(err) {
		t.Errorf("assembly budget: %v", err)
	}
	if parts, err := ListParts(up.Bucket, up.Key, up.UploadID); err != nil || len(parts) != 1 {
		t.Errorf("lost original part: %v %v", parts, err)
	}
}

func TestMultipartFailedMetadataKeepsOldObject(t *testing.T) {
	root, _ := withTempRoots(t)
	up := testUpload(t)
	dst := filepath.Join(root, up.Bucket, up.Key)
	if err := os.MkdirAll(dst+".meta", 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, []byte("old"), 0644); err != nil {
		t.Fatal(err)
	}
	p, err := UploadPart(up.Bucket, up.Key, up.UploadID, 1, strings.NewReader("new"))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := CompleteMultipartUpload(up.Bucket, up.Key, up.UploadID, []UploadedPart{*p}); err == nil {
		t.Fatal("accepted invalid metadata destination")
	}
	if data, err := os.ReadFile(dst); err != nil || string(data) != "old" {
		t.Errorf("old object lost: %s, %v", data, err)
	}
	if parts, err := ListParts(up.Bucket, up.Key, up.UploadID); err != nil || len(parts) != 1 {
		t.Errorf("lost original part: %v %v", parts, err)
	}
}

func TestMultipartExpiry(t *testing.T) {
	_, root := withTempRoots(t)
	stale := testUpload(t)
	fresh := testUpload(t)
	cutoff := time.Now().Add(-time.Hour)
	old := cutoff.Add(-time.Hour)
	stalePath := filepath.Join(root, stale.Bucket, stale.UploadID)
	if err := os.Chtimes(stalePath, old, old); err != nil {
		t.Fatal(err)
	}
	unknown := filepath.Join(root, stale.Bucket, uuid.NewString())
	if err := os.Mkdir(unknown, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(unknown, old, old); err != nil {
		t.Fatal(err)
	}
	checkSweep(t, stale.UploadID, cutoff)
	if _, err := os.Stat(stalePath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stale upload remains: %v", err)
	}
	if _, err := os.Stat(unknown); err != nil {
		t.Errorf("unknown directory lost: %v", err)
	}
	if _, err := GetMultipartUpload(fresh.Bucket, fresh.Key, fresh.UploadID); err != nil {
		t.Error(err)
	}
}

func checkSweep(t *testing.T, id string, cutoff time.Time) {
	t.Helper()
	lock := uploadLock(id)
	lock.RLock()
	n, err := ExpireMultipartUploads(cutoff)
	lock.RUnlock()
	if n != 0 || err != nil {
		t.Fatalf("in-flight upload expired: %d %v", n, err)
	}
	if n, err := ExpireMultipartUploads(cutoff); n != 1 || err != nil {
		t.Fatalf("removed: %d, %v", n, err)
	}
}

func TestMultipartInvalidPartRetainsSession(t *testing.T) {
	_, root := withTempRoots(t)
	up := testUpload(t)
	part, err := UploadPart(up.Bucket, up.Key, up.UploadID, 1, strings.NewReader("part"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		parts []UploadedPart
		want  error
	}{
		{nil, ErrInvalidPart},
		{[]UploadedPart{{PartNumber: 0}}, ErrInvalidPart},
		{[]UploadedPart{*part, *part}, ErrInvalidPartOrder},
		{[]UploadedPart{{PartNumber: 1, ETag: "other"}}, ErrInvalidPart},
	} {
		if _, _, err := CompleteMultipartUpload(up.Bucket, up.Key, up.UploadID, tc.parts); !errors.Is(err, tc.want) {
			t.Fatalf("got %v want %v", err, tc.want)
		}
	}
	entries, err := os.ReadDir(filepath.Join(root, up.Bucket, up.UploadID))
	if err != nil || len(entries) != 2 {
		t.Fatalf("unexpected session files %v: %v", entries, err)
	}
}

func TestMultipartExpiryErrors(t *testing.T) {
	_, root := withTempRoots(t)
	up := testUpload(t)
	dir := filepath.Join(root, up.Bucket, up.UploadID)
	if err := os.Remove(manifestPath(dir)); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(manifestPath(dir), 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := ExpireMultipartUploads(time.Now().Add(time.Hour)); err == nil {
		t.Fatal("manifest I/O error ignored")
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	if n, err := ExpireMultipartUploads(time.Now()); n != 0 || err != nil {
		t.Fatalf("missing root: %d %v", n, err)
	}
	if err := os.WriteFile(root, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ExpireMultipartUploads(time.Now()); err == nil {
		t.Fatal("invalid upload root ignored")
	}
}

func TestMultipartExpiryRetainsForeignSession(t *testing.T) {
	_, root := withTempRoots(t)
	up := testUpload(t)
	dir := filepath.Join(root, up.Bucket, up.UploadID)
	if err := os.WriteFile(manifestPath(dir), []byte(`{"bucket":"another"}`), 0644); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"INVALID", "audit/bogus-id"} {
		if err := os.MkdirAll(filepath.Join(root, path), 0755); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := ExpireMultipartUploads(time.Now().Add(time.Hour)); n != 0 || err != nil {
		t.Fatalf("foreign uploads: %d %v", n, err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatal(err)
	}
}

func TestMultipartSerializesPublication(t *testing.T) {
	root, _ := withTempRoots(t)
	old := SyncWritesEnabled()
	SetSyncWrites(false)
	t.Cleanup(func() { SetSyncWrites(old) })
	up := testUpload(t)
	part, err := UploadPart(up.Bucket, up.Key, up.UploadID, 1, strings.NewReader("final"))
	if err != nil {
		t.Fatal(err)
	}
	unlock := LockObjectPath(filepath.Join(root, up.Bucket, up.Key))
	done := make(chan error, 1)
	go func() {
		_, _, err := CompleteMultipartUpload(up.Bucket, up.Key, up.UploadID, []UploadedPart{*part})
		done <- err
	}()
	select {
	case err := <-done:
		unlock()
		t.Fatalf("multipart bypassed object lock: %v", err)
	case <-time.After(100 * time.Millisecond):
		unlock()
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("completion deadlock")
	}
}

func TestMultipartPartPublishFailure(t *testing.T) {
	_, root := withTempRoots(t)
	up := testUpload(t)
	dir := filepath.Join(root, up.Bucket, up.UploadID)
	if err := os.Mkdir(partPath(dir, 1), 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := UploadPart(up.Bucket, up.Key, up.UploadID, 1, strings.NewReader("blocked")); err == nil {
		t.Fatal("part rename reported success")
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 2 {
		t.Fatalf("leaked temporary file %v: %v", entries, err)
	}
}

func TestMultipartFilesystemFailures(t *testing.T) {
	_, root := withTempRoots(t)
	if _, err := CreateMultipartUpload("", "report", nil); err == nil {
		t.Fatal("accepted empty bucket")
	}
	if err := os.WriteFile(filepath.Join(root, "audit"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := CreateMultipartUpload("audit", "report", nil); err == nil {
		t.Fatal("accepted file as bucket")
	}
	if err := writeManifest(filepath.Join(root, "missing"), &MultipartUpload{}); err == nil {
		t.Fatal("missing session directory ignored")
	}
	if gone, err := expireUpload("missing", uuid.NewString(), time.Now()); err != nil || gone {
		t.Fatalf("missing upload %t %v", gone, err)
	}
	if gone, err := expireUpload("audit", uuid.NewString(), time.Now()); err == nil || gone {
		t.Fatalf("file as upload parent %t %v", gone, err)
	}
	if err := removeUpload(filepath.Join(root, "audit", "other")); err == nil {
		t.Fatal("invalid removal succeeded")
	}
}

func TestMultipartMalformedManifest(t *testing.T) {
	_, root := withTempRoots(t)
	up := testUpload(t)
	dir := filepath.Join(root, up.Bucket, up.UploadID)
	if err := os.WriteFile(manifestPath(dir), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := GetMultipartUpload(up.Bucket, up.Key, up.UploadID); err == nil {
		t.Fatal("corrupt manifest accepted")
	}
	if err := os.Remove(manifestPath(dir)); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(manifestPath(dir), 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := GetMultipartUpload(up.Bucket, up.Key, up.UploadID); err == nil {
		t.Fatal("directory read error ignored")
	}
	if err := writeManifest(dir, up); err == nil {
		t.Fatal("rename over directory succeeded")
	}
}

func TestPendingCountIgnoresForeignEntries(t *testing.T) {
	_, root := withTempRoots(t)
	up := testUpload(t)
	for _, name := range []string{"unknown.session", up.Bucket + "/invalid", up.Bucket + "/" + uuid.NewString()} {
		if err := os.MkdirAll(filepath.Join(root, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	count, err := CountPendingUploads()
	if err != nil || count != 1 {
		t.Fatalf("pending=%d, err=%v", count, err)
	}
}
