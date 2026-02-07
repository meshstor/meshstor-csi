// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csi //nolint:testpackage // it tests internal functions

import "testing"

func TestParseRemoteNodeIDFromNQN(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		nqn      string
		expected string
	}{
		{
			name:     "valid_nqn",
			nqn:      "nqn.2025-12.io.meshstor:tcp:source-node:target-node",
			expected: "source-node",
		},
		{
			name:     "too_few_parts",
			nqn:      "nqn.2025-12.io.meshstor:tcp:only-one",
			expected: "",
		},
		{
			name:     "too_many_parts",
			nqn:      "nqn.2025-12.io.meshstor:tcp:source:target:extra",
			expected: "",
		},
		{
			name:     "empty",
			nqn:      "",
			expected: "",
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			actual := parseRemoteNodeIDFromNQN(testCase.nqn)
			if actual != testCase.expected {
				t.Fatalf("parseRemoteNodeIDFromNQN=%q, want %q", actual, testCase.expected)
			}
		})
	}
}
