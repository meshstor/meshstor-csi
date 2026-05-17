// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volumelock_test

import (
	"fmt"
	"reflect"
	"slices"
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

func TestMap_LockedIDs_Snapshot(t *testing.T) {
	t.Parallel()

	vlmap := &volumelock.Map{}

	got := vlmap.LockedIDs()
	if len(got) != 0 {
		t.Fatalf("expected empty snapshot, got %v", got)
	}

	err := vlmap.Lock("vol-a")
	if err != nil {
		t.Fatalf("lock vol-a: %v", err)
	}
	err = vlmap.Lock("vol-b")
	if err != nil {
		t.Fatalf("lock vol-b: %v", err)
	}

	got = vlmap.LockedIDs()
	slices.Sort(got)
	want := []string{"vol-a", "vol-b"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("after locking a+b: got %v, want %v", got, want)
	}

	vlmap.Unlock("vol-a")

	got = vlmap.LockedIDs()
	if !reflect.DeepEqual(got, []string{"vol-b"}) {
		t.Fatalf("after unlocking a: got %v, want [vol-b]", got)
	}

	vlmap.Unlock("vol-b")
}

func TestMap_LockedIDs_ConcurrentChurn(t *testing.T) {
	t.Parallel()

	vlmap := &volumelock.Map{}
	stop := make(chan struct{})

	go func() {
		iter := 0
		for {
			select {
			case <-stop:
				return
			default:
			}
			id := fmt.Sprintf("vol-%d", iter%8)
			_ = vlmap.Lock(id)
			vlmap.Unlock(id)
			iter++
		}
	}()

	for range 1000 {
		ids := vlmap.LockedIDs()
		if len(ids) > 8 {
			t.Fatalf("snapshot length=%d exceeds 8 distinct IDs", len(ids))
		}
	}
	close(stop)
}
