package storage

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/goccy/go-json"
	"github.com/google/uuid"
)

// ExpireMultipartUploads removes idle sessions only. Renaming a part updates
// the session directory's mtime, so long-running uploads survive the sweep.
func ExpireMultipartUploads(before time.Time) (int, error) {
	removed := 0
	err := visitDirectories(UploadsRoot, func(bucket string) error {
		if ValidateBucketName(bucket) != nil {
			return nil
		}
		return visitDirectories(filepath.Join(UploadsRoot, bucket), func(id string) error {
			expired, err := expireUpload(bucket, id, before)
			if expired {
				removed++
			}
			return err
		})
	})
	return removed, err
}

// Read one batch at a time even for volumes created before session limits.
func visitDirectories(root string, visit func(string) error) (err error) {
	f, err := os.Open(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	for range 8192 {
		entries, readErr := f.ReadDir(128)
		for _, entry := range entries {
			if entry.IsDir() {
				if err := visit(entry.Name()); err != nil {
					return err
				}
			}
		}
		if errors.Is(readErr, io.EOF) {
			return nil
		}
		if readErr != nil {
			return readErr
		}
	}
	return errors.New("multipart sweep exceeded one million entries per directory")
}

func expireUpload(bucket, id string, before time.Time) (bool, error) {
	if uuid.Validate(id) != nil {
		return false, nil
	}
	lock := uploadLock(id)
	if !lock.TryLock() {
		return false, nil
	}
	defer lock.Unlock()
	dir := filepath.Join(UploadsRoot, bucket, id)
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.IsDir() || !info.ModTime().Before(before) {
		return false, nil
	}
	valid, err := matchesSession(dir, bucket, id)
	if !valid || err != nil {
		return false, err
	}
	err = removeUpload(dir)
	return err == nil, err
}

// A UUID alone is insufficient evidence that a directory belongs to us.
func matchesSession(dir, bucket, id string) (bool, error) {
	data, err := os.ReadFile(manifestPath(dir))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var up MultipartUpload
	return json.Unmarshal(data, &up) == nil && up.UploadID == id && up.Bucket == bucket && up.Key != "", nil
}

// CountPendingUploads seeds the gauge before any requests can race the walk.
func CountPendingUploads() (int, error) {
	count := 0
	err := visitDirectories(UploadsRoot, func(bucket string) error {
		if ValidateBucketName(bucket) != nil {
			return nil
		}
		return visitDirectories(filepath.Join(UploadsRoot, bucket), func(id string) error {
			if uuid.Validate(id) != nil {
				return nil
			}
			valid, err := matchesSession(filepath.Join(UploadsRoot, bucket, id), bucket, id)
			if valid {
				count++
			}
			return err
		})
	})
	return count, err
}
