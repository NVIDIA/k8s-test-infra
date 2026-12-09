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
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/internal/capture/collect"
)

// The identifiers in the fixtures below are invented. Each must be gone from
// a scrubbed capture, in every form it takes: text, and bytes in a frame.
const (
	switchA     = "leaf-r12-p0.dc-west.example"
	chassisMAC  = "02:12:34:56:78:9a"
	sourceMAC   = "02:12:34:56:78:9b"
	chassisB    = "SW-SN-77AB12CD"
	sysDescr    = "Example NOS 5.9.1 running on Example Networks EX-4700"
	mgmtIPv4    = "10.20.30.40"
	mgmtIPv6    = "fd00:1234::40"
	portDescr   = "to-gpu-node-0042:enP6p3s0f0np0"
	vlanName    = "tenant-acme-vlan100"
	unknownTLV  = "0A,0B,0C,0D"
	medSerialNo = "EXSN-0042-7781"
	medAssetNo  = "EXASSET-0099"
	medPlace    = "Example Hall 7 Row C"
	reservedTLV = "RSVD-0042-XYZ"
)

// lldpNeighborsJSON is `lldpcli -f json show neighbors details` for two ports,
// in lldpcli's "json" layout: two interfaces make a list, and each chassis is
// keyed by the switch's system name, or holds its fields directly when the
// switch sends none.
const lldpNeighborsJSON = `{
  "lldp": {
    "interface": [
      {
        "enP6p3s0f0np0": {
          "via": "LLDP",
          "rid": "1",
          "age": "0 day, 02:13:07",
          "chassis": {
            "` + switchA + `": {
              "id": {
                "type": "mac",
                "value": "` + chassisMAC + `"
              },
              "descr": "` + sysDescr + `",
              "mgmt-ip": [
                "` + mgmtIPv4 + `",
                "` + mgmtIPv6 + `"
              ],
              "mgmt-iface": [
                "2",
                "2"
              ],
              "capability": [
                {
                  "type": "Bridge",
                  "enabled": true
                },
                {
                  "type": "Router",
                  "enabled": true
                }
              ]
            }
          },
          "port": {
            "id": {
              "type": "ifname",
              "value": "swp17"
            },
            "descr": "` + portDescr + `",
            "ttl": "120",
            "mfs": "9216"
          },
          "vlan": {
            "vlan-id": "100",
            "pvid": true,
            "value": "` + vlanName + `"
          },
          "unknown-tlvs": {
            "unknown-tlv": {
              "oui": "02,12,34",
              "subtype": "1",
              "len": "4",
              "value": "` + unknownTLV + `"
            }
          }
        }
      },
      {
        "enP6p3s0f1np1": {
          "via": "LLDP",
          "rid": "2",
          "age": "0 day, 02:13:05",
          "chassis": {
            "id": {
              "type": "local",
              "value": "` + chassisB + `"
            }
          },
          "port": {
            "id": {
              "type": "ifname",
              "value": "swp18"
            },
            "descr": "swp18",
            "ttl": "120"
          },
          "lldp-med": {
            "device-type": "Network Connectivity Device",
            "inventory": {
              "software": "5.9.1",
              "serial": "` + medSerialNo + `",
              "asset": "` + medAssetNo + `",
              "model": "EX-4700"
            },
            "location": {
              "Civic address": {
                "street": "` + medPlace + `"
              }
            }
          }
        }
      }
    ]
  }
}
`

// lldpNeighborsJSON0 is the same first neighbour in lldpcli's "json0" layout,
// which keeps every value in an array of objects.
const lldpNeighborsJSON0 = `{"lldp": [{"interface": [{"name": "enP6p3s0f0np0", "via": "LLDP",
  "chassis": [{"id": [{"type": "mac", "value": "` + chassisMAC + `"}], "name": [{"value": "` + switchA + `"}],
    "descr": [{"value": "` + sysDescr + `"}], "mgmt-ip": [{"value": "` + mgmtIPv4 + `"}]}],
  "port": [{"id": [{"type": "ifname", "value": "swp17"}], "descr": [{"value": "` + portDescr + `"}]}],
  "vlan": [{"vlan-id": "100", "pvid": true, "value": "` + vlanName + `"}]}]}]}
`

