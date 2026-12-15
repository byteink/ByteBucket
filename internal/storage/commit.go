package storage

import (
	"errors"
	"fmt"
	"hash/fnv"
	"hash/maphash"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
)

var (
	syncWrites       atomic.Bool
	recoveryRequired atomic.Bool
	objectLocks      [256]sync.Mutex
	treeLocks        [256]sync.Mutex
	treeSeed         = maphash.MakeSeed()
)

func init() { SetSyncWrites(true) }

func SetSyncWrites(value bool) { syncWrites.Store(value) }

func SyncWritesEnabled() bool { return syncWrites.Load() }

func RecoveryRequired() bool { return recoveryRequired.Load() }

// LockBucketTree coordinates publication with prefix pruning and whole-bucket
// removal. Always take the object stripe first. Never hold this while streaming.
func LockBucketTree(bucket string) func() {
	m := &treeLocks[maphash.String(treeSeed, bucket)%uint64(len(treeLocks))]
	m.Lock()
	return m.Unlock
}

func EnsureParent(bucket, path string) error {
	defer LockBucketTree(bucket)()
	return os.MkdirAll(filepath.Dir(path), 0755)
}

func ObjectStripe(path string) *sync.Mutex {
	h := fnv.New32a()
	_, _ = h.Write([]byte(path))
	return &objectLocks[h.Sum32()%uint32(len(objectLocks))]
}

func LockObjectPath(path string) func() {
	m := ObjectStripe(path)
	m.Lock()
	return m.Unlock
}

func SyncDir(dir string) error { return syncPath(dir) }

func syncPath(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

const JournalDir = ".transactions"

func StageFile() (*os.File, error) {
	dir := filepath.Join(ObjectsRoot, JournalDir)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	return os.CreateTemp(dir, "body-")
}

func WriteSidecar(path string, data []byte) (err error) {
	if RecoveryRequired() {
		return errors.New("recovery required")
	}
	f, err := StageFile()
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, removeTemp(f.Name())) }()
	durable := SyncWritesEnabled()
	if err = writeStagedFile(f, data, durable); err != nil {
		return err
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	if durable {
		return SyncDir(filepath.Dir(path))
	}
	return nil
}

