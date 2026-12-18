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

package engine

import (
	"testing"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/require"
)

// newSwitchFabricDevice builds an 8-GPU GB200-like device whose 18 links are
// produced by switch-link auto-expansion (the same path the shipped gb200
// profile uses), and returns device 0.
func newSwitchFabricDevice(t *testing.T) *ConfigurableDevice {
	t.Helper()
	yaml := &YAMLConfig{
		System: SystemConfig{DriverVersion: "560.35.03", NumDevices: 8},
		NVLink: &NVLinkConfig{
			Version:              5,
			LinksPerGPU:          18,
			BandwidthPerLinkMbps: 53000,
			Switches: []NVSwitchConfig{
				{BDF: "0000:01:00.0"},
				{BDF: "0000:02:00.0"},
				{BDF: "0000:03:00.0"},
				{BDF: "0000:04:00.0"},
			},
		},
	}
	cfg := &Config{NumDevices: 8, DriverVersion: "560.35.03", YAMLConfig: yaml}
	e := NewEngine(cfg)
	ret := e.Init()
	require.Equal(t, nvml.SUCCESS, ret, "engine init: %v", ret)
	t.Cleanup(func() { _ = e.Shutdown() })

	handle, _ := e.DeviceGetHandleByIndex(0)
	cd, ok := e.LookupDevice(handle).(*ConfigurableDevice)
	require.True(t, ok, "expected ConfigurableDevice")
	return cd
}

