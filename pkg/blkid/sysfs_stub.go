// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

//go:build !linux

package blkid

import "context"

// to check this stub, run:
// grep "^func " pkg/blkid/sysfs.go pkg/blkid/sysfs_stub.go | cut -d : -f 2 | sort | uniq -c

func readSysfsFile(path string) string {
	return ""
}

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

func GetDeviceSize(deviceName string) uint64 {
	return 0
}

func getDeviceMultiQueue(deviceName string) uint16 {
	return 0
}

func getDeviceModel(deviceName string) string {
	return ""
}

func GetDeviceLogicalSectorSize(deviceName string) uint16 {
	return 0
}

func ProcessAllDevices(ctx context.Context) ([]DeviceInfo, error) {
	return nil, ErrUnsupported
}

func ProcessDependencies(ctx context.Context, parentName string) []DeviceInfo {
	return processDependencies(ctx, parentName, make(map[string]struct{}))
}

func processDependencies(ctx context.Context, parentName string, processed map[string]struct{}) []DeviceInfo {
	return nil
}

func getDeviceTransportAddress(deviceName string) string {
	return ""
}

func getMDDeviceUUID(ctx context.Context, mdDeviceName string) string {
	return ""
}

func getMDDeviceState(deviceName string, holders []string) string {
	return ""
}

func getMDMemberSlot(deviceName string, holders []string) int {
	return -1
}

func getMDMemberStripe(deviceName string, holders []string) int {
	return -1
}

func mdArrayGeometryFromDir(mdDir string) (int, int, bool) {
	return 0, 0, false
}

func getMDDeviceAction(mdDeviceName string) string {
	return ""
}

func getMDDeviceMembers(mdDeviceName string) map[string]string {
	mdMembers := make(map[string]string)
	return mdMembers
}

func readSymlinkDir(dirPath string, includeHidden bool) []string {
	return []string{}
}

func GetDeviceHolders(deviceName string, includeHidden bool) []string {
	return []string{}
}

func getDeviceDependencies(deviceName string, includeHidden bool) []string {
	return []string{}
}

func getDeviceInfo(ctx context.Context, deviceName string, parentName string) DeviceInfo {
	return DeviceInfo{}
}

// readMDSuperblockRegion is unsupported off Linux.
func readMDSuperblockRegion(context.Context, string) ([]byte, error) {
	return nil, ErrUnsupported
}
