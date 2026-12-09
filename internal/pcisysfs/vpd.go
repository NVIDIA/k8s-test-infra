// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package pcisysfs

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"
)

// PCI VPD resource tags (PCI Local Bus Specification 3.0, section 6.4 and
// appendix I).
const (
	vpdIDString = 0x82
	vpdReadOnly = 0x90
	vpdEnd      = 0x78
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
