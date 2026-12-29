// Command testgate verifies the functional tests in a single go test -json stream.
package main

import (
	"bufio"
	"encoding/json/v2"
	"fmt"
	"io"
	"log"
	"maps"
	"os"
	"slices"
	"strings"
)

var required = map[string][]string{
	"ByteBucket/internal/auth": {
		"TestAnonymousGet_PublicObject_Allowed",
		"TestAnonymousGet_PrivateOverride_Denied",
		"TestAnonymousGet_PrivateBucket_Denied",
		"TestAnonymousPut_AlwaysDenied",
		"TestAnonymousDelete_AlwaysDenied",
		"TestAnonymous_AclSubresource_Denied",
		"TestAnonymousGet_KeyEscapingPublicBucket_Denied",
	},
	"ByteBucket/internal/handlers": {
		"TestGetObjectACL_DefaultsPrivateThenReflectsOverride",
		"TestGetBucketACL_DefaultPrivate",
		"TestETagConsistencyAcrossPutGetHeadList",
		"TestHandlersRejectPathEscape/DownloadObject",
		"TestHandlersRejectPathEscape/UploadObject",
		"TestHandlersRejectPathEscape/DeleteObject",
		"TestRemoveObjectRejectsKeyEscape",
	},
	"ByteBucket/internal/storage": {
		"TestObjectACLOverridesBucket",
		"TestSidecarPreservesDistinctObjects",
		"TestMultipartPreservesDistinctObject",
		"TestMultipart_RoundtripCompositeETag",
	},
	"ByteBucket/tests": {
		"TestE2E_ACLSidecarPreservesNeighbor",
		"TestE2E_Multipart_CompletionSafety/admin-true",
		"TestE2E_Multipart_CompletionSafety/admin-false",
	},
}

type event struct {
	Package, Test, Action, ImportPath string
}

type result struct {
	pkg, test string
}

type suite map[result]string

const (
	maxEvents  = 1_000_000
	maxResults = 32_768
	maxName    = 2048
)

func check(input io.Reader, output io.Writer) error {
	state := make(suite)
	lines := bufio.NewReaderSize(input, 64<<10)
	var failure error
	for range maxEvents {
		line, err := lines.ReadSlice('\n')
		if err == io.EOF {
			if len(line) != 0 {
				return io.ErrUnexpectedEOF
			}
			if failure != nil {
				return failure
			}
			return state.verify(output)
		}
		if err != nil {
			return err
		}
		// Drain the suite after a failed event so later packages can clean up.
		if failure == nil {
			failure = state.consume(line)
		}
	}
	return fmt.Errorf("too many test events")
}

func (state suite) consume(line []byte) error {
	var e event
	if err := json.Unmarshal(line, &e); err != nil {
		return err
	}
	if e.Action == "build-output" && e.ImportPath != "" {
		return nil
	}
	if e.Action == "fail" || e.Action == "build-fail" {
		return fmt.Errorf("failed: %s %s %s", e.ImportPath, e.Package, e.Test)
	}
	if e.Package == "" || len(e.Package)+len(e.Test) > maxName || strings.ContainsAny(e.Package, "\r\n\t") {
		return fmt.Errorf("invalid test identity")
	}
	return state.record(e)
}

func (state suite) record(e event) error {
	key := result{e.Package, e.Test}
	if e.Action == "start" && e.Test == "" {
		return state.begin(key)
	}
	if state[result{pkg: e.Package}] != "run" {
		return fmt.Errorf("package not running: %s", e.Package)
	}
	if e.Action == "output" || e.Action == "bench" {
		return nil
	}
	parent, _, sub := strings.Cut(e.Test, "/")
	if sub && state[result{e.Package, parent}] != "run" {
		return fmt.Errorf("parent not running: %s", parent)
	}
	if e.Action == "run" && e.Test != "" {
		return state.begin(key)
	}
	return state.advance(key, e.Action)
}

func (state suite) begin(key result) error {
	if state[key] != "" || len(state) >= maxResults {
		return fmt.Errorf("duplicate or excessive result: %v", key)
	}
	state[key] = "run"
	return nil
}

func (state suite) advance(key result, action string) error {
	if action == "cont" && state[key] == "pause" {
		state[key] = "run"
		return nil
	}
	if state[key] != "run" {
		return fmt.Errorf("result not running: %v", key)
	}
	switch {
	case action == "skip" && mandatory(key):
		return fmt.Errorf("skipped: %v", key)
	case action == "pass", action == "skip", action == "pause" && key.test != "":
		state[key] = action
		return nil
	default:
		return fmt.Errorf("invalid %q event for %v", action, key)
	}
}

func mandatory(key result) bool {
	for _, name := range required[key.pkg] {
		if key.test == "" || key.test == name || strings.HasPrefix(key.test, name+"/") || strings.HasPrefix(name, key.test+"/") {
			return true
		}
	}
	return false
}

func (state suite) verify(output io.Writer) error {
	for _, pkg := range slices.Sorted(maps.Keys(required)) {
		if state[result{pkg: pkg}] != "pass" {
			return fmt.Errorf("missing package pass: %s", pkg)
		}
		for _, name := range required[pkg] {
			if state[result{pkg, name}] != "pass" {
				return fmt.Errorf("missing pass: %s %s", pkg, name)
			}
		}
	}
	return state.report(output)
}

func (state suite) report(output io.Writer) error {
	var passed, unfinished []string
	for key, status := range state {
		if status == "run" || status == "pause" {
			unfinished = append(unfinished, key.pkg+" "+key.test)
		}
		if key.test == "" && status == "pass" {
			passed = append(passed, key.pkg)
		}
	}
	if len(unfinished) != 0 {
		return fmt.Errorf("incomplete: %s", slices.Min(unfinished))
	}
	slices.Sort(passed)
	for _, pkg := range passed {
		if _, err := fmt.Fprintln(output, "ok\t"+pkg); err != nil {
			return err
		}
	}
	return nil
}

func run(input io.Reader, output io.Writer, fatal func(...any)) {
	if err := check(input, output); err != nil {
		fatal(err)
	}
}

func main() {
	run(os.Stdin, os.Stdout, log.Fatal)
}