// TestGetNvLinkFieldValue_SwitchFabric is the regression guard for the empty
// `nvidia-smi nvlink -s/-c/-e` output: nvidia-smi reads LINK_COUNT first and
// prints nothing if it is unset/NOT_SUPPORTED. Every link must therefore
// report a count and per-link facts off the auto-expanded fabric.
func TestGetNvLinkFieldValue_SwitchFabric(t *testing.T) {
	cd := newSwitchFabricDevice(t)

	t.Run("link_count", func(t *testing.T) {
		vt, val, ret := cd.GetNvLinkFieldValue(fiNvlinkLinkCount, 0)
		require.Equal(t, nvml.SUCCESS, ret, "LINK_COUNT = (type=%d,val=%d,ret=%v), want (Uint,18,SUCCESS)", vt, val, ret)
		require.Equal(t, FieldValueUint, vt, "LINK_COUNT = (type=%d,val=%d,ret=%v), want (Uint,18,SUCCESS)", vt, val, ret)
		require.Equal(t, uint64(18), val, "LINK_COUNT = (type=%d,val=%d,ret=%v), want (Uint,18,SUCCESS)", vt, val, ret)
	})

	t.Run("state_active", func(t *testing.T) {
		_, val, ret := cd.GetNvLinkFieldValue(fiNvlinkGetState, 0)
		require.Equal(t, nvml.SUCCESS, ret, "GET_STATE(link0) = (val=%d,ret=%v), want (1,SUCCESS)", val, ret)
		require.Equal(t, uint64(1), val, "GET_STATE(link0) = (val=%d,ret=%v), want (1,SUCCESS)", val, ret)
	})

	t.Run("state_out_of_range_invalid_argument", func(t *testing.T) {
		vt, _, ret := cd.GetNvLinkFieldValue(fiNvlinkGetState, 99)
		require.Equal(t, nvml.ERROR_INVALID_ARGUMENT, ret, "GET_STATE(link99) = (type=%d,ret=%v), want (Unsupported,INVALID_ARGUMENT)", vt, ret)
		require.Equal(t, FieldValueUnsupported, vt, "GET_STATE(link99) = (type=%d,ret=%v), want (Unsupported,INVALID_ARGUMENT)", vt, ret)
	})

	t.Run("version", func(t *testing.T) {
		_, val, ret := cd.GetNvLinkFieldValue(fiNvlinkGetVersion, 0)
		require.Equal(t, nvml.SUCCESS, ret, "GET_VERSION(link0) = (val=%d,ret=%v), want (5,SUCCESS)", val, ret)
		require.Equal(t, uint64(5), val, "GET_VERSION(link0) = (val=%d,ret=%v), want (5,SUCCESS)", val, ret)
	})

	t.Run("speed_mbps", func(t *testing.T) {
		// 53000 Mbps/link -> 53000 * 1e6 bytes/s / 1e6 = 53000 MB/s.
		for _, fid := range []uint32{fiNvlinkGetSpeed, fiNvlinkSpeedMbpsCommon, fiNvlinkSpeedMbpsL0} {
			vt, val, ret := cd.GetNvLinkFieldValue(fid, 0)
			require.Equal(t, nvml.SUCCESS, ret, "speed field %d = (type=%d,val=%d,ret=%v), want (Uint,53000,SUCCESS)", fid, vt, val, ret)
			require.Equal(t, FieldValueUint, vt, "speed field %d = (type=%d,val=%d,ret=%v), want (Uint,53000,SUCCESS)", fid, vt, val, ret)
			require.Equal(t, uint64(53000), val, "speed field %d = (type=%d,val=%d,ret=%v), want (Uint,53000,SUCCESS)", fid, vt, val, ret)
		}
	})

	t.Run("throughput_is_uint64", func(t *testing.T) {
		vt, _, ret := cd.GetNvLinkFieldValue(fiNvlinkThroughputDataRx, 0)
		require.Equal(t, nvml.SUCCESS, ret, "THROUGHPUT_DATA_RX = (type=%d,ret=%v), want (Uint64,SUCCESS)", vt, ret)
		require.Equal(t, FieldValueUint64, vt, "THROUGHPUT_DATA_RX = (type=%d,ret=%v), want (Uint64,SUCCESS)", vt, ret)
	})

	t.Run("unknown_field_unsupported", func(t *testing.T) {
		vt, _, ret := cd.GetNvLinkFieldValue(99999, 0)
		require.Equal(t, nvml.ERROR_NOT_SUPPORTED, ret, "unknown field = (type=%d,ret=%v), want (Unsupported,NOT_SUPPORTED)", vt, ret)
		require.Equal(t, FieldValueUnsupported, vt, "unknown field = (type=%d,ret=%v), want (Unsupported,NOT_SUPPORTED)", vt, ret)
	})

	// `nvidia-smi nvlink -e` reads the NVLink5 COUNT_* fields; each must be
	// present (SUCCESS) for an active link, else the line is omitted.
	t.Run("nvlink_e_counters_present", func(t *testing.T) {
		ullFields := []uint32{
			fiNvlinkCountXmitPackets, fiNvlinkCountXmitBytes,
			fiNvlinkCountRcvPackets, fiNvlinkCountRcvBytes,
			fiNvlinkCountMalformedPacketErrors, fiNvlinkCountBufferOverrunErrors,
			fiNvlinkCountRcvErrors, fiNvlinkCountRcvRemoteErrors,
			fiNvlinkCountRcvGeneralErrors, fiNvlinkCountLocalLinkIntegrityErrors,
			fiNvlinkCountXmitDiscards, fiNvlinkCountLinkRecoverySuccessfulEvents,
			fiNvlinkCountLinkRecoveryFailedEvents, fiNvlinkCountLinkRecoveryEvents,
			fiNvlinkCountEffectiveErrors, fiNvlinkCountSymbolErrors,
		}
		for _, fid := range ullFields {
			vt, _, ret := cd.GetNvLinkFieldValue(fid, 0)
			require.Equal(t, nvml.SUCCESS, ret, "field %d = (type=%d,ret=%v), want (Uint64,SUCCESS)", fid, vt, ret)
			require.Equal(t, FieldValueUint64, vt, "field %d = (type=%d,ret=%v), want (Uint64,SUCCESS)", fid, vt, ret)
		}
		// FEC histogram: all 16 bins present.
		for fid := uint32(fiNvlinkCountFecHistory0); fid <= fiNvlinkCountFecHistory15; fid++ {
			vt, _, ret := cd.GetNvLinkFieldValue(fid, 0)
			require.Equal(t, nvml.SUCCESS, ret, "FEC field %d = (type=%d,ret=%v), want (Uint64,SUCCESS)", fid, vt, ret)
			require.Equal(t, FieldValueUint64, vt, "FEC field %d = (type=%d,ret=%v), want (Uint64,SUCCESS)", fid, vt, ret)
		}
		// BER fields are doubles.
		for _, fid := range []uint32{fiNvlinkCountEffectiveBer, fiNvlinkCountSymbolBer} {
			vt, _, ret := cd.GetNvLinkFieldValue(fid, 0)
			require.Equal(t, nvml.SUCCESS, ret, "BER field %d = (type=%d,ret=%v), want (Double,SUCCESS)", fid, vt, ret)
			require.Equal(t, FieldValueDouble, vt, "BER field %d = (type=%d,ret=%v), want (Double,SUCCESS)", fid, vt, ret)
		}
	})

	// The packet/byte/FEC magnitudes must track the deterministic base counter:
	// bytes == packets*86, FEC bin0 == packets*107, and errors stay zero.
	t.Run("nvlink_e_counter_ratios", func(t *testing.T) {
		// Freeze the clock so the accruing base counter is identical across the
		// three reads (production reads each field independently; here we assert
		// the cross-field derivation, which requires a fixed sample point).
		fixed := cd.fabric.epoch.Add(time.Hour)
		cd.fabric.now = func() time.Time { return fixed }

		_, pkts, _ := cd.GetNvLinkFieldValue(fiNvlinkCountXmitPackets, 0)
		_, bytes, _ := cd.GetNvLinkFieldValue(fiNvlinkCountXmitBytes, 0)
		_, fec0, _ := cd.GetNvLinkFieldValue(fiNvlinkCountFecHistory0, 0)
		require.Equal(t, pkts*avgBytesPerNvlinkPacket, bytes, "bytes=%d, want packets*%d=%d", bytes, avgBytesPerNvlinkPacket, pkts*avgBytesPerNvlinkPacket)
		require.Equal(t, pkts*107, fec0, "fec0=%d, want packets*107=%d", fec0, pkts*107)
		_, errs, _ := cd.GetNvLinkFieldValue(fiNvlinkCountRcvErrors, 0)
		require.Zero(t, errs, "rcv errors=%d, want 0 (clean link)", errs)
	})
}

