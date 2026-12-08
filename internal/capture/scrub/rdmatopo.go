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
	"compress/zlib"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strings"

	"github.com/NVIDIA/k8s-test-infra/internal/capture/collect"
)

// `rdma_topo dump` writes each PCI function's sysfs as JSON, with its config
// space and vital product data (VPD) zlib-compressed and base64-encoded, as
// rdma_topo reads them back with -F. Encoded, a serial number has no shape, so
// the scrubber decodes both, replaces what names the unit, and encodes them
// again. Each value is scrubbed as lspci prints it, `[SN] Serial number: …` or
// `Device Serial Number …`, so it gets the placeholder the same value gets in
// pci-vpd-fields.txt and host-lspci-mellanox-vv.txt.

// The sysfs keys rdma_topo encodes.
const (
	dumpVPD    = "vpd"
	dumpConfig = "config"
)

// VPD resource tags (PCI Local Bus specification, section 6.4).
const (
	vpdEndSmall = 0x78
	vpdEndLarge = 0x79
	vpdLarge    = 0x80
	// vpdSmallLength masks a small resource's tag to its payload's length.
	vpdSmallLength = 0x07
	vpdIDString    = 0x82
	vpdRO          = 0x90
	vpdRW          = 0x91
	extCapStart    = 0x100
	extCapDSN      = 0x0003
	vpdKeyRW       = "RW"
)

// vpdLabels are the names lspci gives VPD keywords, as pciVPDScript prints
// them; any other is vendor or system specific.
func vpdLabel(key string) string {
	switch key {
	case "PN":
		return "Part number"
	case "EC":
		return "Engineering changes"
	case "SN":
		return "Serial number"
	case "MN":
		return "Manufacture ID"
	case "CP":
		return "Extended capability"
	case "YA":
		return "Asset tag"
	}
	switch {
	case strings.HasPrefix(key, "V"):
		return "Vendor specific"
	case strings.HasPrefix(key, "Y"):
		return "System specific"
	}
	return "Unknown"
}

// printable is a VPD value as lspci shows it: its printable characters, with
// trailing spaces trimmed.
func printable(b []byte) string {
	var s strings.Builder
	for _, c := range b {
		if c >= 32 && c < 127 {
			s.WriteByte(c)
		}
	}
	return strings.TrimRight(s.String(), " ")
}

// vpdLines are a VPD's fields as lspci prints them, for learn to find serials in.
func vpdLines(vpd []byte) string {
	var lines strings.Builder
	walkVPD(vpd, func(tag byte, key string, value []byte) []byte {
		switch {
		case tag == vpdIDString:
			lines.WriteString("Product Name: " + printable(value) + "\n")
		case key != "" && key != vpdKeyRW:
			fmt.Fprintf(&lines, "[%s] %s: %s\n", key, vpdLabel(key), printable(value))
		}
		return value
	})
	return lines.String()
}

// walkVPD calls fix with the identifier string, each keyword of a VPD and
// any other resource, with no key, and returns the VPD rebuilt from what fix
// returns: each large resource's length set to its new content and the
// read-only section's checksum made good. Anything from the end tag on is
// kept. It returns false for a VPD it can't read to its end tag.
func walkVPD(vpd []byte, fix func(tag byte, key string, value []byte) []byte) ([]byte, bool) {
	var out []byte
	for i := 0; i < len(vpd); {
		tag := vpd[i]
		if tag == vpdEndSmall || tag == vpdEndLarge {
			return append(out, vpd[i:]...), true
		}
		n, ok := 0, false
		if tag&vpdLarge == 0 {
			out, n, ok = smallResource(out, vpd[i:], fix)
		} else {
			out, n, ok = largeResource(out, vpd[i:], fix)
		}
		if !ok {
			return nil, false
		}
		i += n
	}
	return nil, false
}

// smallResource appends the small resource that starts res, other than the
// end tag, to out with what fix returns for its payload, and returns how
// many bytes of res it read. Its length is in its tag, so fix must keep it.
func smallResource(out, res []byte, fix func(tag byte, key string, value []byte) []byte) ([]byte, int, bool) {
	tag := res[0]
	n := 1 + int(tag&vpdSmallLength)
	if n > len(res) {
		return nil, 0, false
	}
	data := fix(tag, "", res[1:n])
	if len(data) != n-1 {
		return nil, 0, false
	}
	return append(append(out, tag), data...), n, true
}

