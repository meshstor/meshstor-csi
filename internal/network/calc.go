// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package network

import (
	"context"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"k8s.io/klog/v2"
)

const (
	TransportTCP  = "tcp"
	TransportRDMA = "rdma"

	// EstimatedRDMALatency is the assumed latency for RDMA-capable links when
	// no actual measurement is available yet.
	EstimatedRDMALatency = 100 * time.Microsecond

	// EstimatedTCPLatency is the assumed latency for TCP links when no actual
	// measurement is available yet.
	EstimatedTCPLatency = 1 * time.Millisecond
)

func NormalizeNodeAddressList(ctx context.Context, nodeName string, addressList string) (string, bool) {
	addressList = strings.TrimSpace(addressList)
	if addressList == "" {
		return "", false
	}

	parts := strings.Split(addressList, ",")
	normalized := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		address, ok := NormalizeAddress(ctx, nodeName, part)
		if !ok {
			continue
		}
		normalized = append(normalized, address)
	}

	return strings.Join(normalized, ","), true
}

func NormalizeAddress(ctx context.Context, nodeName string, address string) (string, bool) {
	if address == "" {
		return "", false
	}

	if strings.Contains(address, "/") {
		prefix, err := netip.ParsePrefix(address)
		if err != nil {
			klog.ErrorS(err, "failed to parse address", "nodeName", nodeName, "address", address)
			return "", false
		}
		if !prefix.IsValid() {
			klog.ErrorS(nil, "invalid address prefix", "nodeName", nodeName, "address", address)
			return "", false
		}

		return prefix.Addr().String() + "/" + strconv.Itoa(prefix.Bits()), true
	}

	klog.InfoS("address should be in CIDR format (e.g. 10.0.0.1/24)", "severity", "WARNING", "nodeName", nodeName, "address", address)
	addr, err := netip.ParseAddr(address)
	if err != nil {
		klog.ErrorS(err, "failed to parse address", "nodeName", nodeName, "address", address)
		return "", false
	}

	return addr.String(), true
}

// AddressesInSameSubnet mandates very clean input from NormalizeNodeAddressList function.
func AddressesInSameSubnet(addresses1, addresses2 string) (string, string, bool) {
	var parsedAddress1 string
	var parsedAddress2 string
	for address1 := range strings.SplitSeq(addresses1, ",") {
		prefix1, valid := ParseAddressPrefix(address1)
		if !valid {
			continue
		}
		parsedAddress1 = prefix1.Addr().String()
		for address2 := range strings.SplitSeq(addresses2, ",") {
			prefix2, valid := ParseAddressPrefix(address2)
			if !valid {
				continue
			}
			parsedAddress2 = prefix2.Addr().String()
			if prefix1.Contains(prefix2.Addr()) || prefix2.Contains(prefix1.Addr()) {
				return parsedAddress1, parsedAddress2, true
			}
		}
	}

	return parsedAddress1, parsedAddress2, false
}

func ParseAddressPrefix(address string) (netip.Prefix, bool) {
	if strings.Contains(address, "/") {
		prefix, err := netip.ParsePrefix(address)
		if err != nil || !prefix.IsValid() {
			return netip.Prefix{}, false
		}

		return prefix, true
	}

	parsedAddress, err := netip.ParseAddr(address)
	if err != nil {
		return netip.Prefix{}, false
	}
	prefix := netip.PrefixFrom(parsedAddress, parsedAddress.BitLen())
	if !prefix.IsValid() {
		return netip.Prefix{}, false
	}

	return prefix, true
}

// GetTransportAndAddresses selects the best transport (RDMA preferred over TCP)
// and matching local/remote addresses for NVMe-oF connectivity.
//
//nolint:revive // I don't see a way to make less number of return results here
func GetTransportAndAddresses(
	localRDMAAddresses string,
	remoteRDMAAddresses string,
	localTCPAddresses string,
	remoteTCPAddresses string,
) (
	string, // transport
	string, // local address
	string, // remote address
	bool, // connectivity found
) {
	if len(localRDMAAddresses) > 0 && len(remoteRDMAAddresses) > 0 {
		if !strings.Contains(localRDMAAddresses, "/") && !strings.Contains(remoteRDMAAddresses, "/") {
			return TransportRDMA, localRDMAAddresses, remoteRDMAAddresses, true
		}
		localRDMAAddress, remoteRDMAAddress, sameRDMASubnet := AddressesInSameSubnet(localRDMAAddresses, remoteRDMAAddresses)
		if sameRDMASubnet {
			return TransportRDMA, localRDMAAddress, remoteRDMAAddress, true
		}
	}

	if len(localTCPAddresses) > 0 && len(remoteTCPAddresses) > 0 {
		if !strings.Contains(localTCPAddresses, "/") && !strings.Contains(remoteTCPAddresses, "/") {
			return TransportTCP, localTCPAddresses, remoteTCPAddresses, true
		}
	}
	localTCPAddress, remoteTCPAddress, sameTCPSubnet := AddressesInSameSubnet(localTCPAddresses, remoteTCPAddresses)

	return TransportTCP, localTCPAddress, remoteTCPAddress, sameTCPSubnet
}

func GetAddressFamily(address string) string {
	ipPart := strings.Split(address, "/")
	parsedAddr, err := netip.ParseAddr(ipPart[0])
	if err != nil {
		return ""
	}

	if parsedAddr.Is4() {
		return "ipv4"
	}
	if parsedAddr.Is6() {
		return "ipv6"
	}

	return ""
}
