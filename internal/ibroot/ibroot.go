// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Package ibroot says where, under the overlay root, a node keeps its RDMA
// class tree (sys/class/infiniband, the device classes and dev/infiniband),
// which depends on where its RDMA devices come from. The node agent records
// the source; the NRI plugin reads it to set each container's MOCK_IB_ROOT.
package ibroot

import (
	"os"
	"path/filepath"
	"strings"
)

// RDMA sources.
const (
	// NICSlots: the devices the profile's NIC slots resolve to, each on its
	// NIC's PCI function, in the overlay root itself.
	NICSlots = "nic-slots"
	// Legacy: the standalone tree of the profile's infiniband block, in
	// LegacyRelPath.
	Legacy = "legacy"
)

// File records the node's RDMA source, under the overlay root.
const File = "rdma-source"

// DevRelPath is the RDMA device files' directory under the class tree:
// uverbsN, umadN, issmN and rdma_cm, character devices on a node on its NIC
// slots (see package rdmadev).
const DevRelPath = "dev/infiniband"

// LegacyRelPath is the legacy tree's directory under the overlay root.
const LegacyRelPath = "ib"

// RelPath is the RDMA class tree's directory under the overlay root for a
// node on source: the overlay root itself on NICSlots, LegacyRelPath
// otherwise.
func RelPath(source string) string {
	if source == NICSlots {
		return "."
	}
	return LegacyRelPath
}

// Read is the source recorded under overlayRoot; Legacy when none is.
func Read(overlayRoot string) string { return read(filepath.Join(overlayRoot, File)) }

func read(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return Legacy
	}
	if s := strings.TrimSpace(string(b)); s == NICSlots {
		return s
	}
	return Legacy
}