// largeResource appends the large resource that starts res, rebuilt, to out,
// and returns how many bytes of res it read.
func largeResource(out, res []byte, fix func(tag byte, key string, value []byte) []byte) ([]byte, int, bool) {
	if len(res) < 3 {
		return nil, 0, false
	}
	tag, n := res[0], int(binary.LittleEndian.Uint16(res[1:]))
	if 3+n > len(res) {
		return nil, 0, false
	}
	data, rv := res[3:3+n], -1
	switch tag {
	case vpdRO, vpdRW:
		var ok bool
		if data, rv, ok = walkKeywords(tag, data, fix); !ok {
			return nil, 0, false
		}
	default:
		data = fix(tag, "", data)
	}
	if len(data) > 0xffff {
		return nil, 0, false
	}
	out = append(out, tag)
	out = binary.LittleEndian.AppendUint16(out, uint16(len(data)))
	start := len(out)
	out = append(out, data...)
	if tag == vpdRO && rv >= 0 {
		setChecksum(out, start+rv)
	}
	return out, 3 + n, true
}

// walkKeywords rebuilds a VPD-R or VPD-W section: two-letter key, length,
// value. The checksum (RV) is passed through; it also returns where in the
// section the checksum byte is, or -1.
func walkKeywords(tag byte, data []byte, fix func(tag byte, key string, value []byte) []byte) ([]byte, int, bool) {
	var out []byte
	rv := -1
	for j := 0; j < len(data); {
		if j+3 > len(data) || j+3+int(data[j+2]) > len(data) {
			return nil, -1, false
		}
		key, value := string(data[j:j+2]), data[j+3:j+3+int(data[j+2])]
		j += 3 + int(data[j+2])
		if key == "RV" {
			if len(value) > 0 {
				rv = len(out) + 3
			}
		} else {
			value = fix(tag, key, value)
		}
		if len(value) > 0xff {
			return nil, -1, false
		}
		out = append(out, key...)
		out = append(out, byte(len(value)))
		out = append(out, value...)
	}
	return out, rv, true
}

// setChecksum sets the byte at rv, the checksum the RV keyword starts with,
// so every byte of the VPD up to and including it sums to zero.
func setChecksum(vpd []byte, rv int) {
	var sum byte
	for _, c := range vpd[:rv] {
		sum += c
	}
	vpd[rv] = -sum
}

// scrubVPD keeps what describes the product in a VPD, as pci-vpd.txt does:
// the product name, the keywords vpdKeywordsKept names and a V2 that repeats
// the part number. The serial number and the unit UUIDs in V3 and VU get the
// placeholders lspci's lines for them get. Every other value, the writable
// area and any other resource's payload among them, is zeroed, keeping its
// length, since a field the scrubber doesn't know may name the unit. A VPD the scrubber can't read is emptied,
// which rdma_topo reads as a function without one.
func (s *scrubber) scrubVPD(vpd []byte) []byte {
	var pn string
	walkVPD(vpd, func(_ byte, key string, value []byte) []byte {
		if key == "PN" {
			pn = printable(value)
		}
		return value
	})
	out, ok := walkVPD(vpd, func(tag byte, key string, value []byte) []byte {
		return s.scrubVPDField(pn, tag, key, value)
	})
	if !ok {
		return []byte{}
	}
	return out
}

// scrubVPDField scrubs one field of a VPD whose part number is pn.
func (s *scrubber) scrubVPDField(pn string, tag byte, key string, value []byte) []byte {
	text := printable(value)
	switch {
	case key == "SN" && (isAbsent(text) || placeholderSerialRE.MatchString(text)):
		return value
	case key == "SN":
		return []byte(s.placeholder(kindSerial, text))
	case !vpdFieldKept(pn, tag, key, text):
		return make([]byte, len(value))
	}
	return s.scrubVPDText(tag, key, value)
}

// vpdFieldKept says whether a VPD field outside SN stays for the text rules:
// what describes the product, and a V3 or VU they find a unit ID in.
func vpdFieldKept(pn string, tag byte, key, text string) bool {
	switch key {
	case "V3", "VU":
		return isAbsent(text) || vpdRE.MatchString("["+key+"] Vendor specific: "+text)
	case "V2":
		return text == pn
	}
	return tag == vpdIDString || vpdKeywordsKept[key]
}

// scrubVPDText replaces what the text rules replace in lspci's line for a
// VPD field; a field whose line is unchanged keeps its bytes.
func (s *scrubber) scrubVPDText(tag byte, key string, value []byte) []byte {
	text := printable(value)
	prefix := "Product Name: "
	if tag != vpdIDString {
		prefix = fmt.Sprintf("[%s] %s: ", key, vpdLabel(key))
	}
	line := prefix + text
	scrubbed := s.scrub(line)
	if scrubbed == line {
		return value
	}
	if v, ok := strings.CutPrefix(scrubbed, prefix); ok {
		return []byte(v)
	}
	return []byte(s.scrub(text))
}

