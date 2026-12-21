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

func IsMDArrayName(name string) bool {
	return false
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
	return processDependencies(ctx, newScanState(), parentName)
}

func processDependencies(ctx context.Context, scan *scanState, parentName string) []DeviceInfo {
	return nil
}

func getDeviceTransportAddress(deviceName string) string {
	return ""
}

func getControllerTransports(deviceDir string) []string {
	return nil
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

func getSysfsColumn(deviceName string, holders []string) int {
	return -1
}

func mdArrayGeometryFromDir(mdDir string) (int, int, bool) {
	return 0, 0, false
}

func GetMDDeviceAction(mdDeviceName string) string {
	return ""
}

func GetMDDeviceSyncedPercent(mdDeviceName string) float64 {
	return 0
}

func MDDeviceMembersFromDir(mdDir string) (map[string]string, map[string]int) {
	return map[string]string{}, map[string]int{}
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

func getDeviceInfo(ctx context.Context, scan *scanState, deviceName string, parentName string) DeviceInfo {
	return DeviceInfo{}
}

// readMediaRegion is unsupported off Linux.
func readMediaRegion(context.Context, string, int64, int) ([]byte, error) {
	return nil, ErrUnsupported
}

func IsMDDeviceProvenNotBroken(_ context.Context, _ string) bool { return false }

func SettleMDDeviceState(_ context.Context, _ string) string { return "" }