// identifiers are the fixture's values in the text forms they take.
var identifiers = []string{switchA, chassisMAC, sourceMAC, chassisB, sysDescr, mgmtIPv4, mgmtIPv6, portDescr,
	vlanName, unknownTLV, medSerialNo, medAssetNo, medPlace, reservedTLV}

func requireNoIdentifier(t *testing.T, out string) {
	t.Helper()
	for _, id := range identifiers {
		require.NotContains(t, strings.ToLower(out), strings.ToLower(id))
	}
}

func TestLLDPNeighborsKeepNoIdentifier(t *testing.T) {
	t.Parallel()
	for name, doc := range map[string]string{"json": lldpNeighborsJSON, "json0": lldpNeighborsJSON0} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newScrubber(nil)
			s.learnFile(collect.LLDPNeighborsFile, []byte(doc))
			out, err := s.scrubFile(collect.LLDPNeighborsFile, []byte(doc))
			require.NoError(t, err)
			requireNoIdentifier(t, string(out))

			var parsed any
			require.NoError(t, json.Unmarshal(out, &parsed), "the result is still JSON")
			for _, kept := range []string{`"swp17"`, `"pvid": true`, `"vlan-id": "100"`} {
				require.Contains(t, string(out), kept, "what describes the fabric stays")
			}
			require.Contains(t, string(out), `"switch-1"`)
			require.Contains(t, string(out), `"system-description-1"`)
			if name == "json" {
				require.Contains(t, string(out), `"street": "location-1"`)
			}
			again, err := newScrubber(nil).scrubFile(collect.LLDPNeighborsFile, out)
			require.NoError(t, err)
			require.Equal(t, string(out), string(again), "scrubbing the output again changes nothing")
		})
	}
}

// The scrub replaces values where they stand, so lldpcli's layout and field
// order survive, and a port description that only repeats the port's name
// stays.
func TestLLDPNeighborsKeepTheirLayout(t *testing.T) {
	t.Parallel()
	out, err := newScrubber(nil).scrubFile(collect.LLDPNeighborsFile, []byte(lldpNeighborsJSON))
	require.NoError(t, err)
	require.Equal(t, strings.Count(lldpNeighborsJSON, "\n"), strings.Count(string(out), "\n"))
	require.Less(t, strings.Index(string(out), `"via"`), strings.Index(string(out), `"chassis"`))
	require.Contains(t, string(out), `"descr": "swp18"`)
	require.Contains(t, string(out), `"value": "00,00,00,00"`, "an unknown TLV keeps its length")
	require.Contains(t, string(out), `"model": "EX-4700"`)
	require.Contains(t, string(out), `"type": "Bridge"`)
}

// A file lldpcli didn't write, such as an empty one, is text; one that names a
// chassis but can't be parsed is refused rather than copied with its names.
func TestLLDPNeighborsThatCannotBeParsedAreRefused(t *testing.T) {
	t.Parallel()
	_, err := newScrubber(nil).scrubFile(collect.LLDPNeighborsFile, []byte(lldpNeighborsJSON[:200]))
	require.ErrorIs(t, err, errUnreadable)
	out, err := newScrubber(nil).scrubFile(collect.LLDPNeighborsFile, []byte(""))
	require.NoError(t, err)
	require.Empty(t, out)
}

func tlv(typ int, v ...[]byte) []byte {
	val := bytes.Join(v, nil)
	return append(binary.BigEndian.AppendUint16(nil, uint16(typ)<<9|uint16(len(val))), val...)
}

func mustMAC(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(strings.ReplaceAll(s, ":", ""))
	require.NoError(t, err)
	return b
}

