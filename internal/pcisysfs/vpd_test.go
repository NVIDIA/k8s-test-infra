// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package pcisysfs

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// DecodeVPD reads back what EncodeVPD writes, and what the kernel's file
// adds after the end tag is ignored.
func TestDecodeVPDReadsWhatEncodeVPDWrites(t *testing.T) {
	t.Parallel()
	want := map[string]string{VPDNameKeyword: "Mock NIC", "PN": "MOCK-PN-0001", "SN": "MOCK0001", "V3": "0123456789abcdef0123456789abcdef"}
	b, err := EncodeVPD(want)
	require.NoError(t, err)
	got, err := DecodeVPD(append(b, 0xff, 0xff))
	require.NoError(t, err)
	require.Equal(t, want, got)
}

// Firmware pads values with spaces or NULs, and may add a read-write
// resource; the padding goes, and RV and RW are no keywords.
func TestDecodeVPDTrimsPaddingAndReadsReadWrite(t *testing.T) {
	t.Parallel()
	b := []byte{vpdIDString, 1, 0, 'N', vpdReadOnly, 11, 0, 'V', '3', 3, 'a', 'b', 0, 'R', 'V', 2, 0, 0,
		vpdReadWrite, 7, 0, 'V', '1', 1, 'x', 'R', 'W', 0, vpdEnd}
	got, err := DecodeVPD(b)
	require.NoError(t, err)
	require.Equal(t, map[string]string{VPDNameKeyword: "N", "V3": "ab", "V1": "x"}, got)
}

func TestDecodeVPDRejectsATruncatedImage(t *testing.T) {
	t.Parallel()
	for name, b := range map[string][]byte{
		"no end tag":     {vpdIDString, 1, 0, 'N'},
		"not a tag":      {0x01, 0, 0},
		"short resource": {vpdIDString, 5, 0, 'N'},
	} {
		_, err := DecodeVPD(b)
		require.Error(t, err, name)
	}
}

// vpdChecksumOK reports whether the bytes from the start through the RV
// checksum sum to 0, as the kernel checks them.
func vpdChecksumOK(t *testing.T, b []byte) bool {
	t.Helper()
	resources, err := vpdResources(b)
	require.NoError(t, err)
	for _, r := range resources {
		if r.tag != vpdReadOnly {
			continue
		}
		for _, kw := range vpdFields(b[r.body:r.end]) {
			if kw.key == "RV" {
				var sum byte
				for _, c := range b[:r.body+kw.start+4] {
					sum += c
				}
				return sum == 0
			}
		}
	}
	t.Fatal("no RV")
	return false
}

// A host image with a read-write resource and data past the end tag, as a
// ConnectX's file has: the replaced or added V3 is the only change, and the
// checksum still holds.
func TestSetVPDKeyword(t *testing.T) {
	t.Parallel()
	ro, err := EncodeVPD(map[string]string{VPDNameKeyword: "Mock NIC", "PN": "MOCK-PN-0001", "V3": "aaaaaaaa", "VA": "x"})
	require.NoError(t, err)
	rw := []byte{vpdReadWrite, 5, 0, 'R', 'W', 2, 0, 0}
	host := slices.Concat(ro[:len(ro)-1], rw, []byte{vpdEnd, 0xff, 0xff})

	got, err := SetVPDKeyword(host, "V3", "bbbbbbbb")
	require.NoError(t, err)
	require.Len(t, got, len(host), "a value of the same length keeps the size")
	require.True(t, vpdChecksumOK(t, got))
	kw, err := DecodeVPD(got)
	require.NoError(t, err)
	require.Equal(t, map[string]string{VPDNameKeyword: "Mock NIC", "PN": "MOCK-PN-0001", "V3": "bbbbbbbb", "VA": "x"}, kw)
	require.Equal(t, host[len(host)-len(rw)-3:], got[len(got)-len(rw)-3:], "RW and what follows the end tag stay")
	require.True(t, vpdChecksumOK(t, host), "the input is not written through")

	longer, err := SetVPDKeyword(host, "V3", "0123456789abcdef0123456789abcdef")
	require.NoError(t, err)
	require.True(t, vpdChecksumOK(t, longer))
	kw, err = DecodeVPD(longer)
	require.NoError(t, err)
	require.Equal(t, "0123456789abcdef0123456789abcdef", kw["V3"])

	noV3, err := EncodeVPD(map[string]string{VPDNameKeyword: "Mock NIC", "PN": "MOCK-PN-0001"})
	require.NoError(t, err)
	added, err := SetVPDKeyword(noV3, "V3", "cccccccc")
	require.NoError(t, err)
	require.True(t, vpdChecksumOK(t, added))
	kw, err = DecodeVPD(added)
	require.NoError(t, err)
	require.Equal(t, map[string]string{VPDNameKeyword: "Mock NIC", "PN": "MOCK-PN-0001", "V3": "cccccccc"}, kw)
	resources, err := vpdResources(added)
	require.NoError(t, err)
	fields := vpdFields(added[resources[1].body:resources[1].end])
	require.Equal(t, "RV", fields[len(fields)-1].key, "an added keyword goes before RV")
}

// A V3 in the read-write resource is replaced there; the read-only one, and
// its checksum, don't change.
func TestSetVPDKeywordInReadWrite(t *testing.T) {
	t.Parallel()
	b := []byte{vpdIDString, 1, 0, 'N', vpdReadOnly, 5, 0, 'R', 'V', 2, 0, 0,
		vpdReadWrite, 5, 0, 'V', '3', 2, 'a', 'b', vpdEnd}
	require.NoError(t, fixVPDChecksum(b))
	got, err := SetVPDKeyword(b, "V3", "cd")
	require.NoError(t, err)
	require.Equal(t, b[:12], got[:12])
	kw, err := DecodeVPD(got)
	require.NoError(t, err)
	require.Equal(t, "cd", kw["V3"])
}

func TestSetVPDKeywordRejects(t *testing.T) {
	t.Parallel()
	good, err := EncodeVPD(map[string]string{"PN": "x"})
	require.NoError(t, err)
	for name, tc := range map[string]struct {
		b          []byte
		key, value string
	}{
		"RV":              {good, "RV", "x"},
		"long key":        {good, "V33", "x"},
		"long value":      {good, "V3", strings.Repeat("x", 256)},
		"no end tag":      {good[:len(good)-1], "V3", "x"},
		"no read-only":    {[]byte{vpdIDString, 1, 0, 'N', vpdEnd}, "V3", "x"},
		"truncated image": {[]byte{vpdIDString, 5, 0, 'N'}, "V3", "x"},
	} {
		_, err := SetVPDKeyword(tc.b, tc.key, tc.value)
		require.Error(t, err, name)
	}
}
