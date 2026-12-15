package storage

import (
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/maphash"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/goccy/go-json"
	"github.com/google/uuid"
)

// Multipart sentinels map 1:1 onto the S3 error codes the handler layer emits.
// Keeping them as exported sentinels (not stringly-typed) lets callers use
// errors.Is for dispatch without reparsing messages.
var (
	ErrNoSuchUpload     = errors.New("no such upload")
	ErrInvalidPart      = errors.New("invalid part")
	ErrInvalidPartOrder = errors.New("invalid part order")
	ErrInvalidPartRange = errors.New("part number out of range")
	ErrTooManyUploads   = errors.New("too many pending uploads")
	ErrTooManyParts     = errors.New("too many parts")
)

// S3 multipart spec: part numbers are 1..10000 inclusive. Enforced here so
// higher layers cannot accidentally create unreachable parts on disk.
const (
	MinPartNumber = 1
	MaxPartNumber = 10000
)

// UploadsRoot is the directory under which in-progress multipart uploads live.
// Separate from ObjectsRoot so a bucket-level ReadDir never sees upload staging
// as phantom objects. Overridable for tests.
var UploadsRoot = "/data/uploads"

// MultipartUpload is the in-memory view of an in-progress upload. It mirrors
// the manifest.json shape on disk; see writeManifest.
type MultipartUpload struct {
	UploadID  string            `json:"uploadId"`
	Bucket    string            `json:"bucket"`
	Key       string            `json:"key"`
	Initiated time.Time         `json:"initiated"`
	Metadata  map[string]string `json:"metadata,omitempty"`
}

// UploadedPart is the in-memory view of a single uploaded part. ETag is stored
// wire-quoted (same shape as single-PUT ETags) so callers that echo it back
// in XML do not need to quote at the edge.
type UploadedPart struct {
	PartNumber   int       `json:"partNumber"`
	ETag         string    `json:"etag"`
	Size         int64     `json:"size"`
	LastModified time.Time `json:"lastModified"`
}

// uploadDir returns the on-disk root for a given upload. Layout:
//
//	<UploadsRoot>/<bucket>/<uploadID>/manifest.json
//	<UploadsRoot>/<bucket>/<uploadID>/<partNumber>       (raw bytes)
//
// Keyed by uploadID (a UUID) rather than key because S3 permits multiple
// concurrent uploads against the same key and we must not collide them.
// The uploadId query parameter is client-supplied and not run through
// ValidateNames, so containment here is the only thing keeping it inside
// UploadsRoot.
func uploadDir(bucket, uploadID string) (string, error) {
	return SafeJoin(UploadsRoot, bucket, uploadID)
}

func manifestPath(dir string) string {
	return filepath.Join(dir, "manifest.json")
}

func partPath(dir string, partNumber int) string {
	return filepath.Join(dir, fmt.Sprintf("%05d", partNumber))
}

// Parallel part writers can stream into private files under a shared lock.
// Listing, completion, expiry and abort need a stable set of published parts.
var uploadSeed = maphash.MakeSeed()
var uploadLocks [256]sync.RWMutex

func uploadLock(id string) *sync.RWMutex {
	return &uploadLocks[maphash.String(uploadSeed, id)%uint64(len(uploadLocks))]
}

const maxUploadsPerBucket = 1024

var createUploadMu sync.Mutex

func reserveUpload(dir string) error {
	createUploadMu.Lock()
	defer createUploadMu.Unlock()
	parent := filepath.Dir(dir)
	if err := os.MkdirAll(parent, 0755); err != nil {
		return err
	}
	f, err := os.Open(parent)
	if err != nil {
		return err
	}
	entries, readErr := f.Readdirnames(maxUploadsPerBucket)
	if errors.Is(readErr, io.EOF) {
		readErr = nil
	}
	if err := errors.Join(readErr, f.Close()); err != nil {
		return err
	}
	if len(entries) >= maxUploadsPerBucket {
		return ErrTooManyUploads
	}
	return os.Mkdir(dir, 0755)
}

