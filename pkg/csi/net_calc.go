// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"
	"net/netip"
	"strconv"
	"strings"
)

func normalizeNodeAddressList(ctx context.Context, nodeName string, addressList string) (string, bool) {
	addressList = strings.TrimSpace(addressList)
	if addressList == "" {
		return "", false
	}

	parts := strings.Split(addressList, ",")
	normalized := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		address, ok := normalizeAddress(ctx, nodeName, part)
		if !ok {
			continue
		}
		normalized = append(normalized, address)
	}

	return strings.Join(normalized, ","), true
}

func normalizeAddress(ctx context.Context, nodeName string, address string) (string, bool) {
	if address == "" {
		return "", false
	}

	if strings.Contains(address, "/") {
		prefix, err := netip.ParsePrefix(address)
		if err != nil {
			logErrorS(ctx, err, "failed to parse address", "nodeName", nodeName, "address", address)
			return "", false
		}
		if !prefix.IsValid() {
			logErrorS(ctx, nil, "invalid address prefix", "nodeName", nodeName, "address", address)
			return "", false
		}

		return prefix.Addr().String() + "/" + strconv.Itoa(prefix.Bits()), true
	}

	logWarningS(ctx, "address should be in CIDR format (e.g. 10.0.0.1/24)", "nodeName", nodeName, "address", address)
	addr, err := netip.ParseAddr(address)
	if err != nil {
		logErrorS(ctx, err, "failed to parse address", "nodeName", nodeName, "address", address)
		return "", false
	}

	return addr.String(), true
}

// addressesInSameSubnet mandates very clean input from normalizeNodeAddressList function.
func addressesInSameSubnet(addresses1, addresses2 string) (string, string, bool) {
	var parsedAddress1 string
	var parsedAddress2 string
	for address1 := range strings.SplitSeq(addresses1, ",") {
		prefix1, valid := parseAddressPrefix(address1)
		if !valid {
			continue
		}
		parsedAddress1 = prefix1.Addr().String()
		for address2 := range strings.SplitSeq(addresses2, ",") {
			prefix2, valid := parseAddressPrefix(address2)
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

func parseAddressPrefix(address string) (netip.Prefix, bool) {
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

//nolint:revive // I don't see a way to make less number of return results here
func getTransportAndAddresses(
	localNode NodeInfo,
	remoteNode NodeInfo,
) (
	string, // transport
	string, // local address
	string, // remote address
	bool, // connectivity found
) {
	if len(localNode.RDMAAddresses) > 0 && len(remoteNode.RDMAAddresses) > 0 {
		if !strings.Contains(localNode.RDMAAddresses, "/") && !strings.Contains(remoteNode.RDMAAddresses, "/") {
			return nvmeTransportRDMA, localNode.RDMAAddresses, remoteNode.RDMAAddresses, true
		}
		localRDMAAddress, remoteRDMAAddress, sameRDMASubnet := addressesInSameSubnet(localNode.RDMAAddresses, remoteNode.RDMAAddresses)
		if sameRDMASubnet {
			return nvmeTransportRDMA, localRDMAAddress, remoteRDMAAddress, true
		}
	}

	if len(localNode.TCPAddresses) > 0 && len(remoteNode.TCPAddresses) > 0 {
		if !strings.Contains(localNode.TCPAddresses, "/") && !strings.Contains(remoteNode.TCPAddresses, "/") {
			return nvmeTransportTCP, localNode.TCPAddresses, remoteNode.TCPAddresses, true
		}
	}
	localTCPAddress, remoteTCPAddress, sameTCPSubnet := addressesInSameSubnet(localNode.TCPAddresses, remoteNode.TCPAddresses)

	return nvmeTransportTCP, localTCPAddress, remoteTCPAddress, sameTCPSubnet
}

func getAddressFamily(address string) string {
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
