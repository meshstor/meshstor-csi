// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s

import "errors"

// ErrNotVolumeOwner marks a Generation write refused because Status.NodeName
// no longer names this node. Shared by every bump site: a previous owner's
// late write must never rank its stale copy above the new owner's live one.
var ErrNotVolumeOwner = errors.New("volume is not owned by this node")

// errBumpConflict marks a resourceVersion conflict on the conditioned apply.
var errBumpConflict = errors.New("generation bump lost a resourceVersion race")
