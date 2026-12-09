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

package scrub

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/internal/capture/collect"
)

// Invented unit identifiers of a NIC function and a GPU.
const (
	nicSerial = "MT2501XZ0042"
	nicV3     = "a1b2c3d4e5f60718a1b2c3d4e5f60718"
	nicVU     = "a1b2c3d4e5f60718a1b2c3d4e5f60718a1b2c3d4e5f60718a1b2c3d4e5f60719"
	nicDSN    = 0xa1b2c3d4e5f60718
	gpuDSN    = 0x1a2b3c4d5e6f7081
)

// testVPD is a NIC function's VPD as firmware writes it: the product name,
// read-only keywords ending in the checksum and reserved bytes, the end tag,
// and the unused rest of the area.
func testVPD() []byte {
	b := []byte{vpdIDString, 24, 0}
	b = append(b, "Example ConnectX Adapter"...)
	var ro []byte
	for _, f := range [][2]string{
		{"PN", "900-9X000-0000-000"}, {"EC", "A1"}, {"V2", "900-9X000-0000-000"}, {"SN", nicSerial}, {"V3", nicV3},
		{"VA", "MLX:MN=MLNX:CSKU=V2:UUID=V3:PCI=V0:MODL=EX"}, {"V0", "PCIeGen6 x16"}, {"VU", nicVU + "MLNXS0D0F0"},
	} {
		ro = append(append(ro, f[0][0], f[0][1], byte(len(f[1]))), f[1]...)
	}
	ro = append(ro, 'R', 'V', 4, 0, 0, 0, 0)
	b = append(b, vpdRO)
	b = binary.LittleEndian.AppendUint16(b, uint16(len(ro)))
	b = append(b, ro...)
	setChecksum(b, len(b)-4)
	b = append(b, vpdEndSmall)
	return append(b, bytes.Repeat([]byte{0xff}, 16)...)
}

// testDSNAt is where testConfig's Device Serial Number capability starts:
// second in the list, after AER, as on a ConnectX, so a walker that stops at
// the first capability misses it.
const (
	testDSNAt = 0x148
	extCapAER = 0x0001
)

// testConfig is a PCIe function's config space whose extended capabilities
// are AER, then its Device Serial Number.
func testConfig(vendor, device uint16, dsn uint64) []byte {
	c := make([]byte, 4096)
	binary.LittleEndian.PutUint16(c, vendor)
	binary.LittleEndian.PutUint16(c[2:], device)
	binary.LittleEndian.PutUint32(c[extCapStart:], extCapAER|2<<16|testDSNAt<<20)
	binary.LittleEndian.PutUint32(c[testDSNAt:], extCapDSN|1<<16)
	binary.LittleEndian.PutUint64(c[testDSNAt+4:], dsn)
	return c
}

// sysfsDevice is one entry of `rdma_topo dump`, with its fields in the order
// rdma_topo writes them.
type sysfsDevice struct {
	Realpath   string              `json:"realpath"`
	Config     string              `json:"config"`
	IOMMUGroup *int                `json:"iommu_group"`
	Modalias   string              `json:"modalias"`
	NUMANode   int                 `json:"numa_node"`
	VPD        string              `json:"vpd,omitempty"`
	Subsystems map[string][]string `json:"subsystems"`
}

func encoded(t *testing.T, b []byte) string {
	t.Helper()
	s, err := collect.ZlibBase64(b)
	require.NoError(t, err)
	return s
}

// testDump is `rdma_topo dump` of a NIC function and a GPU, indented as
// Python's json.dump(indent=4) writes it.
func testDump(t *testing.T) []byte {
	t.Helper()
	group := 12
	out, err := json.MarshalIndent([]sysfsDevice{
		{
			Realpath: "/sys/devices/pci0006:00/0006:00:00.0/0006:01:00.0", Config: encoded(t, testConfig(0x15b3, 0x1023, nicDSN)),
			IOMMUGroup: &group, Modalias: "pci:v000015B3d00001023sv000015B3sd00000027bc02sc00i00", VPD: encoded(t, testVPD()),
			Subsystems: map[string][]string{"infiniband": {"mlx5_0"}, "net": {"enP6p1s0f0np0"}},
		},
		{
			Realpath: "/sys/devices/pci0008:00/0008:00:00.0/0008:06:00.0", Config: encoded(t, testConfig(0x10de, 0x2941, gpuDSN)),
			Modalias: "pci:v000010DEd00002941sv000010DEsd00002046bc03sc02i00", Subsystems: map[string][]string{},
		},
	}, "", "    ")
	require.NoError(t, err)
	return out
}

