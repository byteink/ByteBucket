package handlers

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"

	"ByteBucket/internal/storage"

	"github.com/gin-gonic/gin"
)

func checkCompletion(t *testing.T, media string, body io.Reader, status int, code string) {
	t.Helper()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Params = gin.Params{{Key: "bucket", Value: "bkt"}, {Key: "objectKey", Value: "/report"}}
	c.Request = httptest.NewRequest(http.MethodPost, "/bkt/report?uploadId=missing", body)
	c.Request.Header.Set("Content-Type", media)
	CompleteMultipartUploadHandler(c)
	if w.Code != status || !strings.Contains(w.Body.String(), code) {
		t.Errorf("%s got %d %q, want %d %s", media, w.Code, w.Body.String(), status, code)
	}
}

func TestCompletionBounds(t *testing.T) {
	withMultipartRoots(t)
	const limit = 2 << 20
	for _, media := range []string{"application/xml", "application/json"} {
		t.Run(media, func(t *testing.T) {
			r := strings.NewReader(strings.Repeat(" ", limit+128))
			checkCompletion(t, media, io.LimitReader(r, limit+128), 413, "EntityTooLarge")
			if r.Len() < 127 {
				t.Errorf("consumed %d bytes past limit", 128-r.Len())
			}
			checkCompletion(t, media, strings.NewReader(strings.Repeat(" ", limit+1)), 413, "EntityTooLarge")
			checkCompletion(t, media, iotest.ErrReader(&http.MaxBytesError{Limit: limit}), 413, "EntityTooLarge")
			checkCompletion(t, media, iotest.ErrReader(io.ErrUnexpectedEOF), 400, "IncompleteBody")
		})
	}
	for _, tc := range []struct{ media, opening, part, closing string }{
		{"application/xml", "<CompleteMultipartUpload>", "<Part/>", "</CompleteMultipartUpload>"},
		{"application/json", `{"parts":[`, "{},", `]}`},
	} {
		empty := tc.opening + tc.closing
		checkCompletion(t, tc.media, strings.NewReader(strings.Repeat(" ", limit-len(empty))+empty), 400, "InvalidPart")
		for _, n := range []int{0, storage.MaxPartNumber, storage.MaxPartNumber + 1} {
			body := tc.opening + strings.TrimSuffix(strings.Repeat(tc.part, n), ",") + tc.closing
			want, status := "InvalidPart", 400
			switch n {
			case storage.MaxPartNumber:
				want, status = "NoSuchUpload", 404
			case storage.MaxPartNumber + 1:
				want = "TooManyParts"
			}
			checkCompletion(t, tc.media, strings.NewReader(body), status, want)
		}
	}
	for _, s := range []string{`{"parts":{}}`, `{"parts":[{"partNumber":"x"}]}`, `{"parts":[`} {
		checkCompletion(t, "application/json", strings.NewReader(s), 400, "MalformedXML")
	}
	checkCompletion(t, "application/xml", strings.NewReader("<CompleteMultipartUpload><Part>"), 400, "MalformedXML")
}

func TestMultipartCapacityError(t *testing.T) {
	for _, err := range []error{storage.ErrTooManyUploads, syscall.ENOSPC} {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/bkt/report?uploads", nil)
		mapMultipartErr(c, err)
		if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "SlowDown") {
			t.Errorf("%v got %d %s", err, w.Code, w.Body.String())
		}
	}
}
