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
	"fmt"
	"regexp"
	"strings"
)

// pci-vpd.txt lists each function's VPD keywords on one line:
// "<bus ID>: name=<product name> | PN=<part number> | SN=<serial> | ...".
// What describes the product stays: its name, part number, engineering
// change level, manufacturer ID, and V2 where it repeats the part number, as
// NVIDIA's NICs write it. Every other value, the serial number, the unit
// UUIDs in V3 and VU, VA and V0 among them, is reduced to its length, "<13B>",
// since a field the scrubber doesn't know may name the unit. A line that
// doesn't parse is reduced to its length after the bus ID.

var (
	// A key is whatever two bytes the VPD holds, lowercase or control
	// characters included, so no field can pass for part of a kept value.
	vpdKeywordFieldRE = regexp.MustCompile(`^(name|[^ =|]{1,2})=(.*)$`)
	vpdLengthRE       = regexp.MustCompile(`^<\d+B>$`)
	// An older capture's line: the part number only.
	vpdLegacyRE = regexp.MustCompile(`^PN [^ =|]+ ?$`)
	// A function without VPD, or an empty line.
	vpdBareRE = regexp.MustCompile(`^(?:[0-9a-f]{4}:[0-9a-f]{2}:[0-9a-f]{2}\.[0-7]:)?$`)
)

// vpdKeywordsKept are the keywords whose values describe the product.
var vpdKeywordsKept = map[string]bool{"name": true, "PN": true, "EC": true, "MN": true}

const vpdFieldSep = " | "

// vpdKeywordFields splits a pci-vpd.txt line into its bus ID and its fields,
// or returns false for a line of another shape.
func vpdKeywordFields(line string) (string, [][2]string, bool) {
	addr, rest, ok := strings.Cut(line, ": ")
	if !ok {
		return "", nil, false
	}
	var fields [][2]string
	for _, f := range strings.Split(rest, vpdFieldSep) {
		if rest == "" {
			break // a VPD with no field
		}
		m := vpdKeywordFieldRE.FindStringSubmatch(f)
		switch {
		case m != nil:
			fields = append(fields, [2]string{m[1], m[2]})
		case len(fields) > 0 && (!strings.Contains(f, "=") || !vpdKept(fields[len(fields)-1][0])):
			// A value that holds the separator itself; one that looks like a
			// field may not join a kept value.
			fields[len(fields)-1][1] += vpdFieldSep + f
		default:
			return addr, nil, false
		}
	}
	return addr, fields, true
}

// vpdKept says whether a key's value may stay: V2 stays only when it repeats
// the part number, which the caller checks.
func vpdKept(key string) bool { return vpdKeywordsKept[key] || key == "V2" }

// learnVPDKeywords records the serial numbers in pci-vpd.txt, so they are
// scrubbed wherever else they appear, such as in the kernel log.
func (s *scrubber) learnVPDKeywords(text string) {
	for _, line := range strings.Split(text, "\n") {
		_, fields, ok := vpdKeywordFields(line)
		if !ok {
			continue
		}
		for _, f := range fields {
			if f[0] == "SN" {
				s.learn("[SN] Serial number: " + f[1])
			}
		}
	}
}

// scrubVPDKeywords reduces each value of pci-vpd.txt that may name the unit
// to its length, then scrubs the rest as text.
func (s *scrubber) scrubVPDKeywords(text string) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		addr, fields, ok := vpdKeywordFields(line)
		if !ok {
			lines[i] = scrubVPDKeywordLine(line, addr)
			continue
		}
		pn := ""
		for _, f := range fields {
			if f[0] == "PN" {
				pn = f[1]
			}
		}
		parts := make([]string, len(fields))
		for j, f := range fields {
			v := f[1]
			if !vpdKeywordsKept[f[0]] && (f[0] != "V2" || v != pn) && !vpdLengthRE.MatchString(v) {
				v = fmt.Sprintf("<%dB>", len(v))
			}
			parts[j] = f[0] + "=" + v
		}
		lines[i] = addr + ": " + strings.Join(parts, vpdFieldSep)
	}
	return s.scrub(strings.Join(lines, "\n"))
}

// scrubVPDKeywordLine reduces what follows the bus ID of a line that doesn't
// parse to its length, or the whole line if it has no bus ID, as it may hold
// a serial number anywhere. A function without VPD, an older capture's part
// number and an already reduced line stay.
func scrubVPDKeywordLine(line, addr string) string {
	rest, ok := strings.CutPrefix(line, addr+": ")
	switch {
	case !ok && (vpdBareRE.MatchString(line) || vpdLengthRE.MatchString(line)):
		return line
	case !ok:
		return fmt.Sprintf("<%dB>", len(line))
	case vpdLegacyRE.MatchString(rest) || vpdLengthRE.MatchString(rest):
		return line
	}
	return fmt.Sprintf("%s: <%dB>", addr, len(rest))
}
