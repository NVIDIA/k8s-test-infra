// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package pcisysfs

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// PCI VPD resource tags (PCI Local Bus Specification 3.0, section 6.4 and
// appendix I).
const (
	vpdIDString  = 0x82
	vpdReadOnly  = 0x90
	vpdReadWrite = 0x91
	vpdEnd       = 0x78
)

// vpdKeywordOrder puts the keywords the specification defines first, in its
// order; vendor-specific (Vx) and system-specific (Yx) ones follow by name.
var vpdKeywordOrder = []string{"PN", "EC", "FG", "LC", "MN", "PG", "SN"}

// VPDNameKeyword is the keywords key EncodeVPD takes the product name from.
const VPDNameKeyword = "name"

// EncodeVPD formats vital product data the way a PCI function's vpd file
// holds it: the identifier string (the product name), the read-only keywords
// ending in RV with the checksum and one reserved byte, and the end tag.
// keywords maps two-character keywords to their values, plus VPDNameKeyword
// for the product name. Values are written as given, without the fixed-width
// space padding some firmware adds.
func EncodeVPD(keywords map[string]string) ([]byte, error) {
	name := keywords[VPDNameKeyword]
	if len(name) > 0xffff {
		return nil, errors.New("vpd: product name is too long")
	}
	keys := slices.Collect(maps.Keys(keywords))
	keys = slices.DeleteFunc(keys, func(k string) bool { return k == VPDNameKeyword })
	slices.SortFunc(keys, compareKeywords)

	out := []byte{vpdIDString, byte(len(name)), byte(len(name) >> 8)}
	out = append(out, name...)

	var ro []byte
	for _, k := range keys {
		v := keywords[k]
		if len(k) != 2 || k == "RV" || k == "RW" {
			return nil, fmt.Errorf("vpd: %q is not a read-only keyword", k)
		}
		if len(v) > 0xff {
			return nil, fmt.Errorf("vpd: %s is longer than 255 bytes", k)
		}
		ro = append(ro, k[0], k[1], byte(len(v)))
		ro = append(ro, v...)
	}
	// RV: the checksum, then one reserved byte, as ConnectX firmware has it.
	ro = append(ro, 'R', 'V', 2, 0, 0)
	if len(ro) > 0xffff {
		return nil, errors.New("vpd: read-only keywords are too long")
	}
	out = append(out, vpdReadOnly, byte(len(ro)), byte(len(ro)>>8))
	out = append(out, ro...)

	// The checksum makes every byte from the start through itself sum to 0.
	checksum := len(out) - 2
	var sum byte
	for _, b := range out[:checksum] {
		sum += b
	}
	out[checksum] = -sum
	return append(out, vpdEnd), nil
}

