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
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// An LLDP neighbour names the switch a port is cabled to: its system name,
// description and chassis ID, its management addresses, and what the switch
// says about the port. Names and descriptions have no shape a text rule could
// find, and in lldpcli's JSON a switch's name is a key, so these files are
// read by structure: lldpcli's JSON by field, and a raw LLDP data unit TLV by
// TLV. Each identifying value gets a placeholder of its kind, the same one in
// both files, and a switch name, system description or chassis ID found there
// is scrubbed wherever else it appears, as a serial number is. The rest, the
// TTL, capabilities, the switch's port name and the IEEE 802.1 and 802.3
// settings, describes the fabric rather than a site, and stays.

// placeholders of LLDP's text values, which have no shape of their own.
var lldpPlaceholderRE = regexp.MustCompile(`^(switch|system-description|port-description|chassis-id|port-id|vlan|location)-\d+$`)

// lldpTextKinds are the kinds whose placeholder is a name, not an address.
var lldpTextKinds = map[string]string{
	kindSwitch:     "switch",
	kindSystemDesc: "system-description",
	kindPortDesc:   "port-description",
	kindChassisID:  "chassis-id",
	kindPortID:     "port-id",
	kindVLAN:       "vlan",
	kindLocation:   "location",
}

// kindAddr marks an IP address in a frame, which the text rules replace.
const kindAddr = "address"

// kindZero marks a value that is replaced with zeros of its own length: an
// organisation-specific TLV no rule knows, which may carry anything.
const kindZero = "zero"

// learnedKinds are the LLDP kinds scrubbed wherever else they appear, as a
// learned serial is. A port description or VLAN name is often a common word,
// so it is scrubbed in the LLDP files only.
var learnedKinds = map[string]bool{kindSwitch: true, kindSystemDesc: true, kindChassisID: true, kindSerial: true}

// learnValue records a value found in a context that names it, so scrub
// replaces it in every file.
func (s *scrubber) learnValue(kind, v string) {
	if learnedKinds[kind] && len(v) >= 6 && !isAbsent(v) && !lldpPlaceholderRE.MatchString(v) && !placeholderSerialRE.MatchString(v) {
		s.learned[v] = kind
	}
}

// lldpReplacement is the placeholder of an identifying LLDP value of a kind,
// or the value itself when it is absent or already a placeholder.
func (s *scrubber) lldpReplacement(kind, v string) string {
	switch {
	case isAbsent(v):
		return v
	case kind == kindZero:
		return zeroHexList(v)
	case kind == kindMAC:
		return s.macReplacement(v)
	case kind == kindSerial && placeholderSerialRE.MatchString(v), lldpPlaceholderRE.MatchString(v):
		return v
	}
	return s.placeholder(kind, v)
}

// macReplacement replaces a unicast MAC; a group address such as LLDP's own
// names no device.
func (s *scrubber) macReplacement(v string) string {
	mac := strings.ToLower(v)
	if hw, err := net.ParseMAC(mac); err != nil || len(hw) != 6 || hw[0]&1 == 1 || isPlaceholder("mac", mac) {
		return v
	}
	return s.placeholder(kindMAC, mac)
}

// zeroHexList zeroes lldpcli's form of an unknown TLV's value, hex bytes
// separated by commas, keeping its length.
func zeroHexList(v string) string {
	var b strings.Builder
	for _, r := range v {
		if r == ',' || r == ' ' || r == ':' {
			b.WriteRune(r)
		} else {
			b.WriteByte('0')
		}
	}
	return b.String()
}

// lldpcli names each chassis field; any other key of a chassis object is the
// switch's system name, in the "json" format that keys objects by name.
var chassisFields = map[string]bool{
	"id": true, "name": true, "descr": true, "mgmt-ip": true, "mgmt-iface": true, "capability": true, "ttl": true,
}

// lldpcli's names for the subtypes of a chassis or port ID.
const (
	lldpIDMAC = "mac"
	lldpIDIP  = "ip"
)

