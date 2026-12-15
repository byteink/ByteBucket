package tests

import (
	"bytes"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func postCompletion(t *testing.T, admin bool, path, uploadID, body string, want int, code string) {
	t.Helper()
	q := url.Values{"uploadId": {uploadID}}
	var resp *http.Response
	if admin {
		req := adminRequest(t, http.MethodPost, "/api/s3"+path+"?"+q.Encode(), []byte(body), ctJSON)
		resp = adminDo(t, req)
	} else {
		req := buildHeaderSigned(t, storageURL, sigV4Request{method: http.MethodPost, path: path, query: q, body: []byte(body), accessKey: adminCreds.AccessKeyID, secret: adminCreds.SecretAccessKey, extraHeaders: map[string]string{hdrContentType: ctXML}})
		var err error
		resp, err = http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
	}
	raw := readAllClose(t, resp)
	if resp.StatusCode != want || !strings.Contains(string(raw), code) {
		t.Fatalf("complete got %d %s, want %d %s", resp.StatusCode, raw, want, code)
	}
}

func TestE2E_Multipart_CompletionSafety(t *testing.T) {
	for _, admin := range []bool{false, true} {
		t.Run(fmt.Sprintf("admin-%t", admin), func(t *testing.T) {
			bucket := uniqueBucket("completion")
			ensureBucket(t, adminCreds.AccessKeyID, adminCreds.SecretAccessKey, bucket)
			const key = "report"
			path := "/" + bucket + "/" + key
			sentinel := path + ".mpu.tmp"
			original := []byte("distinct existing object")
			resp := sigV4Do(t, http.MethodPut, sentinel, original, nil)
			raw := readAllClose(t, resp)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("seed: %d %s", resp.StatusCode, raw)
			}
			id := createMultipartViaSigV4(t, bucket, key)
			data := []byte("multipart content")
			etag := uploadPartViaSigV4(t, bucket, key, id, 1, data)
			tooMany := "<CompleteMultipartUpload>" + strings.Repeat("<Part/>", 10001) + "</CompleteMultipartUpload>"
			valid := fmt.Sprintf("<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>%s</ETag></Part></CompleteMultipartUpload>", etag)
			if admin {
				tooMany = `{"parts":[` + strings.Repeat("{},", 10000) + `{}]}`
				valid = fmt.Sprintf(`{"parts":[{"partNumber":1,"etag":%q}]}`, etag)
			}
			postCompletion(t, admin, path, id, strings.Repeat(" ", (2<<20)+1), http.StatusRequestEntityTooLarge, "EntityTooLarge")
			postCompletion(t, admin, path, id, tooMany, http.StatusBadRequest, "TooManyParts")
			postCompletion(t, admin, path, id, valid, http.StatusOK, "")
			for target, want := range map[string][]byte{path: data, sentinel: original} {
				got := sigV4Do(t, http.MethodGet, target, nil, nil)
				body := readAllClose(t, got)
				if got.StatusCode != http.StatusOK || got.Header.Get("ETag") == "" {
					t.Fatalf("GET %s got %d %s", target, got.StatusCode, body)
				}
				assertSameBody(t, body, want, target)
			}
		})
	}
}

func TestE2E_Multipart_ConcurrentComplete(t *testing.T) {
	bucket := uniqueBucket("race-complete")
	ensureBucket(t, adminCreds.AccessKeyID, adminCreds.SecretAccessKey, bucket)
	const key = "race"
	path := "/" + bucket + "/" + key
	versions := make(map[string][]byte)
	t.Run("writers", func(t *testing.T) {
		for i := range 4 {
			data := bytes.Repeat([]byte{byte('A' + i)}, (128<<10)+i)
			versions[compositeETagOf([][]byte{data})] = data
			id := createMultipartViaSigV4(t, bucket, key)
			etag := uploadPartViaSigV4(t, bucket, key, id, 1, data)
			t.Run(fmt.Sprint(i), func(t *testing.T) {
				t.Parallel()
				if i%2 == 0 {
					completeMultipartViaSigV4(t, bucket, key, id, []multipartPart{{Number: 1, ETag: etag}})
					return
				}
				valid := fmt.Sprintf(`{"parts":[{"partNumber":1,"etag":%q}]}`, etag)
				postCompletion(t, true, path, id, valid, http.StatusOK, "")
			})
		}
	})
	resp := sigV4Do(t, http.MethodGet, path, nil, nil)
	got := readAllClose(t, resp)
	etag := resp.Header.Get("ETag")
	want, ok := versions[etag]
	if resp.StatusCode != http.StatusOK || !ok {
		t.Fatalf("GET status %d, unexpected ETag %q", resp.StatusCode, etag)
	}
	assertSameBody(t, got, want, "concurrent completion body and ETag")
}