// decodedDump returns each function's decoded VPD and config space.
func decodedDump(t *testing.T, raw []byte) (vpds, configs [][]byte) {
	t.Helper()
	isDump, err := readDump(raw, func(key, _ string, b []byte) error {
		if key == dumpVPD {
			vpds = append(vpds, b)
		} else {
			configs = append(configs, b)
		}
		return nil
	})
	require.NoError(t, err)
	require.True(t, isDump)
	return vpds, configs
}

func vpdFields(t *testing.T, vpd []byte) map[string]string {
	t.Helper()
	fields := map[string]string{}
	_, ok := walkVPD(vpd, func(tag byte, key string, value []byte) []byte {
		if tag == vpdIDString {
			key = "name"
		}
		fields[key] = string(value)
		return value
	})
	require.True(t, ok)
	return fields
}

func dsn(config []byte) uint64 { return binary.LittleEndian.Uint64(config[testDSNAt+4:]) }

// The dump collect reads from sysfs when rdma_topo can't run has the same
// format, and is scrubbed the same way.
func TestRDMATopoDumpKeepsNoSerialOrUnitID(t *testing.T) {
	t.Parallel()
	for _, name := range []string{collect.RDMATopoDumpFile, collect.PCISysfsDumpFile} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			requireDumpScrubbed(t, name)
		})
	}
}

func requireDumpScrubbed(t *testing.T, name string) {
	t.Helper()
	in := testDump(t)
	vpds, _ := decodedDump(t, in)
	require.Equal(t, nicSerial, vpdFields(t, vpds[0])["SN"], "the fixture holds the serial")

	s := newScrubber(nil)
	s.learnFile(name, in)
	out, err := s.scrubFile(name, in)
	require.NoError(t, err)

	vpds, configs := decodedDump(t, out)
	require.Len(t, vpds, 1)
	require.Len(t, configs, 2)
	fields := vpdFields(t, vpds[0])
	require.Equal(t, "1650000000001", fields["SN"])
	require.Equal(t, "00000000000000000000000000000001", fields["V3"])
	require.Equal(t, "00000000000000000000000000000002MLNXS0D0F0", fields["VU"])
	for key, want := range map[string]string{"name": "Example ConnectX Adapter", "PN": "900-9X000-0000-000", "EC": "A1"} {
		require.Equal(t, want, fields[key], "%s describes the model and stays", key)
	}

	// The checksum still covers the read-only section, as firmware wrote it.
	rv := bytes.Index(vpds[0], []byte("RV\x04")) + 3
	var sum byte
	for _, c := range vpds[0][:rv+1] {
		sum += c
	}
	require.Zero(t, sum)

	require.Equal(t, uint64(0x0000000000000001), dsn(configs[0]))
	require.Equal(t, uint64(0x0000000000000002), dsn(configs[1]))

	all := string(out) + string(vpds[0]) + string(configs[0]) + string(configs[1])
	for _, id := range []string{nicSerial, nicV3, nicVU[32:]} {
		require.NotContains(t, strings.ToLower(all), id)
	}
	for _, id := range []uint64{nicDSN, gpuDSN} {
		le := binary.LittleEndian.AppendUint64(nil, id)
		require.NotContains(t, all, string(le))
		require.NotContains(t, all, hex.EncodeToString(binary.BigEndian.AppendUint64(nil, id)))
	}

	again, err := newScrubber(nil).scrubFile(name, out)
	require.NoError(t, err)
	require.Equal(t, string(out), string(again), "scrubbing the output again changes nothing")
}

// A value that doesn't change keeps its encoding: the GPU here has no
// identifier in its config space, and its entry is left byte for byte.
func TestRDMATopoDumpReencodesOnlyWhatChanged(t *testing.T) {
	t.Parallel()
	gpu := encoded(t, testConfig(0x10de, 0x2941, 0))
	in := []byte(`[{"realpath": "/sys/devices/pci0008:00/0008:00:00.0/0008:06:00.0", "config": "` + gpu + `", "modalias": "pci:v000010DEd00002941"}]`)
	out, err := newScrubber(nil).scrubFile(collect.RDMATopoDumpFile, in)
	require.NoError(t, err)
	require.Equal(t, string(in), string(out))
}