// portIDsKept are the port ID subtypes that number a switch's ports, and stay.
var portIDsKept = map[string]bool{"ifname": true, "local": true}

// lldpJSONValues finds the identifying strings in lldpcli's JSON, in either of
// its layouts: "json", which keys objects by name and drops one-element
// arrays, and "json0", which keeps every value in an array of objects. It
// calls add with each value's kind. A port description equal to the port's
// kept ID says nothing more than the ID, and is left alone.
func lldpJSONValues(doc any, add func(kind, value string)) {
	w := &lldpWalk{add: add, keptPortIDs: map[string]bool{}}
	w.walk(doc, nil)
	for _, d := range w.portDescs {
		if !w.keptPortIDs[d] {
			add(kindPortDesc, d)
		}
	}
}

type lldpWalk struct {
	add         func(kind, value string)
	keptPortIDs map[string]bool
	portDescs   []string
}

func (w *lldpWalk) walk(v any, path []string) {
	switch t := v.(type) {
	case map[string]any:
		w.object(t, path)
	case []any:
		for _, e := range t {
			w.walk(e, path)
		}
	case string:
		w.leaf(t, path)
	}
}

// object reads a chassis or port ID by its type, and in a chassis keyed by
// name takes the key as the switch's name.
func (w *lldpWalk) object(t map[string]any, path []string) {
	parent := ""
	if len(path) > 0 {
		parent = path[len(path)-1]
	}
	if parent == "id" {
		w.id(t, lldpSection(path))
	}
	for _, k := range sortedKeys(t) {
		child := t[k]
		if _, isObject := child.(map[string]any); isObject && parent == "chassis" && !chassisFields[k] {
			w.add(kindSwitch, k)
		}
		w.walk(child, append(slices.Clone(path), k))
	}
}

func (w *lldpWalk) id(t map[string]any, section string) {
	typ, _ := t["type"].(string)
	value, _ := t["value"].(string)
	switch {
	case typ == lldpIDMAC:
		w.add(kindMAC, value)
	case typ == lldpIDIP:
		// Text rules scrub an address.
	case section == "port" && portIDsKept[typ]:
		w.keptPortIDs[value] = true
	case section == "port":
		w.add(kindPortID, value)
	case section == "chassis":
		w.add(kindChassisID, value)
	}
}

// leaf reads a string by the field it is the value of.
func (w *lldpWalk) leaf(v string, path []string) {
	section := lldpSection(path)
	switch field := lldpField(path); {
	case slices.Contains(path, "location"):
		w.add(kindLocation, v)
	case field == "name" && section == "chassis":
		w.add(kindSwitch, v)
	case field == "descr" && section == "chassis":
		w.add(kindSystemDesc, v)
	case field == "descr" && section == "port":
		w.portDescs = append(w.portDescs, v)
	case fieldKinds[field] != "":
		w.add(fieldKinds[field], v)
	}
}

// fieldKinds are the fields whose value is identifying wherever they appear:
// a VLAN's name, LLDP-MED's serial number and asset tag, and the value of an
// unknown TLV.
var fieldKinds = map[string]string{"vlan": kindVLAN, "serial": kindSerial, "asset": kindSerial, "unknown-tlv": kindZero}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// lldpSection is the innermost chassis or port object a path is in.
func lldpSection(path []string) string {
	for i := len(path) - 1; i >= 0; i-- {
		if path[i] == "chassis" || path[i] == "port" {
			return path[i]
		}
	}
	return ""
}

// lldpField is the field a string is the value of: the last key on its path
// other than "value", which json0 wraps every string in.
func lldpField(path []string) string {
	for i := len(path) - 1; i >= 0; i-- {
		if path[i] != "value" {
			return path[i]
		}
	}
	return ""
}

// errUnreadable refuses to copy a structured file the scrubber can't parse:
// its identifiers are encoded or have no shape, so text rules would miss them.
var errUnreadable = errors.New("cannot be parsed, so its identifiers cannot be found; recapture it or leave it out with -exclude")

