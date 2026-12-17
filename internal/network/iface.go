// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package network

import (
	"context"
	"encoding/json"
	"net"
	"os/exec"
	"strings"

	"k8s.io/klog/v2"

	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

func GetRDMAAddresses(ctx context.Context) ([]string, error) {
	interfaces, err := GetRDMAInterfaces(ctx)
	if err != nil {
		return nil, err
	}

	allIps := make([]string, 0, len(interfaces))
	for _, iface := range interfaces {
		ifaceIps, err := GetInterfaceAddresses(iface)
		if err != nil {
			return allIps, err
		}
		allIps = append(allIps, ifaceIps...)
	}

	return allIps, nil
}

func GetRDMAInterfaces(ctx context.Context) ([]string, error) {
	output, err := exec.CommandContext(ctx, "rdma", "--json", "link", "show").CombinedOutput()
	if err != nil {
		// rdma tooling or the kernel netlink subsystem may be unavailable on this node.
		// RDMA is optional, so treat invocation failure the same as "no RDMA interfaces".
		csilog.LogWarningS(ctx, "rdma link show failed; assuming no RDMA interfaces",
			"error", err, "output", strings.TrimSpace(string(output)))

		return nil, nil
	}

	return parseRDMALinksJSON(output)
}

func parseRDMALinksJSON(output []byte) ([]string, error) {
	var links []struct {
		State         string `json:"state"`
		PhysicalState string `json:"physical_state"` //nolint:tagliatelle // rdma output is physical_state
		NetDev        string `json:"netdev"`
	}
	err := json.Unmarshal(output, &links)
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
		// An InfiniBand port, an EFA device or a netdev in another network
		// namespace lists no netdev: there is no interface to read addresses of.
		if link.NetDev == "" {
			continue
		}
		interfaces = append(interfaces, link.NetDev)
	}

	return interfaces, nil
}

func GetInterfaceAddresses(ifaceName string) ([]string, error) {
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
		default:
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

// GetInterfaceAddressesWithMask takes a comma-separated list of IP addresses,
// finds the interfaces they are assigned to, and returns a comma-separated list
// of those addresses with their network masks.
func GetInterfaceAddressesWithMask(ctx context.Context, addresses string) (string, error) {
	// 1. Get all interface addresses into a map of ip -> full address string
	allInterfaceAddrs := make(map[string]string)
	ifaces, err := net.Interfaces()
	if err != nil {
		return "", err
	}
	for _, i := range ifaces {
		addrs, err := i.Addrs()
		if err != nil {
			klog.InfoS("failed to get addresses for interface", "severity", "WARNING", "interface", i.Name, "error", err)
			continue
		}
		for _, addr := range addrs {
			var ip net.IP
			switch v := addr.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			default:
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
