package tests

import (
	"net/http"
	"net/url"
	"testing"
)

func TestE2E_ACLSidecarPreservesNeighbor(t *testing.T) {
	bucket := uniqueBucket("sidecar")
	putBucketSigV4(t, bucket)
	path := "/" + bucket + "/report"
	sentinel := []byte("distinct object")
	readAllClose(t, putObjectSigV4(t, bucket, "report", []byte("report")))
	readAllClose(t, putObjectAdmin(t, bucket, "report.meta.tmp", sentinel))

	for _, acl := range []string{"public-read", "private"} {
		var resp *http.Response
		if acl == "public-read" {
			req := buildHeaderSigned(t, storageURL, sigV4Request{
				method: http.MethodPut, path: path, query: url.Values{"acl": {""}},
				accessKey: adminCreds.AccessKeyID, secret: adminCreds.SecretAccessKey,
				extraHeaders: map[string]string{"x-amz-acl": acl},
			})
			var err error
			resp, err = http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
		} else {
			req := adminRequest(t, http.MethodPut, "/api/s3"+path+"?acl", nil, "")
			req.Header.Set("x-amz-acl", acl)
			resp = adminDo(t, req)
		}
		body := readAllClose(t, resp)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("set %s: %d %s", acl, resp.StatusCode, body)
		}
		neighbor := sigV4Do(t, http.MethodGet, path+".meta.tmp", nil, nil)
		assertSameBody(t, readAllClose(t, neighbor), sentinel, "neighbor after "+acl)
		public, err := http.Get(storageURL + path)
		if err != nil {
			t.Fatal(err)
		}
		body = readAllClose(t, public)
		if acl == "public-read" {
			assertSameBody(t, body, []byte("report"), "public report")
		} else if public.StatusCode != http.StatusUnauthorized && public.StatusCode != http.StatusForbidden {
			t.Fatalf("private report returned %d", public.StatusCode)
		}
	}
}
