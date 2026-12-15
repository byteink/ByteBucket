package handlers

import (
	"encoding/base64"
	"encoding/xml"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"ByteBucket/internal/middleware"
	"ByteBucket/internal/storage"

	"github.com/gin-gonic/gin"
)

// HealthHandler returns a simple JSON status.
func HealthHandler(c *gin.Context) {
	if c.Query("ready") == "1" && !middleware.StorageReady() {
		respondError(c, http.StatusServiceUnavailable, "ServiceUnavailable", "Storage unavailable")
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}

// objectsRoot is where bucket directories live. Exposed as a var for tests;
// production always uses /data/objects.
var objectsRoot = "/data/objects"

const msgPathEscape = "Bucket name or object key resolves outside its bucket"

// resolvePath joins names under objectsRoot through storage.SafeJoin and
// answers 400 when they would escape it. ValidateNames normally rejects such
// names first; this keeps every handler contained even when it does not.
func resolvePath(c *gin.Context, names ...string) (string, bool) {
	p, err := storage.SafeJoin(objectsRoot, names...)
	if err != nil {
		respondError(c, http.StatusBadRequest, "InvalidArgument", msgPathEscape)
		return "", false
	}
	return p, true
}

// resolveObjectPath is resolvePath for an object. The key may still carry the
// leading "/" of gin's *objectKey wildcard, which is wire shape, not a root.
func resolveObjectPath(c *gin.Context, bucket, key string) (string, bool) {
	return resolvePath(c, bucket, strings.TrimPrefix(key, "/"))
}

// CreateBucketHandler creates a new bucket (directory) and returns an XML
// response compatible with S3 SDK expectations. Errors flow through
// respondError so the admin surface sees JSON while SigV4 callers see XML.
func CreateBucketHandler(c *gin.Context) {
	bucketName := c.Param("bucket")
	if err := storage.ValidateBucketName(bucketName); err != nil {
		respondError(c, http.StatusBadRequest, "InvalidBucketName",
			"Bucket name must be 3-63 chars, lowercase alphanumeric and hyphens, starting and ending alphanumeric")
		return
	}

	bucketPath, ok := resolvePath(c, bucketName)
	if !ok {
		return
	}

	if fileInfo, err := os.Stat(bucketPath); err == nil && fileInfo.IsDir() {
		respondBucketExists(c, bucketName)
		return
	}

	if err := os.MkdirAll(bucketPath, 0755); err != nil {
		respondError(c, http.StatusInternalServerError, "InternalError", "Error creating bucket")
		return
	}

	// Honour x-amz-acl at create time so SDK callers can publish a public
	// bucket in a single round-trip. Absent header keeps the implicit
	// "private" default — no sidecar is written, matching CORS behaviour.
	if hdr := c.GetHeader("x-amz-acl"); hdr != "" {
		canned, err := storage.NormalizeCannedACL(hdr)
		if err != nil {
			respondError(c, http.StatusBadRequest, "InvalidArgument", "Unsupported x-amz-acl value")
			return
		}
		if err := storage.PutBucketACL(bucketName, &storage.BucketACL{Canned: canned}); err != nil {
			respondError(c, http.StatusInternalServerError, "InternalError", "Error persisting bucket ACL")
			return
		}
		// Audit the ACL set at create time. Prior is always the implicit
		// "private" default since the bucket did not exist a moment ago.
		auditACLChange(c, "bucket", bucketName, "", storage.ACLPrivate, canned)
	}

	if wantsJSON(c) {
		c.JSON(http.StatusOK, gin.H{"location": fmt.Sprintf("http://%s/%s", c.Request.Host, bucketName)})
		return
	}
	c.XML(http.StatusOK, struct {
		XMLName  xml.Name `xml:"CreateBucketResult"`
		Location string   `xml:"Location"`
	}{
		Location: fmt.Sprintf("http://%s/%s", c.Request.Host, bucketName),
	})
}

func respondBucketExists(c *gin.Context, bucketName string) {
	// BucketAlreadyOwnedByYou keeps the bespoke XML shape with BucketName
	// because the AWS SDK surfaces it to user code; we preserve the wire
	// format here rather than collapsing into respondError's generic body.
	if wantsJSON(c) {
		c.AbortWithStatusJSON(http.StatusConflict, gin.H{
			"code":       "BucketAlreadyOwnedByYou",
			"message":    "Your previous request to create the named bucket succeeded and you already own it.",
			"bucketName": bucketName,
		})
		return
	}
	c.XML(http.StatusConflict, struct {
		XMLName    xml.Name `xml:"Error"`
		Code       string   `xml:"Code"`
		Message    string   `xml:"Message"`
		BucketName string   `xml:"BucketName"`
		RequestId  string   `xml:"RequestId"`
		HostId     string   `xml:"HostId"`
	}{
		Code:       "BucketAlreadyOwnedByYou",
		Message:    "Your previous request to create the named bucket succeeded and you already own it.",
		BucketName: bucketName,
		RequestId:  middleware.RequestID(c),
	})
}

func bucketOwnerID(c *gin.Context) string {
	value, _ := c.Get("user")
	if u, ok := value.(*storage.User); ok && u != nil {
		return u.AccessKeyID
	}
	return ""
}

// ListBucketsHandler returns a list of buckets.
func ListBucketsHandler(c *gin.Context) {
	entries, err := os.ReadDir(objectsRoot)
	if err != nil && !os.IsNotExist(err) {
		respondError(c, http.StatusInternalServerError, "InternalError",
			fmt.Sprintf("Error listing buckets: %v", err))
		return
	}
	// A missing objectsRoot is the normal pre-first-bucket state and the
	// post-delete-all-buckets state: both must report an empty list, not 500.

	type Bucket struct {
		Name         string `xml:"Name" json:"name"`
		CreationDate string `xml:"CreationDate" json:"creationDate"`
		ACL          string `xml:"-" json:"acl,omitempty"`
	}
	var buckets []Bucket
	for _, entry := range entries {
		if !entry.IsDir() || entry.Name() == storage.JournalDir {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			respondError(c, http.StatusInternalServerError, "InternalError",
				fmt.Sprintf("Error getting info for bucket %s: %v", entry.Name(), err))
			return
		}
		// Effective ACL is surfaced on the admin JSON view so the UI can
		// render a visibility column without a second round-trip per row.
		// XML (SigV4) callers do not see this field — S3 keeps ACL on the
		// dedicated ?acl subresource and SDKs would not parse it here.
		acl, err := storage.EffectiveBucketACL(entry.Name())
		if err != nil {
			respondError(c, http.StatusInternalServerError, "InternalError",
				fmt.Sprintf("Error reading ACL for bucket %s: %v", entry.Name(), err))
			return
		}
		buckets = append(buckets, Bucket{
			Name:         entry.Name(),
			CreationDate: info.ModTime().Format(time.RFC3339),
			ACL:          acl,
		})
	}

	type owner struct {
		ID          string `xml:"ID" json:"id"`
		DisplayName string `xml:"DisplayName" json:"displayName"`
	}
	ownerID := bucketOwnerID(c)
	xmlResult := struct {
		XMLName xml.Name `xml:"ListAllMyBucketsResult"`
		XMLNS   string   `xml:"xmlns,attr"`
		Owner   owner    `xml:"Owner"`
		Buckets struct {
			Bucket []Bucket `xml:"Bucket"`
		} `xml:"Buckets"`
	}{
		XMLNS: "http://s3.amazonaws.com/doc/2006-03-01/",
		// DisplayName is an opaque label in S3; reusing the access key keeps
		// it predictable without inventing a new user-profile field.
		Owner: owner{ID: ownerID, DisplayName: ownerID},
	}
	xmlResult.Buckets.Bucket = buckets

	if wantsJSON(c) {
		c.JSON(http.StatusOK, gin.H{"buckets": buckets})
		return
	}
	c.XML(http.StatusOK, xmlResult)
}

// DeleteBucketHandler deletes a bucket.
func DeleteBucketHandler(c *gin.Context) {
	bucketName := c.Param("bucket")
	if bucketName == "" {
		respondError(c, http.StatusBadRequest, "InvalidBucketName", "Bucket name required")
		return
	}

	bucketPath, ok := resolvePath(c, bucketName)
	if !ok {
		return
	}
	if bucketPath == objectsRoot {
		respondError(c, http.StatusBadRequest, "InvalidBucketName", "Cannot delete base directory")
		return
	}

	defer storage.LockBucketTree(bucketName)()
	if _, err := os.Stat(bucketPath); os.IsNotExist(err) {
		respondError(c, http.StatusNotFound, "NoSuchBucket", "Bucket not found")
		return
	}

	// Refuse to delete a non-empty bucket. The previous behaviour
	// (os.RemoveAll without a check) made data loss one misclick away —
	// a real concern for the parent-tracking deployments that hold
	// irreplaceable photos. S3 returns BucketNotEmpty for the same case;
	// matching that wire code keeps SDK semantics consistent and gives
	// the UI a code to render a meaningful confirmation.
	empty, err := bucketIsEmpty(bucketPath)
	if err != nil {
		respondError(c, http.StatusInternalServerError, "InternalError", "Error reading bucket")
		return
	}
	if !empty {
		respondError(c, http.StatusConflict, "BucketNotEmpty",
			"The bucket you tried to delete is not empty. Remove all objects first.")
		return
	}

	if err := os.RemoveAll(bucketPath); err != nil {
		respondError(c, http.StatusInternalServerError, "InternalError", "Error deleting bucket")
		return
	}

	c.Status(http.StatusNoContent)
}

// bucketIsEmpty reports whether the bucket directory contains any
// real object files. Per-bucket sidecars (.cors.json, .acl.json) are
// ignored — they are server-managed state, not user-visible objects,
// and would otherwise force the operator to clear ACL/CORS before
// they could ever delete a bucket they just emptied through the UI.
// Recurses one level deep using WalkDir because S3-style keys live in
// nested subdirectories.
func bucketIsEmpty(bucketPath string) (bool, error) {
	empty := true
	err := filepath.WalkDir(bucketPath, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		name := d.Name()
		if isSidecar(name) {
			return nil
		}
		empty = false
		return fs.SkipAll
	})
	return empty, err
}