// lldpJSON parses lldpcli's output. A file that holds no JSON, such as a
// note that lldpd was not running, is plain text; one that names a chassis
// but doesn't parse is refused.
func lldpJSON(raw []byte) (any, bool, error) {
	var doc any
	if err := json.Unmarshal(raw, &doc); err != nil {
		if bytes.Contains(raw, []byte(`"chassis"`)) {
			return nil, false, errUnreadable
		}
		return nil, false, nil
	}
	return doc, true, nil
}

func (s *scrubber) learnLLDPNeighbors(raw []byte) {
	doc, ok, err := lldpJSON(raw)
	if err != nil || !ok {
		return // scrubLLDPNeighbors refuses the same file, or reads it as text
	}
	lldpJSONValues(doc, s.learnValue)
}

// scrubLLDPNeighbors replaces each identifying string in lldpcli's JSON where
// it stands, keys included, leaving the layout as lldpcli wrote it, then
// scrubs the rest as text: management addresses and MACs by their shape.
func (s *scrubber) scrubLLDPNeighbors(raw []byte) ([]byte, error) {
	doc, ok, err := lldpJSON(raw)
	if err != nil {
		return nil, err
	}
	if !ok {
		return []byte(s.scrub(string(raw))), nil
	}
	repl := map[string]string{}
	lldpJSONValues(doc, func(kind, v string) {
		if r := s.lldpReplacement(kind, v); r != v {
			repl[v] = r
		}
	})
	out, err := rewriteJSONStrings(raw, repl)
	if err != nil {
		return nil, err
	}
	return []byte(s.scrub(string(out))), nil
}

// rewriteJSONStrings replaces every string token of a JSON document, key or
// value, whose decoded value repl names, and leaves every other byte as it
// was. Matching decoded values rather than raw text finds a value however
// the writer escaped it.
func rewriteJSONStrings(raw []byte, repl map[string]string) ([]byte, error) {
	if len(repl) == 0 {
		return raw, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	var out bytes.Buffer
	last := 0
	for {
		start := int(dec.InputOffset())
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		str, ok := tok.(string)
		if !ok {
			continue
		}
		to, ok := repl[str]
		if !ok {
			continue
		}
		// The span since the last token holds any separator, then the string.
		end := int(dec.InputOffset())
		quote := start + bytes.IndexByte(raw[start:end], '"')
		quoted, err := jsonString(to)
		if err != nil {
			return nil, err
		}
		out.Write(raw[last:quote])
		out.Write(quoted)
		last = end
	}
	out.Write(raw[last:])
	return out.Bytes(), nil
}

func jsonString(v string) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
}

// LLDP's TLV types (IEEE 802.1AB) and the subtypes the scrubber reads.
const (
	tlvEnd        = 0
	tlvChassisID  = 1
	tlvPortID     = 2
	tlvTTL        = 3
	tlvPortDesc   = 4
	tlvSystemName = 5
	tlvSystemDesc = 6
	tlvCaps       = 7
	tlvMgmtAddr   = 8
	tlvOrg        = 127

	chassisIDMAC  = 4
	chassisIDAddr = 5
	portIDMAC     = 3
	portIDAddr    = 4
	portIDIfName  = 5
	portIDLocal   = 7

	ethTypeLLDP = 0x88cc
	ethHeader   = 14
	minFrame    = 60
)

// Organisationally specific TLVs are read by OUI and subtype; any other
// organisation's TLV keeps its OUI and subtype and has its value zeroed.
var (
	oui8021 = [3]byte{0x00, 0x80, 0xc2}
	oui8023 = [3]byte{0x00, 0x12, 0x0f}
	ouiMED  = [3]byte{0x00, 0x12, 0xbb}
)

const (
	dot1VLANName  = 3
	medLocation   = 3
	medSerial     = 8
	medAssetTag   = 11
	addrFamilyIP4 = 1
	addrFamilyIP6 = 2
	addrFamily802 = 6
)

