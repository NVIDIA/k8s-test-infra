// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package fakehost

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// The eight ConnectX-9 NICs are 15b3:1025 with one function each; the four
// default NICs stay ConnectX-8 (1023) with two.
func TestDeviceIDs(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		nics      []NIC
		device    string
		functions int
	}{
		"EightConnectX9NICs": {EightConnectX9NICs(), "0x1025", 1},
		"FourNICs":           {FourNICs(), "0x1023", 2},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			sys := t.TempDir()
			require.NoError(t, Write(sys, tc.nics))
			devices, err := filepath.Glob(filepath.Join(sys, "bus/pci/devices/*"))
			require.NoError(t, err)
			require.Len(t, devices, len(tc.nics)*tc.functions)
			for _, d := range devices {
				for attr, want := range map[string]string{"vendor": "0x15b3", "device": tc.device} {
					b, err := os.ReadFile(filepath.Join(d, attr))
					require.NoError(t, err)
					require.Equal(t, want, strings.TrimSpace(string(b)), "%s/%s", filepath.Base(d), attr)
				}
			}
		})
	}
}