// scrubDSN replaces a function's Device Serial Number, an extended capability
// of its config space, as lspci prints it.
func (s *scrubber) scrubDSN(config []byte) []byte {
	out := bytes.Clone(config)
	for off, hops := extCapStart, 0; off >= extCapStart && off+4 <= len(out) && hops < 512; hops++ {
		h := binary.LittleEndian.Uint32(out[off:])
		if h == 0 || h == 0xffffffff {
			break
		}
		if h&0xffff == extCapDSN && off+12 <= len(out) {
			dsn := make([]byte, 8)
			binary.BigEndian.PutUint64(dsn, binary.LittleEndian.Uint64(out[off+4:]))
			line := "Device Serial Number " + groupHex(hex.EncodeToString(dsn), 2, "-")
			if b, err := hex.DecodeString(strings.ReplaceAll(strings.TrimPrefix(s.scrub(line), "Device Serial Number "), "-", "")); err == nil && len(b) == 8 {
				binary.LittleEndian.PutUint64(out[off+4:], binary.BigEndian.Uint64(b))
			}
		}
		off = int(h >> 20 & 0xffc)
	}
	return out
}

func decodeSysfsValue(v string) ([]byte, error) {
	z, err := base64.StdEncoding.DecodeString(v)
	if err != nil {
		return nil, err
	}
	zr, err := zlib.NewReader(bytes.NewReader(z))
	if err != nil {
		return nil, err
	}
	return io.ReadAll(zr)
}

// sysfsListingRE finds a VPD or config space as hex in collect's sysfs
// listing, which a capture cut short leaves in place of the dump.
var sysfsListingRE = regexp.MustCompile(`(?m)^(?:` + dumpVPD + `|` + dumpConfig + `)=`)

// readDump parses a dump and decodes each function's VPD and config space,
// calling each with the key, the encoded and the decoded value. A file that
// is not a dump, such as rdma_topo's error message, is plain text; one that
// holds encoded values, or the raw hex of a sysfs listing, but doesn't parse
// is refused.
func readDump(raw []byte, each func(key, encoded string, decoded []byte) error) (bool, error) {
	var devices []map[string]any
	if err := json.Unmarshal(raw, &devices); err != nil {
		if bytes.Contains(raw, []byte(`"`+dumpVPD+`"`)) || bytes.Contains(raw, []byte(`"`+dumpConfig+`"`)) ||
			sysfsListingRE.Match(raw) {
			return false, errUnreadable
		}
		return false, nil
	}
	for _, d := range devices {
		for _, key := range []string{dumpVPD, dumpConfig} {
			v, ok := d[key].(string)
			if !ok {
				continue
			}
			b, err := decodeSysfsValue(v)
			if err != nil {
				return true, fmt.Errorf("%s of %v: %w", key, d["realpath"], err)
			}
			if err := each(key, v, b); err != nil {
				return true, err
			}
		}
	}
	return true, nil
}

// learnRDMATopoDump records the serial numbers in a dump's VPDs, so they are
// scrubbed wherever else they appear.
func (s *scrubber) learnRDMATopoDump(raw []byte) {
	// A dump that can't be read is refused when it is scrubbed.
	_, _ = readDump(raw, func(key, _ string, b []byte) error {
		if key == dumpVPD {
			s.learn(vpdLines(b))
		}
		return nil
	})
}

// scrubRDMATopoDump replaces the identifiers in each function's VPD and
// config space, re-encoding only a value that changed, then scrubs the rest
// as text, such as interface names made from a MAC.
func (s *scrubber) scrubRDMATopoDump(raw []byte) ([]byte, error) {
	repl := map[string]string{}
	isDump, err := readDump(raw, func(key, encoded string, b []byte) error {
		var fixed []byte
		if key == dumpVPD {
			fixed = s.scrubVPD(b)
		} else {
			fixed = s.scrubDSN(b)
		}
		if bytes.Equal(fixed, b) {
			return nil
		}
		to, err := collect.ZlibBase64(fixed)
		repl[encoded] = to
		return err
	})
	if err != nil {
		return nil, err
	}
	out := raw
	if isDump {
		if out, err = rewriteJSONStrings(raw, repl); err != nil {
			return nil, err
		}
	}
	return []byte(s.scrub(string(out))), nil
}
