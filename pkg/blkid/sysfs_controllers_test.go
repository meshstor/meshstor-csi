// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package blkid //nolint:testpackage // tests unexported getControllerTransports

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

const (
	// unreadableTransport marks a controller whose transport attribute cannot
	// be read: the fixture makes it a directory, so read() fails even as root.
	unreadableTransport = "<unreadable>"
	// removedController marks a link to a controller that is gone, as one
	// being removed leaves behind: nothing at its target, so no transport file.
	removedController = "<removed>"
)

// TestGetControllerTransports reads each sysfs layout a whole NVMe disk can
// have. A plain disk's device is its controller, with its own transport. A
// multipath head disk's device is the nvme-subsysN directory, which has no
// transport: the controllers are its nvme<digits> links, one per path.
//
//nolint:funlen // it is a table of sysfs layouts
func TestGetControllerTransports(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		transport   string            // the disk's own device/transport; "" for a head disk
		controllers map[string]string // controller links in the subsystem directory: name → transport
		namespaces  map[string]string // other entries of the subsystem directory: name → transport ("" for none)
		missing     bool              // no device directory at all
		want        []string
	}{
		{name: "plain PCIe disk", transport: "pcie", want: []string{"pcie"}},
		{name: "plain TCP disk", transport: "tcp", want: []string{"tcp"}},
		{
			name:        "head disk of a dual-port PCIe drive",
			controllers: map[string]string{"nvme0": "pcie", "nvme1": "pcie"},
			namespaces:  map[string]string{"nvme0n1": ""},
			want:        []string{"pcie", "pcie"},
		},
		{
			name:        "head disk with two TCP paths",
			controllers: map[string]string{"nvme3": "tcp", "nvme4": "tcp"},
			namespaces:  map[string]string{"nvme3n1": ""},
			want:        []string{"tcp", "tcp"},
		},
		{
			name:        "head disk of a single-port PCIe drive (multipath always on)",
			controllers: map[string]string{"nvme0": "pcie"},
			namespaces:  map[string]string{"nvme0n1": ""},
			want:        []string{"pcie"},
		},
		{
			name:        "head disk of an nvme-loop namespace",
			controllers: map[string]string{"nvme5": "loop"},
			want:        []string{"loop"},
		},
		{
			name:        "head disk with one PCIe and one TCP controller",
			controllers: map[string]string{"nvme0": "pcie", "nvme1": "tcp"},
			want:        []string{"pcie", "tcp"},
		},
		{
			name:        "namespace entries are not controllers",
			controllers: map[string]string{"nvme0": "pcie"},
			namespaces:  map[string]string{"nvme0n1": "tcp", "nvme0c0n1": "tcp"},
			want:        []string{"pcie"},
		},
		{
			name:       "head disk with no controller found",
			namespaces: map[string]string{"nvme0n1": ""},
			want:       nil,
		},
		{
			name:        "a link to a removed controller is not a controller",
			controllers: map[string]string{"nvme0": "pcie", "nvme1": removedController},
			want:        []string{"pcie"},
		},
		{
			name:        "head disk whose only controller link is to a removed one",
			controllers: map[string]string{"nvme0": removedController},
			want:        nil,
		},
		{
			name:        "head disk with an unreadable controller transport",
			controllers: map[string]string{"nvme0": "pcie", "nvme1": unreadableTransport},
			want:        []string{"pcie", ""},
		},
		{name: "missing device directory", missing: true, want: nil},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			deviceDir := filepath.Join(root, "device")
			if !test.missing {
				buildDeviceDir(t, root, deviceDir, test.transport, test.controllers, test.namespaces)
			}

			got := getControllerTransports(deviceDir)
			if len(got) == 0 && len(test.want) == 0 {
				return
			}
			if !slices.Equal(got, test.want) {
				t.Errorf("getControllerTransports() = %q, want %q", got, test.want)
			}
		})
	}
}

// buildDeviceDir lays out a disk's sysfs device directory under root. With a
// transport it is a controller; without one it is a subsystem directory whose
// controllers are symlinks to directories elsewhere, as in sysfs.
//
//nolint:revive // a fixture builder takes the whole layout
func buildDeviceDir(t *testing.T, root string, deviceDir string, transport string, controllers map[string]string, namespaces map[string]string) {
	t.Helper()

	mkdir(t, deviceDir)
	if transport != "" {
		writeFile(t, filepath.Join(deviceDir, "transport"), transport+"\n")

		return
	}
	writeFile(t, filepath.Join(deviceDir, "subsysnqn"), "nqn.2014-08.org.example:subsystem\n")
	for name, controllerTransport := range controllers {
		controllerDir := filepath.Join(root, "controllers", name)
		switch controllerTransport {
		case removedController:
			// nothing at the target: the link below dangles
		case unreadableTransport:
			mkdir(t, filepath.Join(controllerDir, "transport"))
		default:
			mkdir(t, controllerDir)
			writeFile(t, filepath.Join(controllerDir, "transport"), controllerTransport+"\n")
		}
		err := os.Symlink(controllerDir, filepath.Join(deviceDir, name))
		if err != nil {
			t.Fatalf("symlink controller %s: %v", name, err)
		}
	}
	for name, namespaceTransport := range namespaces {
		namespaceDir := filepath.Join(deviceDir, name)
		mkdir(t, namespaceDir)
		if namespaceTransport != "" {
			writeFile(t, filepath.Join(namespaceDir, "transport"), namespaceTransport+"\n")
		}
	}
}

func mkdir(t *testing.T, path string) {
	t.Helper()

	err := os.MkdirAll(path, 0o750)
	if err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
}

func writeFile(t *testing.T, path string, content string) {
	t.Helper()

	err := os.WriteFile(path, []byte(content), 0o600)
	if err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}
