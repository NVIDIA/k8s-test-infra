// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package rdmadev

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// The files keep the kernel's minors on a major of their own, so none of
// them is a number the kernel gives a real RDMA device, and no two of them
// share one.
func TestNumbersKeepTheKernelsMinorsOnALocalMajor(t *testing.T) {
	t.Parallel()
	require.Equal(t, "120:192", Verbs(0).String())
	require.Equal(t, "120:195", Verbs(3).String())
	umad, ok := UMAD(1)
	require.True(t, ok)
	require.Equal(t, "120:1", umad.String())
	issm, ok := ISSM(1)
	require.True(t, ok)
	require.Equal(t, "120:65", issm.String())
	require.Equal(t, "120:128", RDMACM.String())

	seen := map[Number]string{RDMACM: "rdma_cm"}
	add := func(name string, n Number) {
		require.NotEqual(t, uint32(231), n.Major, "%s must not take the kernel's InfiniBand major", name)
		require.NotEqual(t, uint32(10), n.Major, "%s must not take the misc major", name)
		require.NotContains(t, seen, n, "%s shares %s", name, n)
		seen[n] = name
	}
	for i := range MaxMADPorts {
		u, _ := UMAD(i)
		s, _ := ISSM(i)
		add("umad", u)
		add("issm", s)
		add("uverbs", Verbs(i))
	}
	add("placeholder", Placeholder)
	_, ok = UMAD(MaxMADPorts)
	require.False(t, ok, "a umad past the layout's room would take an issm's number")
	_, ok = ISSM(MaxMADPorts)
	require.False(t, ok, "an issm past the layout's room would take rdma_cm's number")
}

// Only the character section of /proc/devices counts: a block driver on the
// same major opens no character device.
func TestInUseReadsTheCharacterSection(t *testing.T) {
	t.Parallel()
	free := []byte("Character devices:\n  1 mem\n 10 misc\n231 infiniband_verbs\n254 gpiochip\n\nBlock devices:\n120 blk-local\n")
	require.False(t, InUse(free, Major))
	require.True(t, InUse(free, 231))
	require.True(t, InUse([]byte("Character devices:\n120 out-of-tree\n"), Major))
	require.False(t, InUse(nil, Major))
}

// Mknod makes the device with its mode whatever the umask, and IsNode tells
// it from a file of another kind, number or mode. Making a device needs
// CAP_MKNOD.
func TestMknod(t *testing.T) {
	t.Parallel()
	if os.Geteuid() != 0 {
		t.Skip("mknod needs root")
	}
	path := filepath.Join(t.TempDir(), "uverbs0")
	require.NoError(t, Mknod(path, Verbs(0), 0o666))
	require.True(t, IsNode(path, Verbs(0), 0o666))
	require.False(t, IsNode(path, Verbs(1), 0o666), "another number")
	require.False(t, IsNode(path, Verbs(0), 0o600), "another mode")

	regular := filepath.Join(t.TempDir(), "uverbs1")
	require.NoError(t, os.WriteFile(regular, nil, 0o666))
	require.False(t, IsNode(regular, Verbs(1), 0o666), "a regular file")
}