// testLLDPDU is the LLDP data unit switchA sends on swp17, with every TLV type
// the scrubber reads: the mandatory ones, port and system descriptions,
// capabilities, IPv4 and IPv6 management addresses, IEEE 802.1 and 802.3
// TLVs, LLDP-MED's serial number, asset tag and location, one of an
// organisation no rule knows, and one of a type the standard reserves.
func testLLDPDU(t *testing.T) []byte {
	t.Helper()
	b := append(mustMAC(t, "01:80:c2:00:00:0e"), mustMAC(t, sourceMAC)...)
	b = binary.BigEndian.AppendUint16(b, ethTypeLLDP)
	b = append(b, tlv(tlvChassisID, []byte{chassisIDMAC}, mustMAC(t, chassisMAC))...)
	b = append(b, tlv(tlvPortID, []byte{portIDIfName}, []byte("swp17"))...)
	b = append(b, tlv(tlvTTL, []byte{0, 120})...)
	b = append(b, tlv(tlvPortDesc, []byte(portDescr))...)
	b = append(b, tlv(tlvSystemName, []byte(switchA))...)
	b = append(b, tlv(tlvSystemDesc, []byte(sysDescr))...)
	b = append(b, tlv(tlvCaps, []byte{0, 0x14, 0, 0x14})...)
	b = append(b, tlv(tlvMgmtAddr, []byte{5, addrFamilyIP4, 10, 20, 30, 40, 2, 0, 0, 0, 2, 0})...)
	b = append(b, tlv(tlvMgmtAddr, []byte{17, addrFamilyIP6}, netip.MustParseAddr(mgmtIPv6).AsSlice(), []byte{2, 0, 0, 0, 2, 0})...)
	b = append(b, tlv(tlvOrg, oui8021[:], []byte{dot1VLANName, 0, 100, byte(len(vlanName))}, []byte(vlanName))...)
	b = append(b, tlv(tlvOrg, oui8023[:], []byte{4, 0x24, 0})...)
	b = append(b, tlv(tlvOrg, ouiMED[:], []byte{medSerial}, []byte(medSerialNo))...)
	b = append(b, tlv(tlvOrg, ouiMED[:], []byte{medAssetTag}, []byte(medAssetNo))...)
	b = append(b, tlv(tlvOrg, ouiMED[:], []byte{medLocation, 2}, []byte(medPlace))...)
	b = append(b, tlv(tlvOrg, []byte{0x02, 0x12, 0x34, 1}, []byte{0x0a, 0x0b, 0x0c, 0x0d})...)
	b = append(b, tlv(9, []byte(reservedTLV))...)
	return append(b, tlv(tlvEnd)...)
}

// tcpdumpOutput prints a frame as `tcpdump -n -xx` does, under the port
// header the collector writes.
func tcpdumpOutput(frame []byte) string {
	return "== enP6p3s0f0np0\n14:02:11.123456 LLDP, length " + strconv.Itoa(len(frame)-ethHeader) + ": " + switchA + "\n" +
		strings.Join(hexLines(frame), "\n") + "\n== enP6p3s0f1np1\nno LLDPDU within 35s\n"
}

// frameBytes reads the frames back from tcpdump's text.
func frameBytes(text string) [][]byte {
	var frames [][]byte
	splitFrames(text, func(string) {}, func(f *lldpFrame) {
		if len(f.bytes) > 0 {
			frames = append(frames, f.bytes)
		}
	})
	return frames
}

func TestLLDPFramesKeepNoIdentifier(t *testing.T) {
	t.Parallel()
	frame := testLLDPDU(t)
	in := tcpdumpOutput(frame)
	require.Len(t, frameBytes(in), 1, "the fixture is tcpdump's format")

	s := newScrubber(nil)
	s.learnFile(collect.LLDPFramesFile, []byte(in))
	raw, err := s.scrubFile(collect.LLDPFramesFile, []byte(in))
	require.NoError(t, err)
	out := string(raw)
	requireNoIdentifier(t, out)

	frames := frameBytes(out)
	require.Len(t, frames, 1)
	got := frames[0]
	for _, id := range [][]byte{
		[]byte(switchA), []byte(sysDescr), []byte(portDescr), []byte(vlanName),
		mustMAC(t, chassisMAC), mustMAC(t, sourceMAC), {10, 20, 30, 40}, {0x0a, 0x0b, 0x0c, 0x0d},
		netip.MustParseAddr(mgmtIPv6).AsSlice(), []byte(medSerialNo), []byte(medAssetNo), []byte(medPlace), []byte(reservedTLV),
	} {
		require.False(t, bytes.Contains(got, id), "%x survives in the frame", id)
	}
	require.True(t, bytes.Contains(got, []byte("swp17")), "the switch's port name stays")
	require.True(t, bytes.Contains(got, append(oui8023[:], 4, 0x24, 0)), "802.3 settings stay")

	// The frame still reads to its end, and the summary line agrees with it.
	var name string
	_, ok := lldpdu(got, func(kind, v string) string {
		if kind == kindSwitch {
			name = v
		}
		return v
	})
	require.True(t, ok)
	require.Equal(t, "switch-1", name)
	require.Contains(t, out, "LLDP, length "+strconv.Itoa(len(got)-ethHeader)+": switch-1\n")
	require.Contains(t, out, "== enP6p3s0f1np1\nno LLDPDU within 35s\n")

	again, err := newScrubber(nil).scrubFile(collect.LLDPFramesFile, raw)
	require.NoError(t, err)
	require.Equal(t, out, string(again), "scrubbing the output again changes nothing")
}