func writeStagedFile(f *os.File, data []byte, durable bool) error {
	_, err := BudgetWriter(f).Write(data)
	if err == nil && durable {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}

func removeTemp(path string) error {
	err := os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// The caller holds the destination stripe. A ready directory is a redo
// record. It retains both inodes until the destination directory is synced.
func CommitObject(staged, dst string, metadata []byte, durable bool) (err error) {
	if RecoveryRequired() {
		return errors.New("recovery required")
	}
	rel, err := filepath.Rel(ObjectsRoot, dst)
	if err != nil {
		return err
	}
	if _, err = objectTarget(rel); err != nil {
		return err
	}
	bucket, _, _ := strings.Cut(rel, "/")
	defer LockBucketTree(bucket)()
	if err = restorePrefix(bucket, dst); err != nil {
		return err
	}
	return commitGeneration(staged, dst, rel, metadata, durable)
}

func commitGeneration(staged, dst, rel string, metadata []byte, durable bool) (err error) {
	root := filepath.Join(ObjectsRoot, JournalDir)
	if err = os.MkdirAll(root, 0700); err != nil {
		return err
	}
	dir, err := os.MkdirTemp(root, "stage-")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()
	if err = prepare(dir, staged, dst, rel, metadata, durable); err != nil {
		return err
	}
	ready := filepath.Join(root, "ready-"+strings.TrimPrefix(filepath.Base(dir), "stage-"))
	if err = os.Rename(dir, ready); err != nil {
		return err
	}
	if err = publish(ready, durable); err != nil {
		// An I/O error after the decision must never expose a mixed generation
		// or allow a newer PUT to be undone by replay on restart.
		recoveryRequired.Store(true)
	}
	return err
}

// A sibling DELETE can prune an empty prefix while the body is in flight.
func restorePrefix(bucket, dst string) error {
	root := filepath.Join(ObjectsRoot, bucket)
	parent := filepath.Dir(dst)
	if parent == root {
		return nil
	}
	if _, err := os.Stat(root); err != nil {
		return err
	}
	return os.MkdirAll(parent, 0755)
}

func objectTarget(rel string) (string, error) {
	bucket, key, ok := strings.Cut(rel, "/")
	if !ok || ValidateBucketName(bucket) != nil {
		return "", ErrInvalidBucketName
	}
	clean, err := ValidateObjectKey(key)
	if err != nil || clean != key {
		return "", ErrInvalidObjectKey
	}
	return SafeJoin(ObjectsRoot, bucket, key)
}

func prepare(dir, staged, dst, rel string, metadata []byte, durable bool) error {
	for _, path := range []string{dst, dst + ".meta"} {
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("cannot replace non-file %s", path)
		}
	}
	if err := writeRecord(dir, "target", []byte(rel), durable); err != nil {
		return err
	}
	if err := writeRecord(dir, "metadata", metadata, durable); err != nil {
		return err
	}
	if err := os.Rename(staged, filepath.Join(dir, "data")); err != nil {
		return err
	}
	if durable {
		return syncPrepared(dir, filepath.Dir(dst))
	}
	return nil
}

func writeRecord(dir, name string, data []byte, durable bool) error {
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	return writeStagedFile(f, data, durable)
}

func syncPrepared(dir, parent string) error {
	if err := syncPath(filepath.Join(dir, "data")); err != nil {
		return err
	}
	if err := SyncDir(dir); err != nil {
		return err
	}
	// Include newly created prefix directories and the journal root entry.
	for range len(parent) + 1 {
		if err := SyncDir(parent); err != nil {
			return err
		}
		if filepath.Clean(parent) == filepath.Clean(ObjectsRoot) {
			return SyncDir(filepath.Dir(parent))
		}
		parent = filepath.Dir(parent)
	}
	return ErrPathEscape
}

func publish(dir string, durable bool) error {
	root := filepath.Dir(dir)
	if durable {
		if err := SyncDir(root); err != nil {
			return err
		}
	}
	raw, err := os.ReadFile(filepath.Join(dir, "target"))
	if err != nil {
		return err
	}
	dst, err := objectTarget(string(raw))
	if err != nil {
		return err
	}
	if err = installGeneration(dir, dst); err != nil {
		return err
	}
	if durable {
		if err = SyncDir(filepath.Dir(dst)); err != nil {
			return err
		}
	}
	return retire(dir, root, durable)
}

func retire(dir, root string, durable bool) error {
	retired := filepath.Join(root, "done-"+strings.TrimPrefix(filepath.Base(dir), "ready-"))
	if err := os.Rename(dir, retired); err != nil {
		return err
	}
	if durable {
		if err := SyncDir(root); err != nil {
			return err
		}
	}
	return os.RemoveAll(retired)
}

func installGeneration(dir, dst string) error {
	parts := []struct{ name, path string }{{"data", dst}, {"metadata", dst + ".meta"}}
	for _, part := range parts {
		info, err := os.Lstat(filepath.Join(dir, part.name))
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return errors.New("invalid journal file")
		}

		// Keep the journal source intact across both renames, including replay
		// of a record whose first rename already reached stable storage.
		link := filepath.Join(dir, part.name+".link")
		if err := removeTemp(link); err != nil {
			return err
		}
		if err := os.Link(filepath.Join(dir, part.name), link); err != nil {
			return err
		}
	}
	for _, part := range parts {
		if err := os.Rename(filepath.Join(dir, part.name+".link"), part.path); err != nil {
			return err
		}
	}
	return nil
}

// RecoverObjects runs with exclusive access to the volume before listeners start.
func RecoverObjects() error {
	root := filepath.Join(ObjectsRoot, JournalDir)
	if err := os.MkdirAll(root, 0700); err != nil {
		return err
	}
	f, err := os.Open(root)
	if err != nil {
		return err
	}
	err = replayEntries(f, root)
	return errors.Join(err, f.Close())
}

func replayEntries(f *os.File, root string) error {
	for batch := 0; batch < 16384; batch++ {
		entries, err := f.ReadDir(128)
		if errors.Is(err, io.EOF) {
			return SyncDir(root)
		}
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if err := replayEntry(root, entry); err != nil {
				return err
			}
		}
	}
	return errors.New("too many unfinished writes")
}

func replayEntry(root string, entry os.DirEntry) error {
	name := entry.Name()
	path := filepath.Join(root, name)
	switch {
	case entry.IsDir() && strings.HasPrefix(name, "ready-"):
		return publish(path, true)
	case entry.IsDir() && (strings.HasPrefix(name, "stage-") || strings.HasPrefix(name, "done-")):
		return os.RemoveAll(path)
	case entry.Type().IsRegular() && strings.HasPrefix(name, "body-"):
		return os.Remove(path)
	default:
		return fmt.Errorf("unexpected transaction entry %q", name)
	}
}
