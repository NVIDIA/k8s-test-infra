// Copyright (c) 2026, NVIDIA CORPORATION.  All rights reserved.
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

// Layout tests for the NVLink bandwidth-mode structs the bridge writes into.
//
// Go forbids cgo in test files for a package that contains //export
// directives, so these cannot read C.sizeof_* directly. The expected sizes are
// instead derived field-by-field from nvml_types.h (accounting for natural
// alignment) and checked against the go-nvml structs. This guards the go-nvml
// side only: it catches an upstream bump that changes a layout out from under
// us, which is far cheaper than discovering the drift as garbage in a caller's
// buffer.
//
// The C side is guarded separately, by _Static_assert on both sizeof and
// offsetof in nvml_types.h. Those live there rather than here precisely
// because this file cannot see the C structs, and offsets are asserted as well
// as sizes because neither a field reorder nor a one-element array change
// alters sizeof once padding is accounted for.

package main

import (
	"testing"
	"unsafe"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/require"
)

// Expected byte sizes derived from nvml_types.h. Update in lockstep with any
// C struct change.
//
//	SupportedBwModes: version(4) + bwModes[23] + totalBwModes(1) = 28
//	GetBwMode:        version(4) + bIsBest(4) + bwMode(1) + 3 pad = 12
//	SetBwMode:        version(4) + bSetBest(4) + bwMode(1) + 3 pad = 12
//	NvLinkInfo_v1:    version(4) + isNvleEnabled(4) = 8
//	NvLinkPowerThres: lowPwrThreshold(4) = 4
//
// The firmware chain behind NvLinkInfo_v2 is pinned too, because v2's size is
// what nvmlDeviceGetNvLinkInfo's accepted version tag is built from — a drift
// there would silently start rejecting real callers:
//
//	NvlinkFirmwareVersion: ucodeType(1) + 3 pad + major/minor/subMinor(12) = 16
//	NvlinkFirmwareInfo:    firmwareVersion[100](1600) + numValidEntries(4) = 1604
//	NvLinkInfo_v2:         version(4) + isNvleEnabled(4) + firmwareInfo(1604) = 1612
//
// The Rubin async setter and telemetry batch carry no version field, so their
// layout is the only thing that ties a caller's buffer to what the bridge
// writes:
//
//	SetBwModeAsync_v1:     bSetBest(4) + bwMode(4) + asyncPollTimeoutMs(4) = 12
//	TelemetrySample_v1:    linkId/sampleType/sampleCount(12) + 4 pad + samples(8) + nvmlReturn(4) + 4 pad = 32
//	TelemetrySamples_v1:   telemetryCount(4) + 4 pad + telemetrySamples(8) = 16
//
// The NVLE structs carry no version field either:
//
//	NvLinkInfo_v3:                isNvleEnabled(4) + firmwareInfo(1604) + isNvleReady(4) = 1612
//	NvlinkGetRemapTableInfo_v1:   alid(4) + 2 x 4096 x 4 + remapTabSize(4) = 32776
//	NvlinkSetNvleReady_v1:        bNvleReady(1) = 1
//	NvlinkLockRemapTable_v1:      bRemapTableLocked(1) + bRemapTableLockDisabled(1) = 2
//	NvlinkNvlePrivateInfo_v1:     data(256) + size(4) = 260
//	NvlinkSetupNvleEncryptionKey: key(32) + 2 ALIDs(8) + 2 x private info(260) = 560
const (
	expectedNvlinkSupportedBwModesSize uintptr = 28
	expectedNvlinkGetBwModeSize        uintptr = 12
	expectedNvlinkSetBwModeSize        uintptr = 12
	expectedNvLinkInfoV1Size           uintptr = 8
	expectedNvLinkInfoV2Size           uintptr = 1612
	expectedNvlinkFirmwareVersionSize  uintptr = 16
	expectedNvlinkFirmwareInfoSize     uintptr = 1604
	expectedNvLinkPowerThresSize       uintptr = 4
	expectedNvlinkSetBwModeAsyncSize   uintptr = 12
	expectedNvlinkTelemetrySampleSize  uintptr = 32
	expectedNvlinkTelemetrySamplesSize uintptr = 16
	expectedNvLinkInfoV3Size           uintptr = 1612
	expectedNvlinkRemapTableInfoSize   uintptr = 32776
	expectedNvlinkSetNvleReadySize     uintptr = 1
	expectedNvlinkLockRemapTableSize   uintptr = 2
	expectedNvlinkNvlePrivateInfoSize  uintptr = 260
	expectedNvlinkSetupNvleKeySize     uintptr = 560
)