// TestGetNvLinkFieldValue_RemoteAndLowPower covers the fields that back
// `nvidia-smi nvlink -R` (remote NVLink id) and `-gLowPwrInfo` (single-lane
// power state + threshold range). On a switch fabric where switches have no
// `device_id` (GB200/GB300), every active GPU link reaches the far end at
// link 0 and reports the High Speed state.
func TestGetNvLinkFieldValue_RemoteAndLowPower(t *testing.T) {
	cd := newSwitchFabricDevice(t)

	// `topo -m` (580 binary) reads NVSWITCH_CONNECTED_LINK_COUNT per GPU to
	// detect the switch fabric; the 18 auto-expanded links all land on switches.
	t.Run("nvswitch_connected_link_count", func(t *testing.T) {
		vt, val, ret := cd.GetNvLinkFieldValue(fiNvswitchConnectedLinkCount, 0)
		require.Equal(t, nvml.SUCCESS, ret, "NVSWITCH_CONNECTED_LINK_COUNT = (type=%d,val=%d,ret=%v), want (Uint,18,SUCCESS)", vt, val, ret)
		require.Equal(t, FieldValueUint, vt, "NVSWITCH_CONNECTED_LINK_COUNT = (type=%d,val=%d,ret=%v), want (Uint,18,SUCCESS)", vt, val, ret)
		require.Equal(t, uint64(18), val, "NVSWITCH_CONNECTED_LINK_COUNT = (type=%d,val=%d,ret=%v), want (Uint,18,SUCCESS)", vt, val, ret)
	})

	t.Run("remote_nvlink_id_active", func(t *testing.T) {
		vt, val, ret := cd.GetNvLinkFieldValue(fiNvlinkRemoteNvlinkID, 0)
		require.Equal(t, nvml.SUCCESS, ret, "REMOTE_NVLINK_ID(link0) = (type=%d,val=%d,ret=%v), want (Uint,0,SUCCESS)", vt, val, ret)
		require.Equal(t, FieldValueUint, vt, "REMOTE_NVLINK_ID(link0) = (type=%d,val=%d,ret=%v), want (Uint,0,SUCCESS)", vt, val, ret)
		require.Equal(t, uint64(0), val, "REMOTE_NVLINK_ID(link0) = (type=%d,val=%d,ret=%v), want (Uint,0,SUCCESS)", vt, val, ret)
	})

	t.Run("remote_nvlink_id_every_link_zero", func(t *testing.T) {
		for link := range 18 {
			vt, val, ret := cd.GetNvLinkFieldValue(fiNvlinkRemoteNvlinkID, uint32(link))
			require.Equal(t, nvml.SUCCESS, ret, "REMOTE_NVLINK_ID(link%d) = (type=%d,val=%d,ret=%v), want (Uint,0,SUCCESS)", link, vt, val, ret)
			require.Equal(t, FieldValueUint, vt, "REMOTE_NVLINK_ID(link%d) = (type=%d,val=%d,ret=%v), want (Uint,0,SUCCESS)", link, vt, val, ret)
			require.Equal(t, uint64(0), val, "REMOTE_NVLINK_ID(link%d) = (type=%d,val=%d,ret=%v), want (Uint,0,SUCCESS)", link, vt, val, ret)
		}
	})

	t.Run("remote_nvlink_id_out_of_range", func(t *testing.T) {
		vt, _, ret := cd.GetNvLinkFieldValue(fiNvlinkRemoteNvlinkID, 99)
		require.Equal(t, nvml.ERROR_NOT_SUPPORTED, ret, "REMOTE_NVLINK_ID(link99) = (type=%d,ret=%v), want (Unsupported,NOT_SUPPORTED)", vt, ret)
		require.Equal(t, FieldValueUnsupported, vt, "REMOTE_NVLINK_ID(link99) = (type=%d,ret=%v), want (Unsupported,NOT_SUPPORTED)", vt, ret)
	})

	t.Run("low_power_per_link", func(t *testing.T) {
		_, val, ret := cd.GetNvLinkFieldValue(fiNvlinkGetPowerState, 0)
		require.Equal(t, nvml.SUCCESS, ret, "GET_POWER_STATE(link0) = (val=%d,ret=%v), want (%d,SUCCESS)", val, ret, nvlinkPowerStateHighSpeed)
		require.Equal(t, uint64(nvlinkPowerStateHighSpeed), val, "GET_POWER_STATE(link0) = (val=%d,ret=%v), want (%d,SUCCESS)", val, ret, nvlinkPowerStateHighSpeed)
		_, val, ret = cd.GetNvLinkFieldValue(fiNvlinkGetPowerThreshold, 0)
		require.Equal(t, nvml.SUCCESS, ret, "GET_POWER_THRESHOLD(link0) = (val=%d,ret=%v), want (%d,SUCCESS)", val, ret, lowPowerThresholdDefault)
		require.Equal(t, uint64(lowPowerThresholdDefault), val, "GET_POWER_THRESHOLD(link0) = (val=%d,ret=%v), want (%d,SUCCESS)", val, ret, lowPowerThresholdDefault)
	})

	t.Run("low_power_header", func(t *testing.T) {
		cases := map[uint32]uint64{
			fiNvlinkPowerThresholdUnits:     lowPowerThresholdUnit50us,
			fiNvlinkPowerThresholdMin:       lowPowerThresholdMin,
			fiNvlinkPowerThresholdMax:       lowPowerThresholdMax,
			fiNvlinkPowerThresholdSupported: nvlinkPowerThresholdEnabled,
		}
		for fid, want := range cases {
			vt, val, ret := cd.GetNvLinkFieldValue(fid, 0)
			require.Equal(t, nvml.SUCCESS, ret, "field %d = (type=%d,val=%d,ret=%v), want (Uint,%d,SUCCESS)", fid, vt, val, ret, want)
			require.Equal(t, FieldValueUint, vt, "field %d = (type=%d,val=%d,ret=%v), want (Uint,%d,SUCCESS)", fid, vt, val, ret, want)
			require.Equal(t, want, val, "field %d = (type=%d,val=%d,ret=%v), want (Uint,%d,SUCCESS)", fid, vt, val, ret, want)
		}
	})

	// `nvlink -p`/`-R`: switch-attached links report the all-0xFF "invalid"
	// remote PCI sentinel (a real GB200 shows FFFFFFFF:FF:FF.0 for every link).
	t.Run("switch_remote_pci_sentinel", func(t *testing.T) {
		pci, ret := cd.GetNvLinkRemotePciInfo(0)
		require.Equal(t, nvml.SUCCESS, ret, "GetNvLinkRemotePciInfo(0): %v", ret)
		require.Equal(t, uint32(0xFFFFFFFF), pci.Domain, "sentinel = domain=%#x bus=%#x device=%#x, want all-0xFF", pci.Domain, pci.Bus, pci.Device)
		require.Equal(t, uint32(0xFF), pci.Bus, "sentinel = domain=%#x bus=%#x device=%#x, want all-0xFF", pci.Domain, pci.Bus, pci.Device)
		require.Equal(t, uint32(0xFF), pci.Device, "sentinel = domain=%#x bus=%#x device=%#x, want all-0xFF", pci.Domain, pci.Bus, pci.Device)
		got := busIDString(pci.BusId[:])
		require.Equal(t, invalidRemotePciBusID, got, "sentinel BusId = %q, want %q", got, invalidRemotePciBusID)
	})
}

