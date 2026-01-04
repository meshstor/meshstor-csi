//go:build linux && !cgo

package blkidprobe

// LookupValue is unavailable without cgo/libblkid support.
func LookupValue(devPath string, tag string) (string, error) {
	return "", ErrUnsupported
}