func TestNvlinkBwModeStructLayouts(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		goSize   uintptr
		expected uintptr
	}{
		{"NvlinkSupportedBwModes", unsafe.Sizeof(nvml.NvlinkSupportedBwModes{}), expectedNvlinkSupportedBwModesSize},
		{"NvlinkGetBwMode", unsafe.Sizeof(nvml.NvlinkGetBwMode{}), expectedNvlinkGetBwModeSize},
		{"NvlinkSetBwMode", unsafe.Sizeof(nvml.NvlinkSetBwMode{}), expectedNvlinkSetBwModeSize},
		{"NvLinkInfo_v1", unsafe.Sizeof(nvml.NvLinkInfo_v1{}), expectedNvLinkInfoV1Size},
		{"NvLinkInfo_v2", unsafe.Sizeof(nvml.NvLinkInfo_v2{}), expectedNvLinkInfoV2Size},
		{"NvlinkFirmwareVersion", unsafe.Sizeof(nvml.NvlinkFirmwareVersion{}), expectedNvlinkFirmwareVersionSize},
		{"NvlinkFirmwareInfo", unsafe.Sizeof(nvml.NvlinkFirmwareInfo{}), expectedNvlinkFirmwareInfoSize},
		{"NvLinkPowerThres", unsafe.Sizeof(nvml.NvLinkPowerThres{}), expectedNvLinkPowerThresSize},
		{"NvlinkSetBwModeAsync_v1", unsafe.Sizeof(nvml.NvlinkSetBwModeAsync_v1{}), expectedNvlinkSetBwModeAsyncSize},
		{"NvlinkTelemetrySample_v1", unsafe.Sizeof(nvml.NvlinkTelemetrySample_v1{}), expectedNvlinkTelemetrySampleSize},
		{"NvlinkTelemetrySamples_v1", unsafe.Sizeof(nvml.NvlinkTelemetrySamples_v1{}), expectedNvlinkTelemetrySamplesSize},
		{"NvLinkInfo_v3", unsafe.Sizeof(nvml.NvLinkInfo_v3{}), expectedNvLinkInfoV3Size},
		{"NvlinkGetRemapTableInfo_v1", unsafe.Sizeof(nvml.NvlinkGetRemapTableInfo_v1{}), expectedNvlinkRemapTableInfoSize},
		{"NvlinkSetNvleReady_v1", unsafe.Sizeof(nvml.NvlinkSetNvleReady_v1{}), expectedNvlinkSetNvleReadySize},
		{"NvlinkLockRemapTable_v1", unsafe.Sizeof(nvml.NvlinkLockRemapTable_v1{}), expectedNvlinkLockRemapTableSize},
		{"NvlinkNvlePrivateInfo_v1", unsafe.Sizeof(nvml.NvlinkNvlePrivateInfo_v1{}), expectedNvlinkNvlePrivateInfoSize},
		{"NvlinkSetupNvleEncryptionKey_v1", unsafe.Sizeof(nvml.NvlinkSetupNvleEncryptionKey_v1{}), expectedNvlinkSetupNvleKeySize},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.expected, tc.goSize,
				"go-nvml %s size diverged from the C layout in nvml_types.h", tc.name)
		})
	}
}

// TestNvlinkSupportedBwModesArrayBound pins the array bound against the
// upstream NVML_NVLINK_TOTAL_SUPPORTED_BW_MODES of 23. The mock only ever
// fills the first few entries, but the struct the caller allocates is sized by
// this constant, so a mismatch would overrun.
func TestNvlinkSupportedBwModesArrayBound(t *testing.T) {
	t.Parallel()

	var modes nvml.NvlinkSupportedBwModes
	require.Len(t, modes.BwModes, 23, "NVML_NVLINK_TOTAL_SUPPORTED_BW_MODES")
}

// TestNvlinkTelemetrySampleOffsets pins the two fields the bridge writes
// through a pointer the caller owns; a shift past the padding would leave the
// size unchanged and land the per-slot status inside the samples pointer.
func TestNvlinkTelemetrySampleOffsets(t *testing.T) {
	t.Parallel()

	var s nvml.NvlinkTelemetrySample_v1
	require.Equal(t, uintptr(16), unsafe.Offsetof(s.Samples), "samples offset")
	require.Equal(t, uintptr(24), unsafe.Offsetof(s.NvmlReturn), "nvmlReturn offset")
}
