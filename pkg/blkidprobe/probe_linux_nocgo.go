//go:build linux && !cgo

package blkidprobe

// LookupValue is unavailable without cgo/libblkid support.
func LookupValue(devicePath string, tag string) (string, error) {
	return "", ErrUnsupported
}
