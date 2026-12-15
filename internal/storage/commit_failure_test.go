package storage

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCommitDeepPrefix(t *testing.T) {
	root, _ := withTempRoots(t)
	dst := filepath.Join(root, "b", strings.Repeat("x/", 160), "key")
	if err := os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
		t.Fatal(err)
	}
	stage := filepath.Join(root, "staged")
	putFixture(t, stage, "new")
	defer LockObjectPath(dst)()
	if err := CommitObject(stage, dst, []byte("{}"), true); err != nil {
		t.Fatal(err)
	}
}

func TestCommitPublicationFailsClosed(t *testing.T) {
	root, _ := withTempRoots(t)
	old := RecoveryRequired()
	t.Cleanup(func() { recoveryRequired.Store(old) })
	stage := filepath.Join(root, "staged")
	dst := filepath.Join(root, "b", "key")
	putFixture(t, stage, "new")
	// Without fsync the absent parent is first encountered after the decision.
	defer LockObjectPath(dst)()
	if err := CommitObject(stage, dst, []byte("{}"), false); !errors.Is(err, os.ErrNotExist) || !RecoveryRequired() {
		t.Fatalf("publish error %v, recovery expected", err)
	}
	if err := os.Mkdir(filepath.Dir(dst), 0700); err != nil {
		t.Fatal(err)
	}
	putFixture(t, stage, "later")
	if err := CommitObject(stage, dst, []byte("{}"), true); err == nil {
		t.Fatal("accepted a newer generation")
	}
	if err := WriteSidecar(dst+".meta", []byte("{}")); err == nil {
		t.Fatal("accepted a newer sidecar")
	}
	if err := RecoverObjects(); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(dst); err != nil || string(data) != "new" {
		t.Fatalf("unrecovered object: %s %v", data, err)
	}
	checkEmptyJournal(t, root)
}

func checkEmptyJournal(t *testing.T, root string) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(root, JournalDir))
	if err != nil || len(entries) != 0 {
		t.Fatalf("journal entries %v: %v", entries, err)
	}
}

func TestCommitInvalidTargets(t *testing.T) {
	root, _ := withTempRoots(t)
	stage := filepath.Join(root, "input")
	putFixture(t, stage, "new")
	for _, dst := range []string{"relative", root, filepath.Join(root, "..", "other"), filepath.Join(root, "INVALID", "obj"), filepath.Join(root, "b", "obj.meta")} {
		if err := CommitObject(stage, dst, nil, true); err == nil {
			t.Fatalf("accepted %q", dst)
		}
	}
	for _, target := range []string{"bucket//key", "bucket/../key", "bucket/.acl.json"} {
		if _, err := objectTarget(target); !errors.Is(err, ErrInvalidObjectKey) {
			t.Fatalf("target %q: %v", target, err)
		}
	}
	if _, err := os.Stat(stage); err != nil {
		t.Fatal(err)
	}
}

func TestCommitUnavailableJournal(t *testing.T) {
	root, _ := withTempRoots(t)
	dst := filepath.Join(root, "b", "key")
	putFixture(t, filepath.Join(root, JournalDir), "occupied")
	if err := CommitObject("missing", dst, nil, false); err == nil {
		t.Fatal("accepted blocked journal")
	}
	if err := WriteSidecar(dst+".meta", nil); err == nil {
		t.Fatal("sidecar bypassed blocked journal")
	}
	if err := RecoverObjects(); err == nil {
		t.Fatal("ignored unavailable journal")
	}
}

func TestCommitSetupFailureCleanup(t *testing.T) {
	root, _ := withTempRoots(t)
	stage := filepath.Join(root, "input")
	dst := filepath.Join(root, "b", "key")
	putFixture(t, stage, "new")
	putFixture(t, filepath.Dir(dst), "file")
	if err := CommitObject(stage, dst, nil, true); err == nil {
		t.Fatal("non-directory parent accepted")
	}
	checkEmptyJournal(t, root)
	if err := os.Remove(filepath.Dir(dst)); err != nil {
		t.Fatal(err)
	}
	if err := CommitObject("missing", dst, nil, true); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing stage: %v", err)
	}
	checkEmptyJournal(t, root)
	if err := CommitObject(stage, dst, nil, true); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing parent: %v", err)
	}
	if RecoveryRequired() {
		t.Fatal("pre-decision failure poisoned future writes")
	}
	checkEmptyJournal(t, root)
}

