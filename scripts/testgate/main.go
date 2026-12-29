// Command testgate verifies the functional tests in a single go test -json stream.
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"slices"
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
		"TestHandlersRejectPathEscape/DownloadObject",
		"TestHandlersRejectPathEscape/UploadObject",
		"TestHandlersRejectPathEscape/DeleteObject",
		"TestRemoveObjectRejectsKeyEscape",
	},
	"ByteBucket/internal/storage": {
		"TestObjectACLOverridesBucket",
		"TestSidecarPreservesDistinctObjects",
		"TestMultipartPreservesDistinctObject",
	},
	"ByteBucket/tests": {
		"TestE2E_ACLSidecarPreservesNeighbor",
		"TestE2E_Multipart_CompletionSafety/admin-true",
		"TestE2E_Multipart_CompletionSafety/admin-false",
	},
}

type event struct {
	Package, Test, Action string
}

type result struct {
	pkg, test string
}

func check(input io.Reader, output io.Writer) error {
	passed := make(map[result]bool)
	lines := bufio.NewScanner(input)
	var failure error
	for lines.Scan() {
		var e event
		if err := json.Unmarshal(lines.Bytes(), &e); err != nil {
			return err
		}
		if e.Action == "pass" && e.Test == "" {
			if _, err := fmt.Fprintln(output, "ok\t"+e.Package); err != nil {
				return err
			}
		}
		// Drain the suite even on failure so later packages finish and clean up.
		if err := record(e, passed); err != nil && failure == nil {
			failure = err
		}
	}
	if err := lines.Err(); err != nil {
		return err
	}
	if failure != nil {
		return failure
	}
	return verify(passed)
}

func record(e event, passed map[result]bool) error {
	if e.Action == "fail" || e.Action == "build-fail" {
		return fmt.Errorf("failed: %s %s", e.Package, e.Test)
	}
	if !slices.Contains(required[e.Package], e.Test) {
		return nil
	}
	switch e.Action {
	case "pass":
		passed[result{e.Package, e.Test}] = true
	case "skip":
		return fmt.Errorf("skipped: %s %s", e.Package, e.Test)
	}
	return nil
}

func verify(passed map[result]bool) error {
	for pkg, names := range required {
		for _, name := range names {
			if !passed[result{pkg, name}] {
				return fmt.Errorf("missing pass: %s %s", pkg, name)
			}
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