// lldpdu walks an Ethernet frame holding an LLDP data unit and returns it
// with each identifying value passed through fix, which gets its kind and its
// text: an address as text, any other value as its bytes. It returns false
// for a frame it can't read to the end, which must then be dropped whole.
//
//nolint:cyclop // one branch per TLV type, in the standard's order
func lldpdu(frame []byte, fix func(kind, value string) string) ([]byte, bool) {
	if len(frame) < ethHeader || binary.BigEndian.Uint16(frame[12:14]) != ethTypeLLDP {
		return nil, false
	}
	out := slices.Clone(frame[:ethHeader])
	src := fixMAC(frame[6:12], fix)
	if src == nil {
		return nil, false
	}
	copy(out[6:12], src)
	// A port description equal to the port's kept ID says nothing more.
	var keptPortID string
	rest := frame[ethHeader:]
	for {
		if len(rest) < 2 {
			return nil, false
		}
		h := binary.BigEndian.Uint16(rest)
		typ, n := int(h>>9), int(h&0x1ff)
		if len(rest) < 2+n {
			return nil, false
		}
		v := slices.Clone(rest[2 : 2+n])
		rest = rest[2+n:]
		if typ == tlvEnd {
			out = appendTLV(out, tlvEnd, nil)
			break
		}
		var ok bool
		switch typ {
		case tlvChassisID:
			v, ok = fixID(v, fix, chassisIDMAC, chassisIDAddr, kindChassisID, nil)
		case tlvPortID:
			if len(v) > 0 && (v[0] == portIDIfName || v[0] == portIDLocal) {
				keptPortID = string(v[1:])
			}
			v, ok = fixID(v, fix, portIDMAC, portIDAddr, kindPortID, []byte{portIDIfName, portIDLocal})
		case tlvPortDesc:
			if string(v) != keptPortID {
				v = []byte(fix(kindPortDesc, string(v)))
			}
			ok = true
		case tlvSystemName:
			v, ok = []byte(fix(kindSwitch, string(v))), true
		case tlvSystemDesc:
			v, ok = []byte(fix(kindSystemDesc, string(v))), true
		case tlvMgmtAddr:
			v, ok = fixMgmtAddr(v, fix)
		case tlvOrg:
			v, ok = fixOrg(v, fix)
		case tlvTTL, tlvCaps:
			ok = true // TTL and capabilities describe no particular switch
		default:
			v, ok = make([]byte, len(v)), true
		}
		if !ok || len(v) > 0x1ff {
			return nil, false
		}
		out = appendTLV(out, typ, v)
	}
	for len(out) < minFrame {
		out = append(out, 0)
	}
	return out, true
}

func appendTLV(b []byte, typ int, v []byte) []byte {
	b = binary.BigEndian.AppendUint16(b, uint16(typ)<<9|uint16(len(v)))
	return append(b, v...)
}

// fixMAC passes a MAC through fix as text and returns its bytes, or nil if
// the replacement is not a MAC.
func fixMAC(b []byte, fix func(kind, value string) string) []byte {
	mac, err := net.ParseMAC(fix(kindMAC, net.HardwareAddr(b).String()))
	if err != nil || len(mac) != len(b) {
		return nil
	}
	return mac
}

// fixAddr passes an address of an IANA family through fix as text and
// returns its bytes, or false if it can't be read or the replacement isn't an
// address of the same length. fix replaces addresses as the text rules do.
func fixAddr(family byte, b []byte, fix func(kind, value string) string) ([]byte, bool) {
	switch family {
	case addrFamily802:
		mac := fixMAC(b, fix)
		return mac, mac != nil
	case addrFamilyIP4, addrFamilyIP6:
		addr, ok := netip.AddrFromSlice(b)
		if !ok {
			return nil, false
		}
		to, err := netip.ParseAddr(fix(kindAddr, addr.String()))
		if err != nil || to.BitLen() != addr.BitLen() {
			return nil, false
		}
		return to.AsSlice(), true
	}
	return make([]byte, len(b)), true
}

