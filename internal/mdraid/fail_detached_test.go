// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package mdraid //nolint:testpackage // shares the fake-mdadm pattern of the package's other tests

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The call names the md array in its own subsystem and no member: mdadm
// finds the members whose block device is gone itself.
//
//nolint:paralleltest // t.Setenv replaces PATH for the whole process
func TestFailDetachedMembers_RunsMdadmFailDetachedOnTheMDDevice(t *testing.T) {
	binDir := t.TempDir()
	calls := filepath.Join(binDir, "calls")
	script := "#!/bin/sh\necho \"mdadm $*\" >>" + calls + "\n"
	err := os.WriteFile(filepath.Join(binDir, "mdadm"), []byte(script), 0o700) //nolint:gosec // a test-only executable in a temporary directory
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir)

	for _, mdDeviceName := range []string{"md127", "ms127"} {
		err = FailDetachedMembers(t.Context(), mdDeviceName)
		if err != nil {
			t.Fatalf("FailDetachedMembers(%s): %v", mdDeviceName, err)
		}
	}

	got, err := os.ReadFile(calls) //nolint:gosec // a test-only file in a temporary directory
	if err != nil {
		t.Fatal(err)
	}
	want := "mdadm --subsys=md --verbose /dev/md127 --fail detached\nmdadm --subsys=ms --verbose /dev/ms127 --fail detached\n"
	if string(got) != want {
		t.Fatalf("mdadm ran as %q, want %q", got, want)
	}
}

// A refused call names mdadm's own reason.
//
//nolint:paralleltest // t.Setenv replaces PATH for the whole process
func TestFailDetachedMembers_ErrorCarriesMdadmsReason(t *testing.T) {
	binDir := t.TempDir()
	script := "#!/bin/sh\necho 'mdadm: Cannot remove 259:1 from /dev/md127, array will be failed.' >&2\nexit 1\n"
	err := os.WriteFile(filepath.Join(binDir, "mdadm"), []byte(script), 0o700) //nolint:gosec // a test-only executable in a temporary directory
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir)

	err = FailDetachedMembers(t.Context(), "md127")
	if err == nil || !strings.Contains(err.Error(), "array will be failed") {
		t.Fatalf("err = %v, want an error carrying mdadm's reason", err)
	}
}