// listObjectInfo is the per-object row returned by ListObjects. Field tags
// are dual-encoded so the same struct serialises into the S3 XML wire shape
// on the SigV4 surface and the admin JSON shape on /api/s3.
type listObjectInfo struct {
	Key          string `xml:"Key" json:"key"`
	LastModified string `xml:"LastModified" json:"lastModified"`
	ETag         string `xml:"ETag" json:"etag"`
	Size         int64  `xml:"Size" json:"size"`
	StorageClass string `xml:"StorageClass" json:"storageClass"`
	// ACL is the effective canned ACL after applying bucket inheritance.
	// ACLSource is "object" when the object set its own value, "bucket"
	// when inherited, or "default" when neither was set. Surfaced only
	// on the admin JSON view; SigV4 XML omits it.
	ACL       string `xml:"-" json:"acl,omitempty"`
	ACLSource string `xml:"-" json:"aclSource,omitempty"`
}

// listCommonPrefix mirrors S3's <CommonPrefixes><Prefix>...</Prefix>...
// element. A bucket "folder" appears here when the delimiter query rolls up
// every key sharing that prefix into a single entry.
type listCommonPrefix struct {
	Prefix string `xml:"Prefix" json:"prefix"`
}

// listMaxKeys bounds how many objects+commonPrefixes a single response may
// carry. Matches the S3 default and ceiling so clients written against AWS
// do not need a behavioural override.
const listMaxKeys = 1000