// DecodeVPD reads the keywords of a vpd file, as EncodeVPD takes them: the
// product name under VPDNameKeyword, then the read-only and read-write
// keywords, less the RV and RW ones that hold the checksum and free space.
// Values lose the trailing NULs and spaces firmware pads them with. Data past
// the end tag is ignored, as the kernel's file may run to the VPD size.
func DecodeVPD(b []byte) (map[string]string, error) {
	resources, err := vpdResources(b)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, r := range resources {
		body := b[r.body:r.end]
		switch r.tag {
		case vpdIDString:
			out[VPDNameKeyword] = string(body)
		case vpdReadOnly, vpdReadWrite:
			if err := decodeKeywords(body, out); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// decodeKeywords adds the keywords of one read-only or read-write resource
// to out.
func decodeKeywords(body []byte, out map[string]string) error {
	for k := 0; k+3 <= len(body); {
		key, l := string(body[k:k+2]), int(body[k+2])
		if k+3+l > len(body) {
			return fmt.Errorf("vpd: keyword %q runs past its resource", key)
		}
		if key != "RV" && key != "RW" {
			out[key] = strings.TrimRight(string(body[k+3:k+3+l]), "\x00 ")
		}
		k += 3 + l
	}
	return nil
}

func compareKeywords(a, b string) int {
	ia, ib := slices.Index(vpdKeywordOrder, a), slices.Index(vpdKeywordOrder, b)
	switch {
	case ia >= 0 && ib >= 0:
		return cmp.Compare(ia, ib)
	case ia >= 0:
		return -1
	case ib >= 0:
		return 1
	}
	return cmp.Compare(a, b)
}

// SetVPDKeyword returns a copy of b, a vpd file, in which keyword key holds
// value: in the resource that already has it, or else added to the read-only
// resource, before RV. The RV checksum is recomputed, so the image stays
// valid; every other byte, data past the end tag included, is kept. A host's
// vpd file is rewritten this way so it shows a value of Mokka's and keeps
// everything else the firmware put there.
func SetVPDKeyword(b []byte, key, value string) ([]byte, error) {
	if len(key) != 2 || key == "RV" || key == "RW" {
		return nil, fmt.Errorf("vpd: %q is not a keyword to set", key)
	}
	if len(value) > 0xff {
		return nil, fmt.Errorf("vpd: %s is longer than 255 bytes", key)
	}
	resources, err := vpdResources(b)
	if err != nil {
		return nil, err
	}
	field := append([]byte{key[0], key[1], byte(len(value))}, value...)
	target, from, to := keywordSpan(b, resources, key)
	if target < 0 {
		return nil, fmt.Errorf("vpd: no read-only resource to add %s to", key)
	}
	r := resources[target]
	body := slices.Concat(b[r.body:r.body+from], field, b[r.body+to:r.end])
	if len(body) > 0xffff {
		return nil, fmt.Errorf("vpd: the resource with %s is too long", key)
	}
	out := slices.Concat(b[:r.start], []byte{r.tag, byte(len(body)), byte(len(body) >> 8)}, body, b[r.end:])
	return out, fixVPDChecksum(out)
}

// keywordSpan is where key goes in b: the resource, and the body bytes its
// field replaces. That is the field of the last resource that has key, or
// else an empty span in the read-only resource (newKeywordSpan). The
// resource is -1 when b has neither.
func keywordSpan(b []byte, resources []vpdResource, key string) (target, from, to int) {
	target = -1
	for i, r := range resources {
		if r.tag != vpdReadOnly && r.tag != vpdReadWrite {
			continue
		}
		for _, kw := range vpdFields(b[r.body:r.end]) {
			if kw.key == key {
				target, from, to = i, kw.start, kw.end
			}
		}
	}
	if target >= 0 {
		return target, from, to
	}
	return newKeywordSpan(b, resources)
}

// newKeywordSpan is where a new keyword goes in b: in the read-only
// resource, before its RV, or at its end without one. The resource is -1
// when b has none.
func newKeywordSpan(b []byte, resources []vpdResource) (target, from, to int) {
	i := slices.IndexFunc(resources, func(r vpdResource) bool { return r.tag == vpdReadOnly })
	if i < 0 {
		return -1, 0, 0
	}
	r := resources[i]
	at := r.end - r.body
	for _, kw := range vpdFields(b[r.body:r.end]) {
		if kw.key == "RV" {
			at = kw.start
		}
	}
	return i, at, at
}

// fixVPDChecksum sets the checksum, the first byte of the read-only
// resource's RV, so every byte from the start through it sums to 0. An image
// without RV has no checksum to keep.
func fixVPDChecksum(b []byte) error {
	resources, err := vpdResources(b)
	if err != nil {
		return err
	}
	for _, r := range resources {
		if r.tag != vpdReadOnly {
			continue
		}
		for _, kw := range vpdFields(b[r.body:r.end]) {
			if kw.key != "RV" || kw.end-kw.start < 4 {
				continue
			}
			checksum := r.body + kw.start + 3
			var sum byte
			for _, c := range b[:checksum] {
				sum += c
			}
			b[checksum] = -sum
			return nil
		}
	}
	return nil
}

// vpdResource is one large resource of a vpd file: its tag, where its header
// starts, where its body starts and where it ends.
type vpdResource struct {
	tag              byte
	start, body, end int
}

// vpdResources lists b's resources up to the end tag.
func vpdResources(b []byte) ([]vpdResource, error) {
	var out []vpdResource
	for i := 0; i < len(b); {
		tag := b[i]
		if tag == vpdEnd {
			return out, nil
		}
		if tag&0x80 == 0 || i+3 > len(b) {
			return nil, fmt.Errorf("vpd: unexpected tag 0x%02x at byte %d", tag, i)
		}
		n := int(b[i+1]) | int(b[i+2])<<8
		if i+3+n > len(b) {
			return nil, fmt.Errorf("vpd: the resource at byte %d runs past the end", i)
		}
		out = append(out, vpdResource{tag: tag, start: i, body: i + 3, end: i + 3 + n})
		i += 3 + n
	}
	return nil, errors.New("vpd: no end tag")
}

// vpdField is one keyword of a resource body, by its offsets in the body.
type vpdField struct {
	key        string
	start, end int
}

// vpdFields lists the keywords of a read-only or read-write resource body,
// up to the first one that runs past it.
func vpdFields(body []byte) []vpdField {
	var out []vpdField
	for k := 0; k+3 <= len(body); {
		end := k + 3 + int(body[k+2])
		if end > len(body) {
			break
		}
		out = append(out, vpdField{key: string(body[k : k+2]), start: k, end: end})
		k = end
	}
	return out
}
