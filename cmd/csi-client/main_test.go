// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"testing"
)

// run() exits via dispatch; the network calls fail because no CSI socket
// exists in the test environment, so we only assert exit codes for the
// argv-routing branches (usage, unknown-service, unknown-method, missing
// required flag). The happy path is covered by the e2e harness.

func TestRun_NoArgsReturnsUsage(t *testing.T) {
	t.Parallel()
	if got := run(nil); got != exitUsage {
		t.Errorf("run(nil) = %d, want %d", got, exitUsage)
	}
}

func TestRun_HelpReturnsOK(t *testing.T) {
	t.Parallel()
	for _, arg := range []string{"-h", "--help", "help"} {
		if got := run([]string{arg}); got != exitOK {
			t.Errorf("run([%q]) = %d, want %d", arg, got, exitOK)
		}
	}
}

func TestRun_UnknownServiceReturnsUsage(t *testing.T) {
	t.Parallel()
	if got := run([]string{"controller", "list-volumes"}); got != exitUsage {
		t.Errorf("run([controller list-volumes]) = %d, want %d", got, exitUsage)
	}
}

func TestRun_NodeMissingMethodReturnsFail(t *testing.T) {
	t.Parallel()
	// Missing-method is reported by the handler, not the top-level dispatcher,
	// so it surfaces as exitFail (handler returned an error) rather than
	// exitUsage. Test wrappers depend on the `|| true` shell idiom, so the
	// distinction is cosmetic, but we pin it so accidental refactors don't
	// silently flip the exit-code semantics.
	if got := run([]string{"node"}); got != exitFail {
		t.Errorf("run([node]) = %d, want %d", got, exitFail)
	}
}

func TestRun_NodeUnknownMethodReturnsFail(t *testing.T) {
	t.Parallel()
	if got := run([]string{"node", "explode"}); got != exitFail {
		t.Errorf("run([node explode]) = %d, want %d", got, exitFail)
	}
}

func TestRun_IdentityUnknownMethodReturnsFail(t *testing.T) {
	t.Parallel()
	if got := run([]string{"identity", "explode"}); got != exitFail {
		t.Errorf("run([identity explode]) = %d, want %d", got, exitFail)
	}
}

func TestRun_NodeStatsMissingVolumeIDReturnsFail(t *testing.T) {
	t.Parallel()
	if got := run([]string{"node", "stats"}); got != exitFail {
		t.Errorf("run([node stats]) = %d, want %d", got, exitFail)
	}
}