// TestGetNvLinkFieldValue_NoNVLink verifies a profile without NVLink reports a
// zero link count (SUCCESS), so nvidia-smi correctly shows no NVLinks rather
// than erroring.
func TestGetNvLinkFieldValue_NoNVLink(t *testing.T) {
	cfg := &Config{NumDevices: 1, DriverVersion: "550.0", YAMLConfig: &YAMLConfig{
		System: SystemConfig{DriverVersion: "550.0", NumDevices: 1},
	}}
	e := NewEngine(cfg)
	ret := e.Init()
	require.Equal(t, nvml.SUCCESS, ret, "engine init: %v", ret)
	t.Cleanup(func() { _ = e.Shutdown() })

	handle, _ := e.DeviceGetHandleByIndex(0)
	cd, ok := e.LookupDevice(handle).(*ConfigurableDevice)
	require.True(t, ok, "expected ConfigurableDevice")

	vt, val, ret := cd.GetNvLinkFieldValue(fiNvlinkLinkCount, 0)
	require.Equal(t, nvml.SUCCESS, ret, "LINK_COUNT (no nvlink) = (type=%d,val=%d,ret=%v), want (Uint,0,SUCCESS)", vt, val, ret)
	require.Equal(t, FieldValueUint, vt, "LINK_COUNT (no nvlink) = (type=%d,val=%d,ret=%v), want (Uint,0,SUCCESS)", vt, val, ret)
	require.Equal(t, uint64(0), val, "LINK_COUNT (no nvlink) = (type=%d,val=%d,ret=%v), want (Uint,0,SUCCESS)", vt, val, ret)

	// Low-power info must report NOT_SUPPORTED when the GPU has no NVLinks, so
	// `nvlink -gLowPwrInfo` shows nothing rather than a bogus threshold range.
	for _, fid := range []uint32{
		fiNvlinkPowerThresholdUnits, fiNvlinkPowerThresholdMin,
		fiNvlinkPowerThresholdMax, fiNvlinkPowerThresholdSupported,
		fiNvlinkGetPowerState, fiNvlinkGetPowerThreshold,
		fiNvlinkRemoteNvlinkID, fiNvswitchConnectedLinkCount,
	} {
		vt, _, ret := cd.GetNvLinkFieldValue(fid, 0)
		require.Equal(t, nvml.ERROR_NOT_SUPPORTED, ret, "field %d (no nvlink) = (type=%d,ret=%v), want (Unsupported,NOT_SUPPORTED)", fid, vt, ret)
		require.Equal(t, FieldValueUnsupported, vt, "field %d (no nvlink) = (type=%d,ret=%v), want (Unsupported,NOT_SUPPORTED)", fid, vt, ret)
	}
}