// CreateMultipartUpload allocates a new upload ID and persists the manifest.
// The returned MultipartUpload is also the shape callers should echo back in
// their wire response body (see handlers/multipart.go).
func CreateMultipartUpload(bucket, key string, metadata map[string]string) (*MultipartUpload, error) {
	if bucket == "" || key == "" {
		return nil, errors.New("bucket and key required")
	}
	up := &MultipartUpload{
		UploadID:  uuid.NewString(),
		Bucket:    bucket,
		Key:       key,
		Initiated: time.Now().UTC(),
		Metadata:  metadata,
	}
	dir, err := uploadDir(bucket, up.UploadID)
	if err != nil {
		return nil, err
	}
	lock := uploadLock(up.UploadID)
	lock.Lock()
	defer lock.Unlock()
	if err := reserveUpload(dir); err != nil {
		return nil, err
	}
	if err := writeManifest(dir, up); err != nil {
		return nil, errors.Join(err, os.RemoveAll(dir))
	}
	return up, nil
}

func writeManifest(dir string, up *MultipartUpload) error {
	data, err := json.MarshalIndent(up, "", "  ")
	if err != nil {
		return err
	}
	path := manifestPath(dir)
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0644)
	if err != nil {
		return err
	}
	durable := SyncWritesEnabled()
	if err := writeStagedFile(f, data, durable); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	if !durable {
		return nil
	}
	// Both the bucket and upload directories can be new.
	for _, parent := range []string{dir, filepath.Dir(dir), UploadsRoot} {
		if err := SyncDir(parent); err != nil {
			return err
		}
	}
	return nil
}

// GetMultipartUpload reads the manifest for a pending upload. Returns
// ErrNoSuchUpload when the upload dir is absent so handlers can map to a 404
// without parsing a stringly-typed error.
func GetMultipartUpload(bucket, key, uploadID string) (*MultipartUpload, error) {
	up, _, err := openUpload(bucket, key, uploadID)
	return up, err
}

// openUpload loads and checks an upload's manifest and returns its staging
// directory, so every operation on the upload resolves the path exactly once.
// An upload ID that cannot be contained is reported as ErrNoSuchUpload: from
// the client's side it names no upload, and S3 answers NoSuchUpload for it.
func openUpload(bucket, key, uploadID string) (*MultipartUpload, string, error) {
	dir, err := uploadDir(bucket, uploadID)
	if err != nil {
		return nil, "", ErrNoSuchUpload
	}
	data, err := os.ReadFile(manifestPath(dir))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, "", ErrNoSuchUpload
		}
		return nil, "", err
	}
	var up MultipartUpload
	if err := json.Unmarshal(data, &up); err != nil {
		return nil, "", err
	}
	// Defensive: manifest belongs to the caller's key. Mismatches should never
	// happen in prod (uploadID is unique) but catching it here prevents a
	// caller with one upload ID from completing against a different key.
	if up.Key != key || up.Bucket != bucket || up.UploadID != uploadID {
		return nil, "", ErrNoSuchUpload
	}
	return &up, dir, nil
}

// UploadPart streams the part body to disk under a temp name, hashes it for
// the per-part ETag, and atomically renames into place. Concurrent writers for
// the same part number use the "last writer wins" rule that S3 documents:
// os.Rename is atomic on POSIX, so a torn read is impossible.
func UploadPart(bucket, key, uploadID string, partNumber int, body io.Reader) (*UploadedPart, error) {
	if partNumber < MinPartNumber || partNumber > MaxPartNumber {
		return nil, ErrInvalidPartRange
	}
	lock := uploadLock(uploadID)
	lock.RLock()
	defer lock.RUnlock()
	// Validate the upload exists before spending disk writes on a dead ID.
	_, dir, err := openUpload(bucket, key, uploadID)
	if err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(dir, "part-*.tmp")
	if err != nil {
		return nil, err
	}
	defer removeStagedPart(f.Name())
	h := md5.New()
	durable := SyncWritesEnabled()
	written, copyErr := io.Copy(io.MultiWriter(BudgetWriter(f), h), body)
	if err := publishPart(f, partPath(dir, partNumber), durable, copyErr); err != nil {
		return nil, err
	}
	etag := "\"" + hex.EncodeToString(h.Sum(nil)) + "\""
	return &UploadedPart{
		PartNumber:   partNumber,
		ETag:         etag,
		Size:         written,
		LastModified: time.Now().UTC(),
	}, nil
}