// A unit keeps one placeholder in the dump and in the text files that print
// its VPD and serial number, and a serial only the dump names is scrubbed
// from every file.
func TestRunScrubsTheDumpLikeTheTextFiles(t *testing.T) {
	t.Parallel()
	src := filepath.Join(t.TempDir(), "node-a")
	require.NoError(t, os.MkdirAll(src, 0o755))
	for name, body := range map[string]string{
		collect.RDMATopoDumpFile:     string(testDump(t)),
		"pci-vpd-fields.txt":         "== 0006:01:00.0\n[SN] Serial number: " + nicSerial + "\n[V3] Vendor specific: " + nicV3 + "\n",
		"host-lspci-mellanox-vv.txt": "\tCapabilities: [100 v1] Device Serial Number a1-b2-c3-d4-e5-f6-07-18\n",
		"kernel-log-nic-gpu.txt":     "[3.1] mlx5_core 0006:01:00.0: board " + nicSerial + "\n",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(src, name), []byte(body), 0o600))
	}
	dst := filepath.Join(t.TempDir(), "out")
	require.Equal(t, 0, run(options{out: dst}, nil, []string{src}, io.Discard))

	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(dst, "node-a", name))
		require.NoError(t, err)
		require.NotContains(t, string(b), nicSerial, name)
		return string(b)
	}
	require.Contains(t, read("pci-vpd-fields.txt"), "[SN] Serial number: 1650000000001\n[V3] Vendor specific: 00000000000000000000000000000001\n")
	require.Contains(t, read("host-lspci-mellanox-vv.txt"), "Device Serial Number 00-00-00-00-00-00-00-01")
	require.Contains(t, read("kernel-log-nic-gpu.txt"), "board 1650000000001")
	vpds, configs := decodedDump(t, []byte(read(collect.RDMATopoDumpFile)))
	require.Equal(t, "1650000000001", vpdFields(t, vpds[0])["SN"])
	require.Equal(t, "00000000000000000000000000000001", vpdFields(t, vpds[0])["V3"])
	require.Equal(t, uint64(1), dsn(configs[0]))
}

// A dump cut short can't be decoded, so it is refused rather than copied with
// its serials; rdma_topo's own error message, which holds none, is text.
func TestRDMATopoDumpThatCannotBeParsedIsRefused(t *testing.T) {
	t.Parallel()
	in := testDump(t)
	_, err := newScrubber(nil).scrubFile(collect.RDMATopoDumpFile, in[:len(in)/2])
	require.ErrorIs(t, err, errUnreadable)
	msg := "Missing required sysfs path: /sys/bus/pci/devices/0000:00:00.0/config\n"
	out, err := newScrubber(nil).scrubFile(collect.RDMATopoDumpFile, []byte(msg))
	require.NoError(t, err)
	require.Equal(t, msg, string(out))
}

// A VPD that can't be read to its end tag may hold a serial anywhere, so it is
// emptied; rdma_topo reads an empty VPD as none.
func TestUnreadableVPDIsEmptied(t *testing.T) {
	t.Parallel()
	vpd := testVPD()
	require.Empty(t, newScrubber(nil).scrubVPD(vpd[:40]))
	require.NotEmpty(t, newScrubber(nil).scrubVPD(vpd))
}

// nvmeVPD is an NVMe drive's VPD: other vendors' keywords in the read-only
// section, and an asset tag and a writable area in the read-write one. Every
// value is invented.
func nvmeVPD() []byte {
	b := []byte{vpdIDString, 16, 0}
	b = append(b, "EXAMPLE-NVME-7T6"...)
	var ro, rw []byte
	for _, f := range [][2]string{
		{"MN", "1234"}, {"SN", "EXNVSN00420042"}, {"VF", "EX123456"}, {"VP", "0123456789abcdef0123456789"}, {"TR", "EXTRACE-0042"},
	} {
		ro = append(append(ro, f[0][0], f[0][1], byte(len(f[1]))), f[1]...)
	}
	ro = append(ro, 'R', 'V', 1, 0)
	b = append(b, vpdRO)
	b = binary.LittleEndian.AppendUint16(b, uint16(len(ro)))
	b = append(b, ro...)
	setChecksum(b, len(b)-1)
	for _, f := range [][2]string{{"YA", "EXASSET-0042"}, {vpdKeyRW, "LEFTOVER-0042"}} {
		rw = append(append(rw, f[0][0], f[0][1], byte(len(f[1]))), f[1]...)
	}
	b = append(b, vpdRW)
	b = binary.LittleEndian.AppendUint16(b, uint16(len(rw)))
	b = append(b, rw...)
	return append(b, vpdEndSmall)
}