// TestGetNvLinkRemote_HGXPCISwitches verifies that when NVSwitches are on the
// node's PCI bus (DeviceID != 0, as on HGX A100/H100), GetNvLinkRemotePciInfo
// returns the switch's real BDF instead of the FFFFFFFF:FF:FF.0 sentinel and
// field 146 (fiNvlinkRemoteNvlinkID) assigns a unique per-switch port.
func TestGetNvLinkRemote_HGXPCISwitches(t *testing.T) {
	t.Parallel()
	yaml := &YAMLConfig{
		System: SystemConfig{DriverVersion: "580.95.05", NumDevices: 2},
		NVLink: &NVLinkConfig{
			Version:              4,
			LinksPerGPU:          4,
			BandwidthPerLinkMbps: 25000,
			Switches: []NVSwitchConfig{
				{BDF: "0000:05:00.0", DeviceID: 0x22A310DE},
				{BDF: "0000:06:00.0", DeviceID: 0x22A310DE},
			},
		},
	}
	e := NewEngine(&Config{NumDevices: 2, DriverVersion: "580.95.05", YAMLConfig: yaml})
	require.Equal(t, nvml.SUCCESS, e.Init())
	t.Cleanup(func() { _ = e.Shutdown() })

	type endpoint struct {
		bdf  string
		port uint64
	}
	seen := map[endpoint]bool{}
	for devIdx := range 2 {
		handle, ret := e.DeviceGetHandleByIndex(devIdx)
		require.Equal(t, nvml.SUCCESS, ret)
		cd := e.LookupDevice(handle).(*ConfigurableDevice)

		for link := range 4 {
			pci, ret := cd.GetNvLinkRemotePciInfo(link)
			require.Equal(t, nvml.SUCCESS, ret)
			bdf := busIDString(pci.BusId[:])
			require.NotEqual(t, invalidRemotePciBusID, bdf, "HGX PCI switch must not use sentinel")
			if link%2 == 0 {
				require.Equal(t, "00000000:05:00.0", bdf)
				require.Equal(t, "0000:05:00.0", busIDString(pci.BusIdLegacy[:]))
			} else {
				require.Equal(t, "00000000:06:00.0", bdf)
				require.Equal(t, "0000:06:00.0", busIDString(pci.BusIdLegacy[:]))
			}

			vt, port, ret := cd.GetNvLinkFieldValue(fiNvlinkRemoteNvlinkID, uint32(link))
			require.Equal(t, nvml.SUCCESS, ret)
			require.Equal(t, FieldValueUint, vt)

			ep := endpoint{bdf: bdf, port: port}
			require.False(t, seen[ep], "duplicate switch endpoint %+v", ep)
			seen[ep] = true
		}
	}
	require.Len(t, seen, 8)
}

