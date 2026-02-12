// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csi //nolint:testpackage // it tests internal helpers

import (
	"context"
	"testing"
)

func TestNormalizeAddress(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tests := []struct {
		name string
		in   string
		want string
		ok   bool
	}{
		{name: "empty", in: "", want: "", ok: false},
		{name: "ipv4", in: "10.0.0.1", want: "10.0.0.1", ok: true},
		{name: "ipv6", in: "2001:db8::1", want: "2001:db8::1", ok: true},
		{name: "ipv4_cidr", in: "10.0.0.1/24", want: "10.0.0.1/24", ok: true},
		{name: "ipv6_cidr", in: "2001:db8::/64", want: "2001:db8::/64", ok: true},
		{name: "invalid_ip", in: "10.0.0.999", want: "", ok: false},
		{name: "invalid_cidr", in: "10.0.0.1/33", want: "", ok: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, ok := normalizeAddress(ctx, "test-node", tt.in)
			if ok != tt.ok {
				t.Fatalf("normalizeAddress(%q) ok=%v, want %v", tt.in, ok, tt.ok)
			}
			if got != tt.want {
				t.Fatalf("normalizeAddress(%q)=%q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestNormalizeNodeAddressList(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tests := []struct {
		name string
		in   string
		want string
		ok   bool
	}{
		{name: "empty", in: "", want: "", ok: false},
		{name: "spaces_only", in: "  ", want: "", ok: false},
		{name: "single_ipv4", in: ",, 10.0.0.1 , ,", want: "10.0.0.1", ok: true},
		{name: "trim_and_cidr", in: " 10.0.0.1/24 , 192.168.0.2/32 ", want: "10.0.0.1/24,192.168.0.2/32", ok: true},
		{name: "skip_invalid", in: "bad,10.0.0.1", want: "10.0.0.1", ok: true},
		{name: "all_invalid", in: "bad", want: "", ok: true},
		{name: "empty_element", in: "10.0.0.1, ,10.0.0.2", want: "10.0.0.1,10.0.0.2", ok: true},
		{name: "ipv6", in: "2001:db8::1,2001:db8::/64", want: "2001:db8::1,2001:db8::/64", ok: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, ok := normalizeNodeAddressList(ctx, "test-node", tt.in)
			if ok != tt.ok {
				t.Fatalf("normalizeNodeAddressList(%q) ok=%v, want %v", tt.in, ok, tt.ok)
			}
			if got != tt.want {
				t.Fatalf("normalizeNodeAddressList(%q)=%q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

//nolint:funlen // there are just many test cases here
func TestAddressesInSameSubnet(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name             string
		addresses1       string
		addresses2       string
		expectedAddress1 string
		expectedAddress2 string
		expectedResult   bool
	}{
		{
			name:             "cidr_and_plain_ip_same_subnet",
			addresses1:       "192.168.1.5/24",
			addresses2:       "192.168.1.100",
			expectedAddress1: "192.168.1.5",
			expectedAddress2: "192.168.1.100",
			expectedResult:   true,
		},
		{
			name:             "cidr_list_and_plain_ip_same_subnet",
			addresses1:       "10.0.0.1/24,172.16.0.1/16",
			addresses2:       "172.16.5.10",
			expectedAddress1: "172.16.0.1",
			expectedAddress2: "172.16.5.10",
			expectedResult:   true,
		},
		{
			name:             "plain_ip_and_cidr_same_subnet",
			addresses1:       "10.20.30.40",
			addresses2:       "10.20.30.1/24",
			expectedAddress1: "10.20.30.40",
			expectedAddress2: "10.20.30.1",
			expectedResult:   true,
		},
		{
			name:             "plain_ip_and_cidr_different_subnet",
			addresses1:       "10.20.31.40",
			addresses2:       "10.20.30.1/24",
			expectedAddress1: "10.20.31.40",
			expectedAddress2: "10.20.30.1",
			expectedResult:   false,
		},
		{
			name:             "invalid_entries_skipped",
			addresses1:       "bad-value,192.168.10.5/24",
			addresses2:       "also-bad,192.168.10.10",
			expectedAddress1: "192.168.10.5",
			expectedAddress2: "192.168.10.10",
			expectedResult:   true,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			actualAddress1, actualAddress2, actualResult := addressesInSameSubnet(testCase.addresses1, testCase.addresses2)
			if actualAddress1 != testCase.expectedAddress1 {
				t.Fatalf("addressesInSameSubnet(%q, %q) localAddress=%q, want %q", testCase.addresses1, testCase.addresses2, actualAddress1, testCase.expectedAddress1)
			}
			if actualAddress2 != testCase.expectedAddress2 {
				t.Fatalf("addressesInSameSubnet(%q, %q) remoteAddress=%q, want %q", testCase.addresses1, testCase.addresses2, actualAddress2, testCase.expectedAddress2)
			}
			if actualResult != testCase.expectedResult {
				t.Fatalf("addressesInSameSubnet(%q, %q) result=%v, want %v", testCase.addresses1, testCase.addresses2, actualResult, testCase.expectedResult)
			}
		})
	}
}

//nolint:funlen // there are just many test cases here
func TestGetTransportAndAddresses(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		tcp            map[string]string
		rdma           map[string]string
		localNodeID    string
		remoteNodeID   string
		wantTransport  string
		wantRemoteAddr string
		wantLocalAddr  string
		wantFound      bool
	}{
		{
			name:           "rdma_preferred_no_cidr",
			tcp:            map[string]string{"local": "192.168.0.1", "remote": "192.168.0.2"},
			rdma:           map[string]string{"local": "10.0.0.1", "remote": "10.0.0.2"},
			localNodeID:    "local",
			remoteNodeID:   "remote",
			wantTransport:  nvmeTransportRDMA,
			wantLocalAddr:  "10.0.0.1",
			wantRemoteAddr: "10.0.0.2",
			wantFound:      true,
		},
		{
			name:           "rdma_same_subnet",
			tcp:            map[string]string{"local": "192.168.0.1/24", "remote": "192.168.0.2/24"},
			rdma:           map[string]string{"local": "10.0.100.1/24,10.0.0.1/24", "remote": "10.0.202.2/24,10.0.0.2/24"},
			localNodeID:    "local",
			remoteNodeID:   "remote",
			wantTransport:  nvmeTransportRDMA,
			wantLocalAddr:  "10.0.0.1",
			wantRemoteAddr: "10.0.0.2",
			wantFound:      true,
		},
		{
			name:           "rdma_mismatch_tcp_same_subnet",
			tcp:            map[string]string{"local": "192.168.0.1/24", "remote": "192.168.0.2/24"},
			rdma:           map[string]string{"local": "10.0.0.1/24", "remote": "10.0.1.2/24"},
			localNodeID:    "local",
			remoteNodeID:   "remote",
			wantTransport:  nvmeTransportTCP,
			wantLocalAddr:  "192.168.0.1",
			wantRemoteAddr: "192.168.0.2",
			wantFound:      true,
		},
		{
			name:           "rdma_present_tcp_present_mismatch",
			tcp:            map[string]string{"local": "192.168.0.1/24", "remote": "192.168.1.2/24"},
			rdma:           map[string]string{"local": "10.0.0.1/24", "remote": "10.0.1.2/24"},
			localNodeID:    "local",
			remoteNodeID:   "remote",
			wantTransport:  nvmeTransportTCP,
			wantLocalAddr:  "192.168.0.1",
			wantRemoteAddr: "192.168.1.2",
			wantFound:      false,
		},
		{
			name:           "rdma_missing_tcp_no_cidr",
			tcp:            map[string]string{"local": "172.16.0.1", "remote": "172.16.0.2"},
			rdma:           map[string]string{},
			localNodeID:    "local",
			remoteNodeID:   "remote",
			wantTransport:  nvmeTransportTCP,
			wantLocalAddr:  "172.16.0.1",
			wantRemoteAddr: "172.16.0.2",
			wantFound:      true,
		},
		{
			name:           "not_found",
			tcp:            map[string]string{},
			rdma:           map[string]string{},
			localNodeID:    "local",
			remoteNodeID:   "remote",
			wantTransport:  nvmeTransportTCP,
			wantLocalAddr:  "",
			wantRemoteAddr: "",
			wantFound:      false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			localNode := NodeInfo{
				NodeID:          tt.localNodeID,
				TCPAddresses:    tt.tcp[tt.localNodeID],
				RDMAAddresses:   tt.rdma[tt.localNodeID],
				IsTCPReachable:  tt.tcp[tt.localNodeID] != "",
				IsRDMAReachable: tt.rdma[tt.localNodeID] != "",
				isLocal:         true,
			}
			remoteNode := NodeInfo{
				NodeID:          tt.remoteNodeID,
				TCPAddresses:    tt.tcp[tt.remoteNodeID],
				RDMAAddresses:   tt.rdma[tt.remoteNodeID],
				IsTCPReachable:  tt.tcp[tt.remoteNodeID] != "",
				IsRDMAReachable: tt.rdma[tt.remoteNodeID] != "",
			}

			transport, localAddr, remoteAddr, found := getTransportAndAddresses(
				localNode,
				remoteNode,
			)
			if transport != tt.wantTransport {
				t.Fatalf("transport=%q, want %q", transport, tt.wantTransport)
			}
			if localAddr != tt.wantLocalAddr {
				t.Fatalf("localAddr=%q, want %q", localAddr, tt.wantLocalAddr)
			}
			if remoteAddr != tt.wantRemoteAddr {
				t.Fatalf("remoteAddr=%q, want %q", remoteAddr, tt.wantRemoteAddr)
			}
			if found != tt.wantFound {
				t.Fatalf("found=%v, want %v", found, tt.wantFound)
			}
		})
	}
}

func TestGetAddressFamily(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		address  string
		expected string
	}{
		{name: "ipv4", address: "10.0.0.1", expected: "ipv4"},
		{name: "ipv6", address: "2001:db8::1", expected: "ipv6"},
		{name: "invalid", address: "not-an-ip", expected: ""},
		{name: "cidr_ipv4", address: "10.0.0.1/24", expected: "ipv4"},
		{name: "cidr_ipv6", address: "2001:db8::1/64", expected: "ipv6"},
		{name: "empty", address: "", expected: ""},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			actual := getAddressFamily(testCase.address)
			if actual != testCase.expected {
				t.Fatalf("getAddressFamily(%q)=%q, want %q", testCase.address, actual, testCase.expected)
			}
		})
	}
}
