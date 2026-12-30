// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package mdraid //nolint:testpackage // mutates KernelCommandLinePath global

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// The wanted values are what dracut's own parser (dracut-util with the
// getargbool of dracut-lib.sh) makes of the same command lines.
//
//nolint:paralleltest // mutates KernelCommandLinePath global
func TestInitramfsAssemblesEveryArray(t *testing.T) {
	original := KernelCommandLinePath
	defer func() { KernelCommandLinePath = original }()

	for commandLine, want := range map[string]bool{
		"BOOT_IMAGE=/vmlinuz ro quiet":     false,
		"BOOT_IMAGE=/vmlinuz ro rd.auto=1": true,
		"ro rd.auto quiet":                 true,
		"ro rd.auto=":                      true,
		"ro rd.auto=true":                  true,
		"ro rd.auto=0":                     false,
		"ro rd.auto=no":                    false,
		"ro rd.auto=off":                   false,
		"rd.auto=1 rd.auto=0":              false,
		"rd.auto=0 rd.auto=1":              true,
		"rd.auto=0 rd.auto":                true,
		"rd.autofs=1":                      false,
		// dracut then assembles the listed arrays only.
		"rd.auto=1 rd.md.uuid=4c1f9e2a:5b6d4e7f:8a9b0c1d:2e3f4a55": false,
		"rd.md.uuid=4c1f9e2a:5b6d4e7f:8a9b0c1d:2e3f4a55 rd.auto":   false,
		// dracut then assembles none.
		"rd.auto=1 rd.md=0":  false,
		"rd.md=no rd.auto=1": false,
		"rd.auto=1 rd.md=1":  true,
	} {
		t.Run(commandLine, func(t *testing.T) {
			KernelCommandLinePath = filepath.Join(t.TempDir(), "cmdline")
			require.NoError(t, os.WriteFile(KernelCommandLinePath, []byte(commandLine+"\n"), 0o600))

			assembles, err := InitramfsAssemblesEveryArray()

			require.NoError(t, err)
			require.Equal(t, want, assembles)
		})
	}
}

//nolint:paralleltest // mutates KernelCommandLinePath global
func TestInitramfsAssemblesEveryArray_FailsOnUnreadableCommandLine(t *testing.T) {
	original := KernelCommandLinePath
	defer func() { KernelCommandLinePath = original }()
	KernelCommandLinePath = filepath.Join(t.TempDir(), "absent")

	_, err := InitramfsAssemblesEveryArray()

	require.ErrorIs(t, err, os.ErrNotExist)
}
