//go:build !linux

package blkidprobe

func LookupValue(devicePath string, tag string) (string, error) {
	return "", ErrUnsupported
}

func getDeviceTransport(name string) string {
	return ""
}

func GetDeviceType(name string) string {
	return ""
}

func getDMDeviceType(name string) string {
	return ""
}

func getMDDeviceType(name string) string {
	return ""
}

func getSCSIDeviceType(name string) string {
	return ""
}

func ProcessAllDevices() ([]DeviceInfo, error) {
	return nil, ErrUnsupported
}

func ProcessDependencies(name string) []DeviceInfo {
	return nil
}

func getDeviceInfo(name string, parentName string) DeviceInfo {
	return DeviceInfo{}
}
