package tests

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

// Raising the reserve beyond any test disk simulates exhaustion without
// consuming space on the host or sharing the suite's writable volume.
func pressureEndpoints(t *testing.T) (string, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	req := testcontainers.ContainerRequest{
		FromDockerfile: testcontainers.FromDockerfile{Context: "..", Dockerfile: "./docker/Dockerfile"},
		ExposedPorts:   []string{"9000/tcp", "9001/tcp"},
		WaitingFor:     wait.ForLog("Server started successfully").WithStartupTimeout(30 * time.Second),
		Env: map[string]string{
			"ENCRYPTION_KEY": adminCreds.EncryptionKey, "ACCESS_KEY_ID": adminCreds.AccessKeyID,
			"SECRET_ACCESS_KEY": adminCreds.SecretAccessKey, "MIN_FREE_BYTES": "9223372036854775807",
		},
	}
	c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{ContainerRequest: req, Started: true})
	if c != nil {
		t.Cleanup(func() {
			cleanup, stop := context.WithTimeout(context.Background(), 30*time.Second)
			defer stop()
			if err := c.Terminate(cleanup); err != nil {
				t.Error(err)
			}
		})
	}
	if err != nil {
		t.Fatal(err)
	}
	s3, err := c.PortEndpoint(ctx, "9000/tcp", "http")
	if err != nil {
		t.Fatal(err)
	}
	admin, err := c.PortEndpoint(ctx, "9001/tcp", "http")
	if err != nil {
		t.Fatal(err)
	}
	return s3, admin
}

func checkCapacityResponse(t *testing.T, req *http.Request, status int, contains string) {
	t.Helper()
	client := http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body := readAllClose(t, resp)
	if resp.StatusCode != status || !strings.Contains(string(body), contains) {
		t.Fatalf("%s %s: expected %d %q, got %d %.200s", req.Method, req.URL, status, contains, resp.StatusCode, body)
	}
	if status == 503 && req.Method == http.MethodPut && resp.Header.Get("Retry-After") == "" {
		t.Fatal("missing retry guidance")
	}
}

func TestE2E_StoragePressure(t *testing.T) {
	s3, admin := pressureEndpoints(t)
	get := func(url string, status int, contains string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		checkCapacityResponse(t, req, status, contains)
	}
	for _, base := range []string{storageURL, adminURL} {
		get(base+"/health?ready=1", 200, "ok")
	}
	for _, base := range []string{s3, admin} {
		get(base+"/health", 200, "ok")
		get(base+"/health?ready=1", 503, "ServiceUnavailable")
	}
	signed := buildHeaderSigned(t, s3, sigV4Request{method: http.MethodPut, path: "/pressure", accessKey: adminCreds.AccessKeyID, secret: adminCreds.SecretAccessKey})
	checkCapacityResponse(t, signed, 503, "<Code>SlowDown</Code>")
	req, err := http.NewRequest(http.MethodPut, admin+"/api/s3/pressure", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Admin-AccessKey", adminCreds.AccessKeyID)
	req.Header.Set("X-Admin-Secret", adminCreds.SecretAccessKey)
	checkCapacityResponse(t, req, 503, `"code":"SlowDown"`)
	get(admin+"/metrics", 200, "bytebucket_storage_ready 0")
	get(admin+"/metrics", 200, "bytebucket_uploads_rejected_total 2")
}