// fixID replaces a chassis or port ID by its subtype: a MAC or an address as
// one, a subtype in keep as it is, and any other as text of kind.
func fixID(v []byte, fix func(kind, value string) string, macSub, addrSub byte, kind string, keep []byte) ([]byte, bool) {
	if len(v) < 1 {
		return nil, false
	}
	sub, id := v[0], v[1:]
	switch {
	case sub == macSub:
		mac := fixMAC(id, fix)
		return append([]byte{sub}, mac...), mac != nil
	case sub == addrSub:
		if len(id) < 1 {
			return nil, false
		}
		addr, ok := fixAddr(id[0], id[1:], fix)
		return append([]byte{sub, id[0]}, addr...), ok
	case slices.Contains(keep, sub):
		return v, true
	}
	return append([]byte{sub}, fix(kind, string(id))...), true
}

// fixMgmtAddr replaces the address in a management address TLV and keeps the
// interface number and OID, which number the switch's own interfaces.
func fixMgmtAddr(v []byte, fix func(kind, value string) string) ([]byte, bool) {
	if len(v) < 2 || int(v[0]) < 1 || len(v) < 1+int(v[0]) {
		return nil, false
	}
	addr, ok := fixAddr(v[1], v[2:1+int(v[0])], fix)
	if !ok {
		return nil, false
	}
	out := append([]byte{byte(1 + len(addr)), v[1]}, addr...)
	return append(out, v[1+int(v[0]):]...), true
}

// fixOrg reads an organisationally specific TLV: a VLAN name and LLDP-MED's
// serial number, asset tag and location are replaced; IEEE 802.1 and 802.3
// settings and MED's model and revisions stay; any other organisation's
// value is zeroed.
func fixOrg(v []byte, fix func(kind, value string) string) ([]byte, bool) {
	if len(v) < 4 {
		return nil, false
	}
	oui, sub, info := [3]byte(v[:3]), v[3], v[4:]
	head := slices.Clone(v[:4])
	switch {
	case oui == oui8021 && sub == dot1VLANName:
		return fixVLANName(head, info, fix)
	case oui == oui8021 || oui == oui8023:
		return v, true
	case oui == ouiMED:
		return fixMED(head, sub, info, fix), true
	}
	return append(head, make([]byte, len(info))...), true
}

// fixVLANName replaces the name in an IEEE 802.1 VLAN name TLV: VLAN ID,
// name length, name.
func fixVLANName(head, info []byte, fix func(kind, value string) string) ([]byte, bool) {
	if len(info) < 3 || len(info) < 3+int(info[2]) {
		return nil, false
	}
	name := fix(kindVLAN, string(info[3:3+int(info[2])]))
	if len(name) > 0xff {
		return nil, false
	}
	out := append(head, info[0], info[1], byte(len(name)))
	return append(append(out, name...), info[3+int(info[2]):]...), true
}

func fixMED(head []byte, sub byte, info []byte, fix func(kind, value string) string) []byte {
	switch sub {
	case medSerial, medAssetTag:
		return append(head, fix(kindSerial, string(info))...)
	case medLocation:
		return append(head, make([]byte, len(info))...)
	}
	return append(head, info...)
}

var (
	// tcpdump's line for an LLDP frame: the time, the length of the data
	// unit, and in its default, quiet mode the switch's system name.
	lldpSummaryRE = regexp.MustCompile(`^(.*\bLLDP, length )(\d+)(?::.*)?$`)
	// One line of tcpdump -xx: the offset, then up to 16 bytes in groups of two.
	hexLineRE = regexp.MustCompile(`^\t0x([0-9a-f]{4}):  ([0-9a-f]{2,4}(?: [0-9a-f]{2,4})*)$`)
	// Any line that looks like part of a hex dump, read or not.
	hexDumpRE = regexp.MustCompile(`^\s+0x[0-9a-fA-F]+:`)
)

