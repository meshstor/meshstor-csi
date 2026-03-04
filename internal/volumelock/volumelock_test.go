// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volumelock_test

import (
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/meshstor/meshstor-csi/internal/volumelock"
)

func TestMap_LockUnlock(t *testing.T) {
	t.Parallel()

	vlmap := &volumelock.Map{}

	err := vlmap.Lock("vol-1")
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}

	vlmap.Unlock("vol-1")

	// should be able to lock again after unlock
	err = vlmap.Lock("vol-1")
	if err != nil {
		t.Fatalf("expected no error after unlock, got %v", err)
	}

	vlmap.Unlock("vol-1")
}

func TestMap_DoubleLockReturnsError(t *testing.T) {
	t.Parallel()

	vlmap := &volumelock.Map{}

	err := vlmap.Lock("vol-1")
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}

	err = vlmap.Lock("vol-1")
	if err == nil {
		t.Fatal("expected error on double lock, got nil")
	}

	st, ok := status.FromError(err)
	if !ok {
		t.Fatalf("expected gRPC status error, got %v", err)
	}
	if st.Code() != codes.Unavailable {
		t.Fatalf("expected Unavailable, got %v", st.Code())
	}

	vlmap.Unlock("vol-1")
}

func TestMap_IndependentVolumes(t *testing.T) {
	t.Parallel()

	vlmap := &volumelock.Map{}

	err := vlmap.Lock("vol-1")
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}

	err = vlmap.Lock("vol-2")
	if err != nil {
		t.Fatalf("expected no error for different volume, got %v", err)
	}

	vlmap.Unlock("vol-1")
	vlmap.Unlock("vol-2")
}

func TestMap_UnlockNonExistent(t *testing.T) {
	t.Parallel()

	vlmap := &volumelock.Map{}
	// should not panic
	vlmap.Unlock("vol-nonexistent")
}