func TestCommitSidecarFailureCleanup(t *testing.T) {
	root, _ := withTempRoots(t)
	path := filepath.Join(root, "sidecar")
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if err := WriteSidecar(path, []byte("data")); err == nil {
		t.Fatal("replaced directory")
	}
	checkEmptyJournal(t, root)
	old := volume.minBytes
	t.Cleanup(func() { volume.minBytes = old })
	volume.minBytes = ^uint64(0)
	if err := WriteSidecar(path, []byte("data")); !IsCapacityError(err) {
		t.Fatalf("write without free space: %v", err)
	}
	checkEmptyJournal(t, root)
	if err := CommitObject("missing", filepath.Join(root, "b", "key"), nil, true); !IsCapacityError(err) {
		t.Fatalf("journal write without free space: %v", err)
	}
	checkEmptyJournal(t, root)
}

func TestCommitRefusesExistingRecord(t *testing.T) {
	root, _ := withTempRoots(t)
	dst := filepath.Join(root, "b", "key")
	for _, name := range []string{"target", "metadata"} {
		dir := t.TempDir()
		putFixture(t, filepath.Join(dir, name), "occupied")
		if err := prepare(dir, "missing", dst, "b/key", nil, false); !errors.Is(err, os.ErrExist) {
			t.Fatalf("%s overwritten: %v", name, err)
		}
	}
	if err := syncPrepared(root, root); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing data: %v", err)
	}
}

func TestCommitRejectsMalformedReplay(t *testing.T) {
	root, _ := withTempRoots(t)
	journal := filepath.Join(root, JournalDir)
	ready := filepath.Join(journal, "ready-test")
	if err := os.MkdirAll(ready, 0700); err != nil {
		t.Fatal(err)
	}
	if err := RecoverObjects(); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing target: %v", err)
	}
	putFixture(t, filepath.Join(ready, "target"), "b/../other")
	if err := RecoverObjects(); !errors.Is(err, ErrInvalidObjectKey) {
		t.Fatalf("invalid target: %v", err)
	}
	putFixture(t, filepath.Join(ready, "target"), "b/key")
	if err := RecoverObjects(); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing data: %v", err)
	}
	link := filepath.Join(ready, "data.link")
	if err := os.Mkdir(link, 0700); err != nil {
		t.Fatal(err)
	}
	putFixture(t, filepath.Join(link, "sentinel"), "keep")
	if err := RecoverObjects(); err == nil {
		t.Fatal("ignored occupied scratch path")
	}
	if _, err := os.Stat(filepath.Join(link, "sentinel")); err != nil {
		t.Fatal(err)
	}
}

func TestCommitReplayJournalEntries(t *testing.T) {
	root, _ := withTempRoots(t)
	f, err := StageFile()
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	journal := filepath.Join(root, JournalDir)
	if err := replayEntries(f, journal); err == nil {
		t.Fatal("accepted closed journal")
	}
	if err := os.Mkdir(filepath.Join(journal, "done-test"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := RecoverObjects(); err != nil {
		t.Fatal(err)
	}
	checkEmptyJournal(t, root)
	unknown := filepath.Join(journal, "unrecognized")
	putFixture(t, unknown, "original")
	if err := RecoverObjects(); err == nil {
		t.Fatal("ignored unknown journal entry")
	}
	if _, err := os.Stat(unknown); err != nil {
		t.Fatal(err)
	}
}

func TestCommitReplayRetirementFailure(t *testing.T) {
	root, _ := withTempRoots(t)
	ready := filepath.Join(root, JournalDir, "ready-test")
	if err := publish(ready, true); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing journal: %v", err)
	}
	if err := os.MkdirAll(ready, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "b"), 0700); err != nil {
		t.Fatal(err)
	}
	putFixture(t, filepath.Join(ready, "target"), "b/key")
	putFixture(t, filepath.Join(ready, "data"), "new")
	putFixture(t, filepath.Join(ready, "metadata"), "{}")
	occupied := filepath.Join(root, JournalDir, "done-test")
	putFixture(t, occupied, "occupied")
	if err := publish(ready, true); err == nil {
		t.Fatal("unexpected retirement success")
	}
	if err := os.Remove(occupied); err != nil {
		t.Fatal(err)
	}
	if err := RecoverObjects(); err != nil {
		t.Fatal(err)
	}
	checkEmptyJournal(t, root)
}

func TestCommitSidecarWithoutSync(t *testing.T) {
	root, _ := withTempRoots(t)
	old := SyncWritesEnabled()
	SetSyncWrites(false)
	t.Cleanup(func() { SetSyncWrites(old) })
	path := filepath.Join(root, "serialized.meta")
	if err := WriteSidecar(path, []byte("new")); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "new" {
		t.Fatalf("sidecar: %q %v", data, err)
	}
	checkEmptyJournal(t, root)
}