func TestGetNvLinkFieldValue_ExplicitRemotePort(t *testing.T) {
	t.Parallel()
	port := 27
	yaml := &YAMLConfig{
		System: SystemConfig{DriverVersion: "580.95.05", NumDevices: 1},
		NVLink: &NVLinkConfig{
			Version:     3,
			LinksPerGPU: 1,
			Switches:    []NVSwitchConfig{{BDF: "0000:01:00.0", DeviceID: 0x1AF110DE}},
			DeviceLinks: []DeviceLinksConfig{{
				Index: 0,
				Links: []NVLinkLinkConfig{{
					Link:             0,
					State:            "active",
					RemoteDeviceType: "switch",
					RemotePCIBusID:   "0000:01:00.0",
					RemotePort:       &port,
				}},
			}},
		},
	}
	e := NewEngine(&Config{NumDevices: 1, DriverVersion: "580.95.05", YAMLConfig: yaml})
	require.Equal(t, nvml.SUCCESS, e.Init())
	t.Cleanup(func() { _ = e.Shutdown() })

	handle, _ := e.DeviceGetHandleByIndex(0)
	cd := e.LookupDevice(handle).(*ConfigurableDevice)
	vt, val, ret := cd.GetNvLinkFieldValue(fiNvlinkRemoteNvlinkID, 0)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, FieldValueUint, vt)
	require.Equal(t, uint64(27), val)
}