// isSidecar reports whether a file name is one of our internal sidecars
// (.meta, .tags.json, .cors.json, .acl.json). Used at every recursion depth so
// a key like "data/.meta" is excluded just as reliably as "/data/foo.txt.meta".
// Per-object sidecars are suffix-matched because they hang off the object name
// (e.g. "photo.jpg.tags.json"); per-bucket sidecars are exact names.
func isSidecar(name string) bool {
	return strings.HasSuffix(name, ".meta") ||
		strings.HasSuffix(name, ".tags.json") ||
		name == ".cors.json" || name == ".acl.json"
}

// ListObjectsHandler implements S3 ListObjects / ListObjectsV2 semantics:
// recursive walk of the bucket directory, prefix scoping, delimiter rollup
// into CommonPrefixes, and continuation-token paging. The same handler is
// mounted on both the SigV4 (XML) surface and the admin (JSON) surface;
// only the response encoder differs.
func ListObjectsHandler(c *gin.Context) {
	bucketName := c.Param("bucket")
	bucketPath, ok := resolvePath(c, bucketName)
	if !ok {
		return
	}
	if info, err := os.Stat(bucketPath); err != nil || !info.IsDir() {
		respondError(c, http.StatusNotFound, "NoSuchBucket", "Bucket not found")
		return
	}

	q := c.Request.URL.Query()
	page := listPage{bucket: bucketName, prefix: q.Get("prefix"), delimiter: q.Get("delimiter"), maxKeys: parseMaxKeys(q.Get("max-keys"))}
	startAfter := listCursor(q)
	entries, err := page.collectEntries(bucketPath, startAfter)
	if err != nil {
		respondError(c, http.StatusInternalServerError, "InternalError", "Error reading bucket")
		return
	}
	if err := page.resolveEntries(entries); err != nil {
		respondError(c, http.StatusInternalServerError, "InternalError", "Error reading object metadata")
		return
	}
	switch {
	case wantsJSON(c):
		respondListJSON(c, page)
	case q.Get("list-type") == "2":
		respondListV2(c, page, q.Get("continuation-token"), q.Get("start-after"))
	default:
		respondListV1(c, page, startAfter)
	}
}

