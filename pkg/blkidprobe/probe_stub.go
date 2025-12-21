//go:build !linux || !cgo

package blkidprobe

import (
	"errors"
	"fmt"
)

// ErrTagNotFound matches the linux+cgo implementation for callers that compare errors.
var ErrTagNotFound = errors.New("blkid tag not found")

// LookupValue is unsupported without linux+cgo.
func LookupValue(devPath string, tag string) (string, error) {
	return "", fmt.Errorf("blkidprobe unsupported on this platform/build (dev=%q tag=%q)", devPath, tag)
}
