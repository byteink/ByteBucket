package main

import (
	"bytes"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
)

const (
	handlers = "ByteBucket/internal/handlers"
	auth     = "ByteBucket/internal/auth"
	example  = "TestAnonymousGet_PrivateOverride_Denied"
)

func line(action, pkg, name string) string {
	return fmt.Sprintf("{\"Action\":%q,\"Package\":%q,\"Test\":%q}\n", action, pkg, name)
}

func passingResults() string {
	var events strings.Builder
	for _, pkg := range slices.Sorted(maps.Keys(required)) {
		events.WriteString(line("start", pkg, ""))
		parent := ""
		for _, test := range required[pkg] {
			name, _, sub := strings.Cut(test, "/")
			if parent != "" && parent != name {
				events.WriteString(line("pass", pkg, parent))
				parent = ""
			}
			if sub && parent == "" {
				parent = name
				events.WriteString(line("run", pkg, parent))
			}
			events.WriteString(line("run", pkg, test))
			events.WriteString(line("pass", pkg, test))
		}
		if parent != "" {
			events.WriteString(line("pass", pkg, parent))
		}
		events.WriteString(line("pass", pkg, ""))
	}
	return events.String()
}

func TestRequiredCases(t *testing.T) {
	complete := passingResults()
	count := 0
	for pkg, names := range required {
		count += len(names)
		for _, test := range append(slices.Clone(names), "") {
			pass := line("pass", pkg, test)
			for _, replacement := range []string{"", line("skip", pkg, test)} {
				if err := check(strings.NewReader(strings.Replace(complete, pass, replacement, 1)), io.Discard); err == nil {
					t.Fatalf("accepted missing/skipped %s %s", pkg, test)
				}
			}
		}
	}
	if count != 21 || len(required) != 4 {
		t.Fatalf("expected 21 tests in four packages, got %d tests in %d", count, len(required))
	}
	for _, test := range []string{example, "TestGetBucketACL_DefaultPrivate", "TestETagConsistencyAcrossPutGetHeadList", "TestMultipart_RoundtripCompositeETag"} {
		if !strings.Contains(complete, test) {
			t.Errorf("missing %s", test)
		}
	}
}

func TestRequiredResults(t *testing.T) {
	complete := passingResults()
	pass := line("pass", auth, example)
	start := line("start", auth, "")
	child := example + "/child"
	run := line("run", auth, child)
	parent := "TestHandlersRejectPathEscape"
	for _, tc := range []struct{ name, old, replacement string }{
		{"no package start", start, ""},
		{"no run", line("run", auth, example), ""},
		{"duplicate start", start, start + start},
		{"duplicate run", pass, line("run", auth, example) + pass},
		{"duplicate pass", pass, pass + pass},
		{"closed package", pass, line("pass", auth, "") + pass},
		{"wrong package", pass, line("pass", "other", example)},
		{"subtest only", pass, run + line("pass", auth, child)},
		{"skipped subtest", pass, run + line("skip", auth, child) + pass},
		{"unfinished subtest", pass, run + pass},
		{"late subtest pass", pass, run + pass + line("pass", auth, child)},
		{"ignored skip action", pass, "{\"Package\":\"" + auth + "\",\"Test\":\"" + example + "\",\"Action\":\"skip\",\"Action\":\"output\"}\n" + pass},
		{"test omitted", line("run", auth, example) + pass, ""},
		{"long test", pass, line("run", auth, strings.Repeat("x", 2049)) + pass},
		{"skipped parent", line("pass", handlers, parent), line("skip", handlers, parent)},
		{"skipped then passed", pass, line("skip", auth, example) + pass},
		{"no parent run", line("run", handlers, parent), ""},
		{"invalid pause", pass, line("pause", auth, child) + pass},
		{"invalid cont", pass, line("cont", auth, example) + pass},
		{"unknown action", pass, line("unknown", auth, example) + pass},
		{"missing package", pass, line("output", "", example) + pass},
		{"missing test", pass, line("run", auth, "") + pass},
		{"test start", pass, line("start", auth, example) + pass},
		{"unrelated failure", pass, line("fail", "other", "") + pass},
		{"build failure", pass, "{\"Action\":\"build-fail\",\"ImportPath\":\"other\"}\n" + pass},
		{"invalid build output", pass, line("build-output", "", "") + pass},
		{"empty object", pass, "{}\n" + pass},
		{"null", pass, "null\n" + pass},
		{"truncated", complete, strings.TrimSpace(complete)},
		{"partial package", complete, complete + line("start", "other", "")},
		{"oversized", pass, strings.Repeat(" ", 1<<20) + pass},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := strings.Replace(complete, tc.old, tc.replacement, 1)
			if err := check(strings.NewReader(input), io.Discard); err == nil {
				t.Fatal("accepted invalid suite")
			}
		})
	}
}

func TestComplete(t *testing.T) {
	const other = "other"
	pass := line("pass", auth, example)
	child := example + "/child"
	extra := line("run", auth, child) + line("pause", auth, child) + line("cont", auth, child) + line("pass", auth, child)
	extra += line("run", auth, example+"Extra") + line("skip", auth, example+"Extra")
	extra += line("start", other, "") + line("skip", other, "")
	extra += "{\"Action\":\"build-output\",\"ImportPath\":\"other\",\"Output\":\"private\"}\n"
	extra += "{\"Action\":\"output\",\"Package\":\"other-output\",\"Output\":\"private\"}\n"
	input := line("start", "other-output", "") + strings.Replace(passingResults(), pass, extra+pass, 1) + line("pass", "other-output", "")
	var output bytes.Buffer
	want := "ok\tByteBucket/internal/auth\nok\tByteBucket/internal/handlers\nok\tByteBucket/internal/storage\nok\tByteBucket/tests\nok\tother-output\n"
	if err := check(strings.NewReader(input), &output); err != nil || output.String() != want {
		t.Fatalf("complete suite: %q, %v", output.String(), err)
	}
}

func TestEmptyStream(t *testing.T) {
	err := check(strings.NewReader(""), io.Discard)
	if err == nil || !strings.Contains(err.Error(), auth) {
		t.Fatalf("missing deterministic first package error: %v", err)
	}
}

type brokenOutput struct{}

func (brokenOutput) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestStreamErrors(t *testing.T) {
	if err := check(iotest.ErrReader(io.ErrUnexpectedEOF), io.Discard); err != io.ErrUnexpectedEOF {
		t.Fatalf("read error: %v", err)
	}
	if err := check(strings.NewReader(passingResults()), brokenOutput{}); err != io.ErrClosedPipe {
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
	run(strings.NewReader("{\n"), io.Discard, func(args ...any) { message = fmt.Sprint(args...) })
	if !strings.Contains(message, "unexpected EOF") {
		t.Fatalf("expected fatal JSON error, got %q", message)
	}
}

func TestLimits(t *testing.T) {
	if err := check(strings.NewReader(strings.Repeat("\n", 1_000_000)), io.Discard); err == nil || !strings.Contains(err.Error(), "too many") {
		t.Fatalf("event limit: %v", err)
	}
	state := make(suite)
	for i := range maxResults {
		if err := state.begin(result{pkg: fmt.Sprint(i)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := state.begin(result{pkg: "extra"}); err == nil {
		t.Fatal("result limit not enforced")
	}
}