// A frame the scrubber can't read to its end may still name the switch, so it
// is dropped whole, its summary line without the name.
func TestUnreadableLLDPFramesAreDropped(t *testing.T) {
	t.Parallel()
	frame := testLLDPDU(t)
	in := tcpdumpOutput(frame[:len(frame)-10])
	out, err := newScrubber(nil).scrubFile(collect.LLDPFramesFile, []byte(in))
	require.NoError(t, err)
	requireNoIdentifier(t, string(out))
	require.Contains(t, string(out), "LLDP, length "+strconv.Itoa(len(frame)-ethHeader-10)+"\n"+droppedFrame+"\n")
	require.Empty(t, frameBytes(string(out)))
	again, err := newScrubber(nil).scrubFile(collect.LLDPFramesFile, out)
	require.NoError(t, err)
	require.Equal(t, string(out), string(again), "scrubbing the output again changes nothing")
}

// A hex line the scrubber can't read leaves the frame's bytes incomplete, so
// the frame is dropped with every hex line after it, and so are hex lines
// that follow no summary line.
func TestFramesWithUnreadableHexLinesAreDropped(t *testing.T) {
	t.Parallel()
	lines := strings.Split(tcpdumpOutput(testLLDPDU(t)), "\n")
	for i, l := range lines {
		if strings.HasPrefix(l, "\t0x0010:") {
			lines[i] = strings.Replace(l, "  ", " ", 1)
		}
	}
	orphan := hexLines(testLLDPDU(t))
	in := strings.Join(append(lines, orphan...), "\n")
	out, err := newScrubber(nil).scrubFile(collect.LLDPFramesFile, []byte(in))
	require.NoError(t, err)
	requireNoIdentifier(t, string(out))
	require.NotContains(t, string(out), "\t0x", "no hex line is copied")
	require.Equal(t, 2, strings.Count(string(out), droppedFrame))
	again, err := newScrubber(nil).scrubFile(collect.LLDPFramesFile, out)
	require.NoError(t, err)
	require.Equal(t, string(out), string(again), "scrubbing the output again changes nothing")
}

// One switch keeps one placeholder in the neighbours JSON and the frames, and
// its name is scrubbed from any other file of the run too.
func TestRunGivesASwitchOnePlaceholderAcrossFiles(t *testing.T) {
	t.Parallel()
	src := filepath.Join(t.TempDir(), "node-a")
	require.NoError(t, os.MkdirAll(src, 0o755))
	for name, body := range map[string]string{
		collect.LLDPNeighborsFile: lldpNeighborsJSON,
		collect.LLDPFramesFile:    tcpdumpOutput(testLLDPDU(t)),
		"notes.txt":               "cabled to " + switchA + " (" + sysDescr + ")\n",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(src, name), []byte(body), 0o600))
	}
	dst := filepath.Join(t.TempDir(), "out")
	require.Equal(t, 0, run(options{out: dst}, nil, []string{src}, io.Discard))

	var all strings.Builder
	for _, name := range []string{collect.LLDPNeighborsFile, collect.LLDPFramesFile, "notes.txt"} {
		b, err := os.ReadFile(filepath.Join(dst, "node-a", name))
		require.NoError(t, err)
		all.Write(b)
		require.Contains(t, string(b), "switch-1", name)
		require.NotContains(t, string(b), "switch-2", name)
	}
	requireNoIdentifier(t, all.String())
}
