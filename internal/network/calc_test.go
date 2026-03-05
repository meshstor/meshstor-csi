// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package network_test

import (
	"context"
	"testing"

	"github.com/meshstor/meshstor-csi/internal/network"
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
			got, ok := network.NormalizeAddress(ctx, "test-node", tt.in)
			if ok != tt.ok {
				t.Fatalf("NormalizeAddress(%q) ok=%v, want %v", tt.in, ok, tt.ok)
			}
			if got != tt.want {
				t.Fatalf("NormalizeAddress(%q)=%q, want %q", tt.in, got, tt.want)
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
			got, ok := network.NormalizeNodeAddressList(ctx, "test-node", tt.in)
			if ok != tt.ok {
				t.Fatalf("NormalizeNodeAddressList(%q) ok=%v, want %v", tt.in, ok, tt.ok)
			}
			if got != tt.want {
				t.Fatalf("NormalizeNodeAddressList(%q)=%q, want %q", tt.in, got, tt.want)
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
			actualAddress1, actualAddress2, actualResult := network.AddressesInSameSubnet(testCase.addresses1, testCase.addresses2)
			if actualAddress1 != testCase.expectedAddress1 {
				t.Fatalf("AddressesInSameSubnet(%q, %q) localAddress=%q, want %q", testCase.addresses1, testCase.addresses2, actualAddress1, testCase.expectedAddress1)
			}
			if actualAddress2 != testCase.expectedAddress2 {
				t.Fatalf("AddressesInSameSubnet(%q, %q) remoteAddress=%q, want %q", testCase.addresses1, testCase.addresses2, actualAddress2, testCase.expectedAddress2)
			}
			if actualResult != testCase.expectedResult {
				t.Fatalf("AddressesInSameSubnet(%q, %q) result=%v, want %v", testCase.addresses1, testCase.addresses2, actualResult, testCase.expectedResult)
			}
		})
	}
}