func TestGetNvLinkFieldValue_ExplicitRemotePortSkipsAutoExpandedCollision(t *testing.T) {
	t.Parallel()
	port := 0
	yaml := &YAMLConfig{
		System: SystemConfig{DriverVersion: "580.95.05", NumDevices: 2},
		NVLink: &NVLinkConfig{
			Version:     3,
			LinksPerGPU: 1,
			Switches:    []NVSwitchConfig{{BDF: "0000:01:00.0", DeviceID: 0x1AF110DE}},
			DeviceLinks: []DeviceLinksConfig{{
				Index: 0,
				Links: []NVLinkLinkConfig{{
					Link:             0,
					State:            "active",
					RemoteDeviceType: "switch",
					RemotePCIBusID:   "0000:01:00.0",
					RemotePort:       &port,
				}},
			}},
		},
	}
	e := NewEngine(&Config{NumDevices: 2, DriverVersion: "580.95.05", YAMLConfig: yaml})
	require.Equal(t, nvml.SUCCESS, e.Init())
	t.Cleanup(func() { _ = e.Shutdown() })

	h0, ret := e.DeviceGetHandleByIndex(0)
	require.Equal(t, nvml.SUCCESS, ret)
	cd0 := e.LookupDevice(h0).(*ConfigurableDevice)
	vt, port0, ret := cd0.GetNvLinkFieldValue(fiNvlinkRemoteNvlinkID, 0)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, FieldValueUint, vt)
	require.Equal(t, uint64(0), port0)

	h1, ret := e.DeviceGetHandleByIndex(1)
	require.Equal(t, nvml.SUCCESS, ret)
	cd1 := e.LookupDevice(h1).(*ConfigurableDevice)
	vt, port1, ret := cd1.GetNvLinkFieldValue(fiNvlinkRemoteNvlinkID, 0)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, FieldValueUint, vt)
	require.Equal(t, uint64(1), port1)
}

func TestGetNvLinkFieldValue_RemotePortOutOfRangeWarns(t *testing.T) {
	t.Parallel()
	negPort := -1
	yaml := &YAMLConfig{
		System: SystemConfig{DriverVersion: "580.95.05", NumDevices: 1},
		NVLink: &NVLinkConfig{
			Version:     3,
			LinksPerGPU: 1,
			Switches:    []NVSwitchConfig{{BDF: "0000:01:00.0", DeviceID: 0x1AF110DE}},
			DeviceLinks: []DeviceLinksConfig{{
				Index: 0,
				Links: []NVLinkLinkConfig{{
					Link:             0,
					State:            "active",
					RemoteDeviceType: "switch",
					RemotePCIBusID:   "0000:01:00.0",
					RemotePort:       &negPort,
				}},
			}},
		},
	}
	e := NewEngine(&Config{NumDevices: 1, DriverVersion: "580.95.05", YAMLConfig: yaml})
	require.Equal(t, nvml.SUCCESS, e.Init())
	t.Cleanup(func() { _ = e.Shutdown() })

	handle, _ := e.DeviceGetHandleByIndex(0)
	cd := e.LookupDevice(handle).(*ConfigurableDevice)
	require.NotEmpty(t, cd.fabric.warnings)
	require.Contains(t, cd.fabric.warnings[0], "remote_port -1 out of uint32 range")

	vt, val, ret := cd.GetNvLinkFieldValue(fiNvlinkRemoteNvlinkID, 0)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, FieldValueUint, vt)
	require.Equal(t, uint64(0), val)
}

