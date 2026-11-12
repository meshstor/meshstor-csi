// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package mdraid

import (
	"errors"
	"os"
	"strconv"
	"strings"
)

// SyncKnobSystem is the word that hands an md sync knob back to the node-wide
// sysctl.
const SyncKnobSystem = "system"

// SetSyncKnob makes the md sync knob at knobPath (a per-array sysfs file such
// as md/sync_speed_max) hold want: a decimal number, or SyncKnobSystem to
// follow the node-wide sysctl. It returns the content it found, trimmed, and
// whether it wrote.
//
// md prints "N (local)" when the array holds its own value and "N (system)"
// when it follows the sysctl. A wanted number therefore matches only in local
// mode: the same number in system mode would move with the sysctl. A knob that
// already matches is left alone, so the call is safe on every reconcile tick.
func SetSyncKnob(knobPath string, want string) (string, bool, error) {
	data, err := os.ReadFile(knobPath) //nolint:gosec // the caller names an md sysfs attribute
	if err != nil {
		return "", false, err
	}

	content := strings.TrimSpace(string(data))
	if (want == SyncKnobSystem && strings.HasSuffix(content, "(system)")) || content == want+" (local)" {
		return content, false, nil
	}

	// Opened without O_CREATE: a knob that vanished after the read belonged to
	// an array that has stopped, which must be an error and never a new file.
	file, err := os.OpenFile(knobPath, os.O_WRONLY|os.O_TRUNC, 0) //nolint:gosec // the caller names an md sysfs attribute
	if err != nil {
		return content, false, err
	}

	_, err = file.WriteString(want)
	err = errors.Join(err, file.Close())
	if err != nil {
		return content, false, err
	}

	return content, true, nil
}

// SyncKnobValue returns the number the md sync knob at knobPath shows, in
// either mode.
func SyncKnobValue(knobPath string) (uint64, error) {
	data, err := os.ReadFile(knobPath) //nolint:gosec // the caller names an md sysfs attribute
	if err != nil {
		return 0, err
	}

	number, _, _ := strings.Cut(strings.TrimSpace(string(data)), " ")

	return strconv.ParseUint(number, 10, 64)
}