// A dump's VPD keeps what pci-vpd.txt keeps: the product name, PN, EC, MN and
// a V2 that repeats PN. SN, V3 and VU get their placeholders; every other
// value, the writable area included, is zeroed and keeps its length.
func TestDumpVPDKeepsOnlyWhatDescribesTheProduct(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		vpd    []byte
		kept   []string
		zeroed []string
		gone   []string
	}{
		"nic": {
			testVPD(), []string{"name", "PN", "EC", "V2"}, []string{"VA", "V0"},
			[]string{nicSerial, "MLX:MN=MLNX", "PCIeGen6 x16"},
		},
		"nvme": {
			nvmeVPD(), []string{"name", "MN"}, []string{"VF", "VP", "TR", "YA", vpdKeyRW},
			[]string{"EXNVSN00420042", "EX123456", "0123456789abcdef0123456789", "EXTRACE-0042", "EXASSET-0042", "LEFTOVER-0042"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			in := vpdFields(t, tc.vpd)
			out := newScrubber(nil).scrubVPD(tc.vpd)
			got := vpdFields(t, out)
			for _, k := range tc.kept {
				require.Equal(t, in[k], got[k], "%s describes the product and stays", k)
			}
			for _, k := range tc.zeroed {
				require.Equal(t, strings.Repeat("\x00", len(in[k])), got[k], "%s may name the unit", k)
			}
			require.Equal(t, "1650000000001", got["SN"])
			for _, v := range tc.gone {
				require.NotContains(t, string(out), v)
			}

			rv := bytes.Index(out, []byte("RV"))
			var sum byte
			for _, c := range out[:rv+4] {
				sum += c
			}
			require.Zero(t, sum, "the checksum still covers the read-only section")

			again := newScrubber(nil).scrubVPD(out)
			require.Equal(t, out, again, "scrubbing the output again changes nothing")
		})
	}
}

// vpdVendorSmall is a vendor-defined small resource's tag with a payload of
// three bytes: item 0xE in bits 6-3, the length in bits 2-0.
const vpdVendorSmall = 0x0e<<3 | 3

// A small resource other than the end tag keeps its tag, and its payload,
// which no rule knows, is zeroed: the VPD keeps its layout and its checksum,
// which covers the resource when it comes before the read-only section.
func TestVPDSmallResourcePayloadIsZeroed(t *testing.T) {
	t.Parallel()
	vpd := testVPD()
	at := 3 + int(vpd[1])
	payload := []byte("XQ7")
	vpd = slices.Concat(vpd[:at], []byte{vpdVendorSmall}, payload, vpd[at:])
	rv := bytes.Index(vpd, []byte("RV\x04")) + 3
	setChecksum(vpd, rv)

	out := newScrubber(nil).scrubVPD(vpd)
	require.Equal(t, []byte{vpdVendorSmall, 0, 0, 0}, out[at:at+4])
	require.NotContains(t, string(out), string(payload))
	require.Equal(t, vpdFields(t, vpd)["PN"], vpdFields(t, out)["PN"], "the keywords after it are still read")
	rv = bytes.Index(out, []byte("RV\x04")) + 3
	var sum byte
	for _, c := range out[:rv+1] {
		sum += c
	}
	require.Zero(t, sum, "the checksum covers the zeroed payload")
	require.Equal(t, out, newScrubber(nil).scrubVPD(out), "scrubbing the output again changes nothing")

	_, ok := walkVPD(vpd, func(tag byte, _ string, value []byte) []byte {
		if tag == vpdVendorSmall {
			return value[:1]
		}
		return value
	})
	require.False(t, ok, "a small resource's length is in its tag and can't change")
}

// A sysfs listing that collect never turned into a dump, as when it was
// killed while writing, holds VPD and config space as raw hex, so it is
// refused rather than copied as text. The bytes are invented.
func TestPartialSysfsListingIsRefused(t *testing.T) {
	t.Parallel()
	listing := "== 0006:01:00.0\nrealpath=/sys/devices/pci0006:00/0006:00:00.0/0006:01:00.0\n" +
		"config=b3152310\nvpd=820300414243900800534e055a5a303031\n"
	for _, name := range []string{collect.PCISysfsDumpFile, collect.RDMATopoDumpFile} {
		_, err := newScrubber(nil).scrubFile(name, []byte(listing))
		require.ErrorIs(t, err, errUnreadable, name)
	}
}
