// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package mdraid

import (
	"errors"
	"fmt"
	"os"
)

// Subsystem tokens recognised by ResolveSubsystem and CalculateNextDeviceName.
const (
	SubsystemAuto = "auto"
	SubsystemMD   = "md"
	SubsystemMS   = "ms"
)

// Bitmap mode tokens emitted to `mdadm --bitmap=`. Matches the strings
// accepted by the fork's set_bitmap_value (~mdadm/mdadm.c:60-105).
const (
	BitmapAuto     = "auto"
	BitmapInternal = "internal"
	BitmapLockless = "lockless"
)

// ErrSubsystemUnavailable is returned by ResolveSubsystem when the
// operator requested a kernel subsystem that is not loaded on this node
// and the on-disk bitmap is not portable across subsystems.
var ErrSubsystemUnavailable = errors.New("requested subsystem is not loaded on this node")

// ErrUnknownSubsystem is returned when the caller passes a Spec.Subsystem
// value that ResolveSubsystem does not recognise (expected: auto, md, ms).
var ErrUnknownSubsystem = errors.New("unknown subsystem value (expected auto, md, or ms)")

// ResolveSubsystem picks the subsystem to use for a local mdadm operation
// based on the operator's CR Spec (specSubsystem) and the on-disk bitmap
// mode (specBitmap). Both inputs must be one of the resolved tokens
// returned by k8s.EffectiveSubsystem / k8s.EffectiveBitmap; this function
// does not coerce empty strings.
//
// Rules:
//
//	specSubsystem=="ms"  && local ms present                    -> "ms"
//	specSubsystem=="ms"  && local ms missing && bitmap=internal -> "md"  (safe fallback)
//	specSubsystem=="ms"  && local ms missing && bitmap=auto     -> error (on-disk may be lockless)
//	specSubsystem=="ms"  && local ms missing && bitmap=lockless -> error (lockless requires llbitmap)
//	specSubsystem=="md"                                         -> "md"  (always honored)
//	specSubsystem=="auto"                                       -> "auto" (CalculateNextDeviceName auto-detects)
//
// Bitmap portability rationale: internal v5 bitmaps load under any md/ms
// kernel; lockless v6 (llbitmap) requires kernel support that stock md
// kernels typically lack (see ~/mdadm Assemble.c:1832). auto might write
// either at create time and we cannot tell without `mdadm --examine`, so
// we treat it as potentially lockless.
func ResolveSubsystem(specSubsystem, specBitmap string) (string, error) {
	switch specSubsystem {
	case SubsystemMS:
		if hasLocalMSSubsystem() {
			return SubsystemMS, nil
		}
		if specBitmap == BitmapInternal {
			return SubsystemMD, nil
		}

		return "", fmt.Errorf("%w: subsystem=ms with bitmap=%s but /proc/msstat is absent; "+
			"load the ms kernel module on this node, or re-create the volume with bitmap=internal", ErrSubsystemUnavailable, specBitmap)
	case SubsystemMD:
		return SubsystemMD, nil
	case SubsystemAuto:
		if hasLocalMSSubsystem() {
			return SubsystemMS, nil
		}

		return SubsystemMD, nil
	default:
		return "", fmt.Errorf("%w: %q", ErrUnknownSubsystem, specSubsystem)
	}
}

// hasLocalMSSubsystem reports whether the meshstor-md kernel module is
// loaded (detected by /proc/msstat). Mirrors the signal
// CalculateNextDeviceName already uses, so both call sites stay in sync
// when the indicator is changed.
func hasLocalMSSubsystem() bool {
	_, err := os.Stat(msStatPath)
	return err == nil
}