func TestGetNvLinkFieldValue_LinkCountIncludesInactiveLinks(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name          string
		driverVersion string
		linksPerGPU   int
		links         []NVLinkLinkConfig
		wantCount     uint64
	}{
		{
			name:          "one inactive link among declared links",
			driverVersion: "580.95.05",
			linksPerGPU:   4,
			links: []NVLinkLinkConfig{
				{Link: 0, State: "active", RemoteDeviceType: "switch", RemotePCIBusID: "0000:01:00.0"},
				{Link: 1, State: "active", RemoteDeviceType: "switch", RemotePCIBusID: "0000:01:00.0"},
				{Link: 2, State: "inactive", RemoteDeviceType: "switch", RemotePCIBusID: "0000:01:00.0"},
				{Link: 3, State: "active", RemoteDeviceType: "switch", RemotePCIBusID: "0000:01:00.0"},
			},
			wantCount: 4,
		},
		{
			name:          "all links inactive",
			driverVersion: "580.95.05",
			linksPerGPU:   4,
			links: []NVLinkLinkConfig{
				{Link: 0, State: "inactive", RemoteDeviceType: "switch", RemotePCIBusID: "0000:01:00.0"},
				{Link: 1, State: "inactive", RemoteDeviceType: "switch", RemotePCIBusID: "0000:01:00.0"},
				{Link: 2, State: "inactive", RemoteDeviceType: "switch", RemotePCIBusID: "0000:01:00.0"},
				{Link: 3, State: "inactive", RemoteDeviceType: "switch", RemotePCIBusID: "0000:01:00.0"},
			},
			wantCount: 4,
		},
		{
			name:          "hand-authored links with a gap without links_per_gpu",
			driverVersion: "580.95.05",
			linksPerGPU:   0,
			links: []NVLinkLinkConfig{
				{Link: 0, State: "active", RemoteDeviceType: "switch", RemotePCIBusID: "0000:01:00.0"},
				{Link: 1, State: "inactive", RemoteDeviceType: "switch", RemotePCIBusID: "0000:01:00.0"},
				{Link: 3, State: "active", RemoteDeviceType: "switch", RemotePCIBusID: "0000:01:00.0"},
			},
			wantCount: 4,
		},
		{
			name:          "links_per_gpu capped at driver link bound",
			driverVersion: "580.95.05",
			linksPerGPU:   36,
			wantCount:     18,
		},
		{
			name:          "declared links_per_gpu without resolved links (b200-style)",
			driverVersion: "580.95.05",
			linksPerGPU:   18,
			wantCount:     18,
		},
		{
			name:          "negative links_per_gpu clamped to zero",
			driverVersion: "580.95.05",
			linksPerGPU:   -5,
			wantCount:     0,
		},
		{
			name:          "negative links_per_gpu still counts resolved links",
			driverVersion: "580.95.05",
			linksPerGPU:   -5,
			links: []NVLinkLinkConfig{
				{Link: 0, State: "inactive", RemoteDeviceType: "switch", RemotePCIBusID: "0000:01:00.0"},
			},
			wantCount: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			yaml := &YAMLConfig{
				System: SystemConfig{DriverVersion: tc.driverVersion, NumDevices: 1},
				NVLink: &NVLinkConfig{
					Version:     4,
					LinksPerGPU: tc.linksPerGPU,
					Switches:    []NVSwitchConfig{{BDF: "0000:01:00.0"}},
					DeviceLinks: []DeviceLinksConfig{{
						Index: 0,
						Links: tc.links,
					}},
				},
			}
			e := NewEngine(&Config{NumDevices: 1, DriverVersion: tc.driverVersion, YAMLConfig: yaml})
			require.Equal(t, nvml.SUCCESS, e.Init())
			t.Cleanup(func() { _ = e.Shutdown() })

			handle, ret := e.DeviceGetHandleByIndex(0)
			require.Equal(t, nvml.SUCCESS, ret)
			cd, ok := e.LookupDevice(handle).(*ConfigurableDevice)
			require.True(t, ok, "expected ConfigurableDevice")

			vt, val, ret := cd.GetNvLinkFieldValue(fiNvlinkLinkCount, 0)
			require.Equal(t, nvml.SUCCESS, ret)
			require.Equal(t, FieldValueUint, vt)
			require.Equal(t, tc.wantCount, val)
			require.Equal(t, 0, cd.fabric.BoardLinkCount(-1))
			require.Equal(t, 0, cd.fabric.BoardLinkCount(99))
		})
	}

	require.Equal(t, 0, (*NodeFabric)(nil).BoardLinkCount(0))
}