func publishPart(f *os.File, dst string, durable bool, copyErr error) error {
	if copyErr == nil && durable {
		copyErr = f.Sync()
	}
	if err := errors.Join(copyErr, f.Close()); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), dst); err != nil {
		return err
	}
	if durable {
		return SyncDir(filepath.Dir(dst))
	}
	return nil
}

// ListParts snapshots published parts in ascending part-number order.
func ListParts(bucket, key, uploadID string) ([]UploadedPart, error) {
	lock := uploadLock(uploadID)
	lock.Lock()
	defer lock.Unlock()

	_, dir, err := openUpload(bucket, key, uploadID)
	if err != nil {
		return nil, err
	}
	return listParts(dir)
}

func listParts(dir string) ([]UploadedPart, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	parts := make([]UploadedPart, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		// Skip the manifest and any in-flight temp renames; part files are the
		// zero-padded numeric names written by UploadPart.
		if name == "manifest.json" || strings.HasSuffix(name, ".tmp") {
			continue
		}
		pn, err := strconv.Atoi(name)
		if err != nil {
			continue
		}
		info, err := e.Info()
		if err != nil {
			return nil, err
		}
		etag, err := partETag(dir, pn)
		if err != nil {
			return nil, err
		}
		parts = append(parts, UploadedPart{
			PartNumber:   pn,
			ETag:         etag,
			Size:         info.Size(),
			LastModified: info.ModTime().UTC(),
		})
	}
	sort.Slice(parts, func(i, j int) bool { return parts[i].PartNumber < parts[j].PartNumber })
	return parts, nil
}

// partETag rehashes a stored part. Cheap relative to the upload itself and
// avoids maintaining a parallel etag sidecar that could drift from the bytes.
func partETag(dir string, partNumber int) (string, error) {
	f, err := os.Open(partPath(dir, partNumber))
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := md5.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return "\"" + hex.EncodeToString(h.Sum(nil)) + "\"", nil
}

// CompleteMultipartUpload assembles the final object.
//
// S3 composite ETag contract (future reader WILL ask why):
//
//	finalETag = hex(md5(concat(md5_of_each_part))) + "-" + partCount
//
// It is NOT the MD5 of the final object's bytes. AWS SDKs validate this exact
// shape when a client supplies an expected ETag, so any drift here breaks
// SDK interop on large files.
//
// Ordering contract: expectedParts must be strictly ascending by PartNumber.
// S3 returns InvalidPartOrder otherwise; we mirror it.
func CompleteMultipartUpload(bucket, key, uploadID string, expectedParts []UploadedPart) (string, int64, error) {
	lock := uploadLock(uploadID)
	lock.Lock()
	defer lock.Unlock()

	up, dir, err := openUpload(bucket, key, uploadID)
	if err != nil {
		return "", 0, err
	}
	if err := checkParts(expectedParts); err != nil {
		return "", 0, err
	}
	finalPath, err := SafeJoin(ObjectsRoot, bucket, key)
	if err != nil {
		return "", 0, err
	}
	if err := EnsureParent(bucket, finalPath); err != nil {
		return "", 0, err
	}
	out, err := os.CreateTemp(dir, "complete-*.tmp")
	if err != nil {
		return "", 0, err
	}
	defer removeStagedPart(out.Name())
	etag, total, copyErr := assemble(BudgetWriter(out), dir, expectedParts)
	if err := errors.Join(copyErr, out.Close()); err != nil {
		return "", 0, err
	}
	raw, err := multipartMetadata(up, etag, total, len(expectedParts))
	if err != nil {
		return "", 0, err
	}
	unlock := LockObjectPath(finalPath)
	err = CommitObject(out.Name(), finalPath, raw, SyncWritesEnabled())
	unlock()
	if err != nil {
		return "", 0, err
	}
	// Best-effort staging cleanup. A failure here leaves orphan bytes in
	// UploadsRoot but does NOT fail the complete call: from the client's point
	// of view the object now exists; the staging dir becomes a janitorial
	// concern rather than a failure mode.
	if err := removeUpload(dir); err != nil {
		slog.Error("remove completed multipart upload", "error", err)
	}

	return etag, total, nil
}

