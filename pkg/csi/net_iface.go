// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"
	"encoding/json"
	"net"
	"os/exec"
	"strings"
)

func getRDMAAddresses(ctx context.Context) ([]string, error) {
	interfaces, err := getRDMAInterfaces(ctx)
	if err != nil {
		return nil, err
	}

	allIps := make([]string, 0, len(interfaces))
	for _, iface := range interfaces {
		ifaceIps, err := getInterfaceAddresses(iface)
		if err != nil {
			return allIps, err
		}
		allIps = append(allIps, ifaceIps...)
	}

	return allIps, nil
}

func getRDMAInterfaces(ctx context.Context) ([]string, error) {
	output, err := exec.CommandContext(ctx, "rdma", "--json", "link", "show").CombinedOutput()
	if err != nil {
		return nil, err
	}

	var links []struct {
		State         string `json:"state"`
		PhysicalState string `json:"physical_state"` //nolint:tagliatelle // rdma output is physical_state
		NetDev        string `json:"netdev"`
	}
	err = json.Unmarshal(output, &links)
	if err != nil {
		return nil, err
	}

	interfaces := make([]string, 0, len(links))
	for _, link := range links {
		if link.State != "ACTIVE" {
			continue
		}
		if link.PhysicalState != "LINK_UP" {
			continue
		}
		interfaces = append(interfaces, link.NetDev)
	}

	return interfaces, nil
}

func getInterfaceAddresses(ifaceName string) ([]string, error) {
	iface, err := net.InterfaceByName(ifaceName)
	if err != nil {
		return nil, err
	}
	addresses, err := iface.Addrs()
	if err != nil {
		return nil, err
	}

	v4IPs := make([]string, 0)
	v6IPs := make([]string, 0)
	for _, address := range addresses {
		str := address.String()

		var ip net.IP
		switch v := address.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		}

		if ip != nil && ip.To4() != nil {
			v4IPs = append(v4IPs, str)
		} else {
			v6IPs = append(v6IPs, str)
		}
	}

	if len(v4IPs) > 0 {
		return v4IPs, nil
	}

	return v6IPs, nil
}

// getInterfaceAddressesWithMask takes a comma-separated list of IP addresses,
// finds the interfaces they are assigned to, and returns a comma-separated list
// of those addresses with their network masks.
func getInterfaceAddressesWithMask(ctx context.Context, addresses string) (string, error) {
	// 1. Get all interface addresses into a map of ip -> full address string
	allInterfaceAddrs := make(map[string]string)
	ifaces, err := net.Interfaces()
	if err != nil {
		return "", err
	}
	for _, i := range ifaces {
		addrs, err := i.Addrs()
		if err != nil {
			logWarningS(ctx, "failed to get addresses for interface", "interface", i.Name, "error", err)
			continue
		}
		for _, addr := range addrs {
			var ip net.IP
			switch v := addr.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			if ip != nil {
				allInterfaceAddrs[ip.String()] = addr.String()
			}
		}
	}

	// 2. Iterate through input addresses and build result
	inputAddrs := strings.Split(addresses, ",")
	foundAddresses := make([]string, 0, len(inputAddrs))
	for _, addrStr := range inputAddrs {
		ipStr := strings.Split(addrStr, "/")[0]
		ip := net.ParseIP(ipStr)
		if ip == nil {
			continue
		}

		fullAddr, found := allInterfaceAddrs[ip.String()]
		if !found {
			continue
		}
		foundAddresses = append(foundAddresses, fullAddr)
	}

	return strings.Join(foundAddresses, ","), nil
}
