package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
)

func passingResults() string {
	var events strings.Builder
	for pkg, tests := range required {
		for _, name := range tests {
			fmt.Fprintf(&events, "{\"Action\":\"pass\",\"Package\":%q,\"Test\":%q}\n", pkg, name)
		}
	}
	return events.String()
}

func TestRequiredResults(t *testing.T) {
	const test = "TestAnonymousGet_PrivateOverride_Denied"
	const good = `{"Action":"pass","Package":"ByteBucket/internal/auth","Test":"` + test + `"}`
	complete := passingResults()
	if !strings.Contains(complete, good) {
		t.Fatal("private override evidence is mandatory")
	}
	for _, tc := range []struct{ name, replacement string }{
		{"missing", ""},
		{"skipped", strings.Replace(good, "pass", "skip", 1)},
		{"started", strings.Replace(good, "pass", "run", 1)},
		{"wrong package", strings.Replace(good, "auth", "other", 1)},
		{"subtest only", strings.Replace(good, test, test+"/child", 1)},
		{"build failure", good + "\n" + `{"Action":"build-fail","ImportPath":"other"}`},
		{"unrelated failure", good + "\n" + `{"Action":"fail","Package":"other"}`},
		{"skipped then passed", strings.Replace(good, "pass", "skip", 1) + "\n" + good},
		{"truncated", good + "\n{"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := strings.Replace(complete, good, tc.replacement, 1)
			if err := check(strings.NewReader(input), io.Discard); err == nil {
				t.Fatal("accepted incomplete or failed test suite")
			}
		})
	}
	var output bytes.Buffer
	input := complete + `{"Action":"output","Output":"private test output"}
{"Action":"skip","Test":"other"}
{"Action":"pass","Package":"ByteBucket/internal/auth"}`
	if err := check(strings.NewReader(input), &output); err != nil || output.String() != "ok\tByteBucket/internal/auth\n" {
		t.Fatalf("complete suite: %q, %v", output.String(), err)
	}
	if err := check(strings.NewReader(""), io.Discard); err == nil {
		t.Fatal("accepted empty input")
	}
}

type brokenOutput struct{}

func (brokenOutput) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestStreamErrors(t *testing.T) {
	if err := check(iotest.ErrReader(io.ErrUnexpectedEOF), io.Discard); err != io.ErrUnexpectedEOF {
		t.Fatalf("read error: %v", err)
	}
	if err := check(strings.NewReader(`{"Action":"pass","Package":"other"}`), brokenOutput{}); err != io.ErrClosedPipe {
		t.Fatalf("write error: %v", err)
	}
}

func TestMainSuccess(t *testing.T) {
	path := filepath.Join(t.TempDir(), "results.json")
	if err := os.WriteFile(path, []byte(passingResults()), 0600); err != nil {
		t.Fatal(err)
	}
	input, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	previous := os.Stdin
	os.Stdin = input
	t.Cleanup(func() {
		os.Stdin = previous
		if err := input.Close(); err != nil {
			t.Error(err)
		}
	})
	main()
}

func TestMalformedReportFailsCommand(t *testing.T) {
	var message string
	run(strings.NewReader("{"), io.Discard, func(args ...any) { message = fmt.Sprint(args...) })
	if !strings.Contains(message, "unexpected end of JSON input") {
		t.Fatalf("expected fatal JSON error, got %q", message)
	}
}
