package storage

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func putFixture(t *testing.T, path, value string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(value), 0600); err != nil {
		t.Fatal(err)
	}
}
func TestReplayInterruptedPublication(t *testing.T) {
	for _, point := range []string{"staging", "ready", "after-data", "after-meta"} {
		t.Run(point, func(t *testing.T) {
			path, want, acl := interruptedGeneration(t, point)
			for i := 0; i < 2; i++ {
				if err := RecoverObjects(); err != nil {
					t.Fatal(err)
				}
				got, err := os.ReadFile(path)
				if err != nil || string(got) != want {
					t.Fatalf("data %q err %v", got, err)
				}
				if a, err := EffectiveObjectACL("b", path); err != nil || a != acl {
					t.Fatalf("ACL %q err %v", a, err)
				}
			}
		})
	}
}

func TestReplayIncompletePairLeavesOldBytes(t *testing.T) {
	root, _ := withTempRoots(t)
	dst := filepath.Join(root, "b", "key")
	if err := os.Mkdir(filepath.Dir(dst), 0700); err != nil {
		t.Fatal(err)
	}
	putFixture(t, dst, "original")
	dir := filepath.Join(root, JournalDir, "ready-invalid")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	putFixture(t, filepath.Join(dir, "target"), "b/key")
	putFixture(t, filepath.Join(dir, "data"), "never publish")
	if err := RecoverObjects(); err == nil {
		t.Fatal("accepted missing journal metadata")
	}
	if data, err := os.ReadFile(dst); err != nil || string(data) != "original" {
		t.Fatalf("corrupt journal overwrote original: %s %v", data, err)
	}
}

func TestCommitKeepsMissingBucketDeleted(t *testing.T) {
	root, _ := withTempRoots(t)
	path := filepath.Join(root, "deleted", "nested", "key")
	stage := filepath.Join(root, "input")
	putFixture(t, stage, "body")
	if err := CommitObject(stage, path, []byte("{}"), true); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing bucket: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "deleted")); !os.IsNotExist(err) {
		t.Fatalf("deleted bucket recreated: %v", err)
	}
}

func interruptedGeneration(t *testing.T, point string) (string, string, string) {
	t.Helper()
	root, _ := withTempRoots(t)
	path := filepath.Join(root, "b", "nested", "key")
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	putFixture(t, path, "old")
	putFixture(t, path+".meta", `{"acl":"public-read"}`)
	const meta = `{"acl":"private"}`
	stage := filepath.Join(root, ".transactions", "stage-123")
	if err := os.MkdirAll(stage, 0700); err != nil {
		t.Fatal(err)
	}
	putFixture(t, filepath.Join(stage, "target"), "b/nested/key")
	putFixture(t, filepath.Join(stage, "data"), "new")
	putFixture(t, filepath.Join(stage, "metadata"), meta)
	ready := filepath.Join(root, ".transactions", "ready-123")
	want, acl := "old", "public-read"
	if point != "staging" {
		if err := os.Rename(stage, ready); err != nil {
			t.Fatal(err)
		}
		want, acl = "new", "private"
	}
	if point == "after-data" || point == "after-meta" {
		putFixture(t, path, "new")
	}
	if point == "after-meta" {
		putFixture(t, path+".meta", meta)
	}
	return path, want, acl
}