// lldpFrame is one frame in tcpdump's output: its summary line and bytes.
type lldpFrame struct {
	summary []string // the summary line's prefix and length; nil for hex lines without one
	bytes   []byte
	// unreadable is set when a hex line of the frame can't be read, so its
	// bytes are incomplete and the frame is dropped whole.
	unreadable bool
}

// splitFrames reads tcpdump -xx output into frames and the lines between
// them, calling each with one or the other in order. Every hex line belongs
// to a frame: one after a summary line to that frame, others to a frame
// without a summary, which is unreadable, so no hex reaches the text.
func splitFrames(text string, line func(string), frame func(*lldpFrame)) {
	lines := strings.Split(text, "\n")
	for i := 0; i < len(lines); i++ {
		var f *lldpFrame
		if m := lldpSummaryRE.FindStringSubmatch(lines[i]); m != nil {
			f = &lldpFrame{summary: m[1:3]}
		} else if hexDumpRE.MatchString(lines[i]) {
			f = &lldpFrame{unreadable: true}
			i--
		} else {
			line(lines[i])
			continue
		}
		for i+1 < len(lines) && hexDumpRE.MatchString(lines[i+1]) {
			i++
			h := hexLineRE.FindStringSubmatch(lines[i])
			var b []byte
			err := errUnreadable
			if h != nil {
				b, err = hex.DecodeString(strings.ReplaceAll(h[2], " ", ""))
			}
			f.unreadable = f.unreadable || err != nil
			f.bytes = append(f.bytes, b...)
		}
		frame(f)
	}
}

func (s *scrubber) learnLLDPFrames(text string) {
	splitFrames(text, func(string) {}, func(f *lldpFrame) {
		if f.unreadable {
			return
		}
		lldpdu(f.bytes, func(kind, v string) string {
			s.learnValue(kind, v)
			return v
		})
	})
}

// droppedFrame stands where a frame the scrubber could not read was.
const droppedFrame = "\t(frame dropped: not an LLDP data unit the scrubber can read)"

// scrubLLDPFrames rewrites each LLDP frame in tcpdump's output with its
// identifying values replaced, written back as tcpdump wrote it, the summary
// line's length and system name updated to match. A frame it can't read is
// dropped, since its bytes may name the switch. The rest is scrubbed as text.
func (s *scrubber) scrubLLDPFrames(text string) string {
	var out []string
	drop := func(f *lldpFrame) {
		if f.summary != nil {
			out = append(out, f.summary[0]+f.summary[1])
		}
		out = append(out, droppedFrame)
	}
	splitFrames(text, func(l string) { out = append(out, l) }, func(f *lldpFrame) {
		if f.unreadable {
			drop(f)
			return
		}
		if len(f.bytes) == 0 {
			// No frame follows, as after one dropped before; the name goes.
			out = append(out, f.summary[0]+f.summary[1])
			return
		}
		var name string
		fixed, ok := lldpdu(f.bytes, func(kind, v string) string {
			var r string
			if kind == kindAddr {
				r = s.scrub(v)
			} else {
				r = s.lldpReplacement(kind, v)
			}
			if kind == kindSwitch {
				name = r
			}
			return r
		})
		if !ok {
			drop(f)
			return
		}
		summary := f.summary[0] + strconv.Itoa(len(fixed)-ethHeader)
		if name != "" {
			summary += ": " + name
		}
		out = append(out, summary)
		out = append(out, hexLines(fixed)...)
	})
	return s.scrub(strings.Join(out, "\n"))
}

// hexLines prints bytes as tcpdump -xx does.
func hexLines(b []byte) []string {
	var lines []string
	for off := 0; off < len(b); off += 16 {
		var l strings.Builder
		fmt.Fprintf(&l, "\t0x%04x: ", off)
		for i := off; i < min(off+16, len(b)); i += 2 {
			l.WriteString(" " + hex.EncodeToString(b[i:min(i+2, len(b))]))
		}
		lines = append(lines, l.String())
	}
	return lines
}
