// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

//go:build !linux

package blkid

// to check this stub, run:
// grep "^func " pkg/blkid/sysfs.go pkg/blkid/sysfs_stub.go | cut -d : -f 2 | sort | uniq -c

func getDeviceTransport(deviceName string) string {
	return ""
}

func GetDeviceType(deviceName string) string {
	return ""
}

func getDMDeviceType(deviceName string) string {
	return ""
}

func getMDDeviceType(deviceName string) string {
	return ""
}

func getSCSIDeviceType(deviceName string) string {
	return ""
}

func getDeviceSerial(deviceName string) string {
	return ""
}

func getDeviceMajMin(deviceName string) string {
	return ""
}

func getNVMEoFNamespaceID(deviceName string) uint32 {
	return 0
}

func getNVMEoFGlobalID(deviceName string) string {
	return ""
}

func getNVMEoFQualifiedName(deviceName string) string {
	return ""
}

func isHidden(deviceName string) bool {
	return false
}

func getDeviceSize(deviceName string) uint64 {
	return 0
}

func getDeviceMultiQueue(deviceName string) uint16 {
	return 0
}

func getDeviceModel(deviceName string) string {
	return ""
}

func getDeviceLogicalSectorSize(deviceName string) uint16 {
	return 0
}

func ProcessAllDevices() ([]DeviceInfo, error) {
	return nil, ErrUnsupported
}

func ProcessDependencies(parentName string) []DeviceInfo {
	return nil
}

func getDeviceTransportAddress(deviceName string) string {
	return ""
}

func getMDDeviceUUID(mdDeviceName string) string {
	return ""
}

func getMDDeviceState(mdDeviceName string) string {
	return ""
}

func GetDeviceHolders(deviceName string) []string {
	return nil
}

func getDeviceInfo(deviceName string, parentName string) DeviceInfo {
	return DeviceInfo{}
}
