// Copyright 2026 Mykola Marzhan.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package csi

import (
	"context"
	"encoding/json"
	"net"
	"os/exec"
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