//nolint:funlen // there are just many test cases here
func TestGetTransportAndAddresses(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		localRDMA      string
		remoteRDMA     string
		localTCP       string
		remoteTCP      string
		wantTransport  string
		wantLocalAddr  string
		wantRemoteAddr string
		wantFound      bool
	}{
		{
			name:           "rdma_preferred_no_cidr",
			localRDMA:      "10.0.0.1",
			remoteRDMA:     "10.0.0.2",
			localTCP:       "192.168.0.1",
			remoteTCP:      "192.168.0.2",
			wantTransport:  network.TransportRDMA,
			wantLocalAddr:  "10.0.0.1",
			wantRemoteAddr: "10.0.0.2",
			wantFound:      true,
		},
		{
			name:           "rdma_same_subnet",
			localRDMA:      "10.0.100.1/24,10.0.0.1/24",
			remoteRDMA:     "10.0.202.2/24,10.0.0.2/24",
			localTCP:       "192.168.0.1/24",
			remoteTCP:      "192.168.0.2/24",
			wantTransport:  network.TransportRDMA,
			wantLocalAddr:  "10.0.0.1",
			wantRemoteAddr: "10.0.0.2",
			wantFound:      true,
		},
		{
			name:           "rdma_mismatch_tcp_same_subnet",
			localRDMA:      "10.0.0.1/24",
			remoteRDMA:     "10.0.1.2/24",
			localTCP:       "192.168.0.1/24",
			remoteTCP:      "192.168.0.2/24",
			wantTransport:  network.TransportTCP,
			wantLocalAddr:  "192.168.0.1",
			wantRemoteAddr: "192.168.0.2",
			wantFound:      true,
		},
		{
			name:           "rdma_present_tcp_present_mismatch",
			localRDMA:      "10.0.0.1/24",
			remoteRDMA:     "10.0.1.2/24",
			localTCP:       "192.168.0.1/24",
			remoteTCP:      "192.168.1.2/24",
			wantTransport:  network.TransportTCP,
			wantLocalAddr:  "192.168.0.1",
			wantRemoteAddr: "192.168.1.2",
			wantFound:      false,
		},
		{
			name:           "rdma_missing_tcp_no_cidr",
			localTCP:       "172.16.0.1",
			remoteTCP:      "172.16.0.2",
			wantTransport:  network.TransportTCP,
			wantLocalAddr:  "172.16.0.1",
			wantRemoteAddr: "172.16.0.2",
			wantFound:      true,
		},
		{
			name:           "not_found",
			wantTransport:  network.TransportTCP,
			wantLocalAddr:  "",
			wantRemoteAddr: "",
			wantFound:      false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			transport, localAddr, remoteAddr, found := network.GetTransportAndAddresses(
				tt.localRDMA, tt.remoteRDMA,
				tt.localTCP, tt.remoteTCP,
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

func TestParseAddressPrefix(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		address   string
		wantValid bool
		wantAddr  string
		wantBits  int
	}{
		{name: "ipv4_cidr", address: "10.0.0.1/24", wantValid: true, wantAddr: "10.0.0.1", wantBits: 24},
		{name: "ipv6_cidr", address: "2001:db8::1/64", wantValid: true, wantAddr: "2001:db8::1", wantBits: 64},
		{name: "ipv4_no_cidr", address: "10.0.0.1", wantValid: true, wantAddr: "10.0.0.1", wantBits: 32},
		{name: "ipv6_no_cidr", address: "2001:db8::1", wantValid: true, wantAddr: "2001:db8::1", wantBits: 128},
		{name: "invalid_ip", address: "999.999.999.999", wantValid: false},
		{name: "invalid_cidr", address: "10.0.0.1/33", wantValid: false},
		{name: "empty", address: "", wantValid: false},
		{name: "garbage", address: "not-an-ip", wantValid: false},
		{name: "invalid_cidr_format", address: "10.0.0.1/abc", wantValid: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			prefix, valid := network.ParseAddressPrefix(tt.address)
			if valid != tt.wantValid {
				t.Fatalf("ParseAddressPrefix(%q) valid=%v, want %v", tt.address, valid, tt.wantValid)
			}
			if !valid {
				return
			}
			if prefix.Addr().String() != tt.wantAddr {
				t.Fatalf("ParseAddressPrefix(%q) addr=%q, want %q", tt.address, prefix.Addr().String(), tt.wantAddr)
			}
			if prefix.Bits() != tt.wantBits {
				t.Fatalf("ParseAddressPrefix(%q) bits=%d, want %d", tt.address, prefix.Bits(), tt.wantBits)
			}
		})
	}
}

func TestAddressesInSameSubnet_BothEmpty(t *testing.T) {
	t.Parallel()

	addr1, addr2, same := network.AddressesInSameSubnet("", "")
	if same {
		t.Fatalf("expected no match for empty inputs, got addr1=%q addr2=%q", addr1, addr2)
	}
}

func TestAddressesInSameSubnet_IPv6(t *testing.T) {
	t.Parallel()

	addr1, addr2, same := network.AddressesInSameSubnet("2001:db8::1/64", "2001:db8::2/64")
	if !same {
		t.Fatal("expected same subnet for 2001:db8::1/64 and 2001:db8::2/64")
	}
	if addr1 != "2001:db8::1" || addr2 != "2001:db8::2" {
		t.Fatalf("unexpected addresses: %q, %q", addr1, addr2)
	}
}

func TestAddressesInSameSubnet_IPv6DifferentSubnets(t *testing.T) {
	t.Parallel()

	_, _, same := network.AddressesInSameSubnet("2001:db8:1::1/64", "2001:db8:2::1/64")
	if same {
		t.Fatal("expected different subnets for 2001:db8:1::/64 and 2001:db8:2::/64")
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
			actual := network.GetAddressFamily(testCase.address)
			if actual != testCase.expected {
				t.Fatalf("GetAddressFamily(%q)=%q, want %q", testCase.address, actual, testCase.expected)
			}
		})
	}
}