// A cursor is only compared lexically and never used to construct a path.
func listCursor(q url.Values) string {
	if token := q.Get("continuation-token"); token != "" {
		return decodeContinuation(token)
	}
	if q.Get("list-type") == "2" {
		return q.Get("start-after")
	}
	return q.Get("marker")
}

// Common prefixes have an empty path. Repeated keys under the same prefix
// therefore occupy just one slot in the merged pagination order.
func (p listPage) collectEntries(bucketPath, startAfter string) (map[string]string, error) {
	entries := make(map[string]string)
	err := filepath.WalkDir(bucketPath, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || isSidecar(d.Name()) {
			return nil
		}
		rel, err := filepath.Rel(bucketPath, path)
		if err != nil {
			return err
		}
		key := filepath.ToSlash(rel)
		rest, ok := strings.CutPrefix(key, p.prefix)
		if !ok {
			return nil
		}
		if p.delimiter != "" {
			if idx := strings.Index(rest, p.delimiter); idx >= 0 {
				key = p.prefix + rest[:idx+len(p.delimiter)]
				path = ""
			}
		}
		if key > startAfter {
			entries[key] = path
		}
		return nil
	})
	return entries, err
}

// Apply the shared page limit before opening any sidecars.
func (p *listPage) resolveEntries(entries map[string]string) error {
	keys := make([]string, 0, len(entries))
	for k := range entries {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if len(keys) > p.maxKeys {
		p.truncated = true
		p.lastKey = keys[p.maxKeys-1]
		keys = keys[:p.maxKeys]
	}
	p.objects = make([]listObjectInfo, 0, len(keys))
	p.commonPrefixes = make([]listCommonPrefix, 0)
	for _, key := range keys {
		path := entries[key]
		if path == "" {
			p.commonPrefixes = append(p.commonPrefixes, listCommonPrefix{Prefix: key})
			continue
		}
		item, err := listSnapshot(p.bucket, key, path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		p.objects = append(p.objects, item)
	}
	p.keyCount = len(p.objects) + len(p.commonPrefixes)
	return nil
}

// listPage is the version-agnostic result of a ListObjects walk. The v1/v2
// encoders below differ only in how they expose the pagination cursor.
type listPage struct {
	bucket         string
	prefix         string
	delimiter      string
	maxKeys        int
	keyCount       int
	truncated      bool
	lastKey        string // last emitted key when truncated; "" otherwise
	objects        []listObjectInfo
	commonPrefixes []listCommonPrefix
}

// respondListJSON serves the admin (JSON) surface. The admin UI is our own
// client and pages purely on the opaque continuation token, independent of
// S3 list-type semantics.
func respondListJSON(c *gin.Context, p listPage) {
	body := gin.H{
		"name":           p.bucket,
		"prefix":         p.prefix,
		"delimiter":      p.delimiter,
		"maxKeys":        p.maxKeys,
		"keyCount":       p.keyCount,
		"isTruncated":    p.truncated,
		"contents":       p.objects,
		"commonPrefixes": p.commonPrefixes,
	}
	if p.truncated {
		body["nextContinuationToken"] = encodeContinuation(p.lastKey)
	}
	c.JSON(http.StatusOK, body)
}

// respondListV2 emits the strict ListObjectsV2 shape: KeyCount, the echoed
// request ContinuationToken/StartAfter, and an opaque NextContinuationToken.
// It never emits Marker.
func respondListV2(c *gin.Context, p listPage, contToken, startAfter string) {
	result := struct {
		XMLName               xml.Name           `xml:"ListBucketResult"`
		XMLNS                 string             `xml:"xmlns,attr"`
		Name                  string             `xml:"Name"`
		Prefix                string             `xml:"Prefix"`
		Delimiter             string             `xml:"Delimiter,omitempty"`
		MaxKeys               int                `xml:"MaxKeys"`
		KeyCount              int                `xml:"KeyCount"`
		IsTruncated           bool               `xml:"IsTruncated"`
		ContinuationToken     string             `xml:"ContinuationToken,omitempty"`
		NextContinuationToken string             `xml:"NextContinuationToken,omitempty"`
		StartAfter            string             `xml:"StartAfter,omitempty"`
		Contents              []listObjectInfo   `xml:"Contents"`
		CommonPrefixes        []listCommonPrefix `xml:"CommonPrefixes"`
	}{
		XMLNS:             "https://s3.amazonaws.com/doc/2006-03-01/",
		Name:              p.bucket,
		Prefix:            p.prefix,
		Delimiter:         p.delimiter,
		MaxKeys:           p.maxKeys,
		KeyCount:          p.keyCount,
		IsTruncated:       p.truncated,
		ContinuationToken: contToken,
		StartAfter:        startAfter,
		Contents:          p.objects,
		CommonPrefixes:    p.commonPrefixes,
	}
	if p.truncated {
		result.NextContinuationToken = encodeContinuation(p.lastKey)
	}
	c.XML(http.StatusOK, result)
}

// respondListV1 emits the legacy ListObjects shape, paging by Marker. Per S3,
// NextMarker is only returned when a delimiter is set; without one the client
// resumes from the last key it received.
func respondListV1(c *gin.Context, p listPage, marker string) {
	result := struct {
		XMLName        xml.Name           `xml:"ListBucketResult"`
		XMLNS          string             `xml:"xmlns,attr"`
		Name           string             `xml:"Name"`
		Prefix         string             `xml:"Prefix"`
		Marker         string             `xml:"Marker"`
		NextMarker     string             `xml:"NextMarker,omitempty"`
		Delimiter      string             `xml:"Delimiter,omitempty"`
		MaxKeys        int                `xml:"MaxKeys"`
		IsTruncated    bool               `xml:"IsTruncated"`
		Contents       []listObjectInfo   `xml:"Contents"`
		CommonPrefixes []listCommonPrefix `xml:"CommonPrefixes"`
	}{
		XMLNS:          "https://s3.amazonaws.com/doc/2006-03-01/",
		Name:           p.bucket,
		Prefix:         p.prefix,
		Marker:         marker,
		Delimiter:      p.delimiter,
		MaxKeys:        p.maxKeys,
		IsTruncated:    p.truncated,
		Contents:       p.objects,
		CommonPrefixes: p.commonPrefixes,
	}
	if p.truncated && p.delimiter != "" {
		result.NextMarker = p.lastKey
	}
	c.XML(http.StatusOK, result)
}

// parseMaxKeys clamps the user-supplied max-keys to the legal [1, listMaxKeys]
// range. Malformed input falls back to the ceiling instead of erroring; AWS
// SDKs occasionally pass empty strings on default and we want them to work.
func parseMaxKeys(raw string) int {
	if raw == "" {
		return listMaxKeys
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return listMaxKeys
	}
	if n > listMaxKeys {
		return listMaxKeys
	}
	return n
}

// encodeContinuation/decodeContinuation wrap pagination tokens in URL-safe
// base64 so they survive query-string round-trips and so the on-the-wire
// token does not leak the raw key path. The token is opaque to clients.
func encodeContinuation(key string) string {
	return base64.URLEncoding.EncodeToString([]byte(key))
}

func decodeContinuation(token string) string {
	if token == "" {
		return ""
	}
	b, err := base64.URLEncoding.DecodeString(token)
	if err != nil {
		// A malformed token can either error or be ignored; ignoring is
		// kinder to clients that recycled an outdated token and matches
		// what AWS does in practice.
		return ""
	}
	return string(b)
}

// HeadBucketHandler checks if a bucket exists and returns 200/404 with no body
// per the S3 HeadBucket contract. Auth/ACL are already enforced by middleware.
func HeadBucketHandler(c *gin.Context) {
	bucketName := c.Param("bucket")
	if bucketName == "" {
		c.Status(http.StatusBadRequest)
		return
	}

	// No body on HEAD, so a contained-path failure is a bare 400 like the
	// empty-name case above rather than a respondError.
	bucketPath, err := storage.SafeJoin(objectsRoot, bucketName)
	if err != nil {
		c.Status(http.StatusBadRequest)
		return
	}
	fileInfo, err := os.Stat(bucketPath)
	if os.IsNotExist(err) {
		c.Status(http.StatusNotFound)
		return
	} else if err != nil {
		c.Status(http.StatusInternalServerError)
		return
	}
	if !fileInfo.IsDir() {
		c.Status(http.StatusNotFound)
		return
	}
	c.Status(http.StatusOK)
}

func listSnapshot(bucket, key, path string) (listObjectInfo, error) {
	defer lockObjectPath(path)()
	if storage.RecoveryRequired() {
		return listObjectInfo{}, fmt.Errorf("recovery required")
	}
	info, err := os.Stat(path)
	if err != nil {
		return listObjectInfo{}, err
	}
	etag, err := loadOrBackfillETag(path)
	if err != nil {
		return listObjectInfo{}, err
	}
	acl, source, err := storage.ResolveObjectACL(bucket, path)
	if err != nil {
		return listObjectInfo{}, err
	}
	return listObjectInfo{Key: key, LastModified: info.ModTime().Format(time.RFC3339), ETag: etag, Size: info.Size(), StorageClass: "STANDARD", ACL: acl, ACLSource: source}, nil
}