func removeStagedPart(name string) {
	if err := removeTemp(name); err != nil {
		slog.Error("remove multipart staging file", "error", err)
	}
}

func checkParts(parts []UploadedPart) error {
	if len(parts) == 0 {
		return ErrInvalidPart
	}
	if len(parts) > MaxPartNumber {
		return ErrTooManyParts
	}
	for i, p := range parts {
		if p.PartNumber < MinPartNumber || p.PartNumber > MaxPartNumber {
			return ErrInvalidPart
		}
		if i > 0 && p.PartNumber <= parts[i-1].PartNumber {
			return ErrInvalidPartOrder
		}
	}
	return nil
}

func assemble(out io.Writer, dir string, parts []UploadedPart) (string, int64, error) {
	composite := md5.New()
	var total int64
	for _, want := range parts {
		n, digest, err := streamPart(out, dir, want.PartNumber)
		if err != nil {
			return "", 0, err
		}
		if hex.EncodeToString(digest) != normalizeETag(want.ETag) {
			return "", 0, ErrInvalidPart
		}
		composite.Write(digest)
		total += n
	}
	return fmt.Sprintf("\"%x-%d\"", composite.Sum(nil), len(parts)), total, nil
}

func multipartMetadata(up *MultipartUpload, etag string, total int64, count int) ([]byte, error) {
	sidecar := up.Metadata
	if sidecar == nil {
		sidecar = make(map[string]string)
	}
	sidecar["ETag"] = etag
	sidecar["Content-Length"] = strconv.FormatInt(total, 10)
	sidecar["x-amz-multipart-parts"] = strconv.Itoa(count)
	return json.Marshal(sidecar)
}

// streamPart copies a part's bytes onto out while also returning the raw MD5
// bytes of the part. Returning the raw 16-byte digest (not the hex-quoted
// ETag) is deliberate: the composite ETag formula concatenates the RAW bytes
// of each part's MD5, then hashes that blob.
func streamPart(out io.Writer, dir string, partNumber int) (int64, []byte, error) {
	f, err := os.Open(partPath(dir, partNumber))
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil, ErrInvalidPart
		}
		return 0, nil, err
	}
	defer func() { _ = f.Close() }()
	h := md5.New()
	n, err := io.Copy(io.MultiWriter(out, h), f)
	if err != nil {
		return 0, nil, err
	}
	return n, h.Sum(nil), nil
}

// normalizeETag strips quotes so client- and server-supplied ETags compare
// equal regardless of whether the caller sent them wire-quoted.
func normalizeETag(s string) string {
	return strings.Trim(s, "\"")
}

// AbortMultipartUpload drops the staging directory. Idempotent: aborting a
// missing upload returns ErrNoSuchUpload so the handler can distinguish
// "already cleaned up" from "never existed" when the client wants to know.
func AbortMultipartUpload(bucket, key, uploadID string) error {
	lock := uploadLock(uploadID)
	lock.Lock()
	defer lock.Unlock()

	_, dir, err := openUpload(bucket, key, uploadID)
	if err != nil {
		return err
	}
	return removeUpload(dir)
}

func removeUpload(dir string) error {
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if SyncWritesEnabled() {
		return SyncDir(filepath.Dir(dir))
	}
	return nil
}

// ListMultipartUploads enumerates in-progress uploads in a bucket. Order is
// not guaranteed by S3 and we do not fabricate one; callers that need a
// stable ordering sort by Initiated at the edge.
func ListMultipartUploads(bucket string) ([]*MultipartUpload, error) {
	bucketDir, err := SafeJoin(UploadsRoot, bucket)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(bucketDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	out := make([]*MultipartUpload, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(bucketDir, e.Name(), "manifest.json"))
		if err != nil {
			// Skip half-created or concurrently-aborted uploads rather than
			// breaking the entire listing on one bad entry.
			continue
		}
		var up MultipartUpload
		if err := json.Unmarshal(data, &up); err != nil {
			continue
		}
		out = append(out, &up)
	}
	return out, nil
}
