package csi //nolint:testpackage // it tests internal functions

import (
	"reflect"
	"testing"
)

func TestParseSelectedBlockDevicesLabelValue(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name                           string
		selectedBlockDevicesLabelValue string
		wantDeviceNames                []string
	}{
		{
			name:                           "empty",
			selectedBlockDevicesLabelValue: "",
			wantDeviceNames:                []string{},
		},
		{
			name:                           "whitespace_only",
			selectedBlockDevicesLabelValue: "   ",
			wantDeviceNames:                []string{},
		},
		{
			name:                           "single_device",
			selectedBlockDevicesLabelValue: "nvme0n1",
			wantDeviceNames:                []string{"nvme0n1"},
		},
		{
			name:                           "trim_spaces",
			selectedBlockDevicesLabelValue: " nvme0n1 , sda ",
			wantDeviceNames:                []string{"nvme0n1", "sda"},
		},
		{
			name:                           "extra_commas",
			selectedBlockDevicesLabelValue: ",nvme0n1,,sda,",
			wantDeviceNames:                []string{"nvme0n1", "sda"},
		},
		{
			name:                           "keeps_order",
			selectedBlockDevicesLabelValue: "sda,nvme0n1",
			wantDeviceNames:                []string{"sda", "nvme0n1"},
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			gotDeviceNames := parseSelectedBlockDevicesLabelValue(testCase.selectedBlockDevicesLabelValue)
			if !reflect.DeepEqual(gotDeviceNames, testCase.wantDeviceNames) {
				t.Fatalf("parseSelectedBlockDevicesLabelValue(%q)=%v, want %v", testCase.selectedBlockDevicesLabelValue, gotDeviceNames, testCase.wantDeviceNames)
			}
		})
	}
}
