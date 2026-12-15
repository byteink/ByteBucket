package storage

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSidecarPreservesDistinctObjects(t *testing.T) {
	root, _ := withTempRoots(t)
	dir := filepath.Join(root, "bkt")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	obj := filepath.Join(dir, "key")
	if err := os.WriteFile(obj, []byte("key"), 0600); err != nil {
		t.Fatal(err)
	}
	for name, update := range map[string]func() error{
		"key.meta.tmp":      func() error { return SetObjectACL(obj, ACLPrivate) },
		"key.tags.json.tmp": func() error { return SetObjectTags(obj, nil) },
		".acl.json.tmp":     func() error { return PutBucketACL("bkt", &BucketACL{Canned: ACLPrivate}) },
		".cors.json.tmp": func() error {
			return PutBucketCORS("bkt", &BucketCORSConfig{CORSRules: []BucketCORSRule{{AllowedMethods: []string{"GET"}, AllowedOrigins: []string{"*"}}}})
		},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(dir, name)
			if err := os.WriteFile(path, []byte("original"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := update(); err != nil {
				t.Fatal(err)
			}
			if data, err := os.ReadFile(path); err != nil || string(data) != "original" {
				t.Fatalf("distinct object lost: %s %v", data, err)
			}
		})
	}
}
