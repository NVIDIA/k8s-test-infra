// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package pcisysfs

import (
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
