// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package engine

// NVLink encryption (NVLE) bring-up and the NVLink remap table.
//
// A service bringing NVLE up on a GPU reads each GPU's ALID and opaque private
// info, sets an encryption key up for every pair of GPUs in the NVLink domain,
// locks the remap table so the Multi-Socket Engine (MSE) can no longer change
// it, and finally marks the GPU NVLE-ready. The mock keeps the observable state
// of that sequence and nothing else: there are no keys and no encryption.
//
// Every GPU of the domain gets an ALID, its index in the domain's remap table.
// A node knows where the topology places it in its clique but not how many GPUs
// the other nodes carry, so every node gets a block of MaxDevices ALIDs: a GPU's
// ALID is its node's position times MaxDevices plus its index on the node. Every
// node agrees on every ALID without talking to the others, whatever their GPU
// counts, at the cost of unused entries on nodes with fewer GPUs.

import (
	"encoding/binary"
	"fmt"
	"slices"

	"github.com/NVIDIA/go-nvml/pkg/nvml"

	"github.com/NVIDIA/k8s-test-infra/internal/identity"
)

const (
	// NvlinkMaxRemapTableEntries is NVML_NVLINK_MAX_REMAP_TABLE_ENTRIES_V2,
	// the entries the remap table struct has room for.
	NvlinkMaxRemapTableEntries = 4096

	// NvlinkNvlePrivateInfoMaxSize is NVML_NVLINK_NVLE_PRIVATE_INFO_SIZE, the
	// buffer the private info is written into.
	NvlinkNvlePrivateInfoMaxSize = 256

	// nvlePrivateInfoBodyBlocks is how many 16-byte identity sums follow the
	// ALID in the private info.
	nvlePrivateInfoBodyBlocks = 4

	// nvlePrivateInfoSize is the length of the blob the mock hands out: the
	// ALID, then the body derived from the GPU's UUID.
	nvlePrivateInfoSize = 4 + 16*nvlePrivateInfoBodyBlocks
)

// The remap table entries are placeholders: real ones are addresses the
// fabric manager programs. They are derived from the entry's ALID so a caller
// can tell entries apart and every node reports the same table.
const (
	nvlinkRemapFlaBase uint32 = 0x00010000
	nvlinkRemapGpaBase uint32 = 0x80010000
	nvlinkRemapStride  uint32 = 0x100
)

// NvlinkRemapTableInfo is what nvmlDeviceGetNvlinkRemapTableInfo_v1 reports.
// The two tables have Size entries each.
type NvlinkRemapTableInfo struct {
	Alid uint32
	Fla  []uint32
	Gpa  []uint32
	Size uint32
}

// NvlinkNvleKeySetup is the part of nvmlNvlinkSetupNvleEncryptionKey_v1_t the
// mock checks. The key itself is not passed in: nothing is encrypted with it.
type NvlinkNvleKeySetup struct {
	LocalAlid     uint32
	RemoteAlid    uint32
	LocalPrivate  []byte
	RemotePrivate []byte
}

// supportsNvle reports whether NVLE is on for this GPU: it has NVLink, the
// profile enables NVLE on it, and Confidential Compute runs with the NVLE
// multi-GPU mode, which is the only way the driver turns NVLE on.
func (d *ConfigurableDevice) supportsNvle() bool {
	return d.supportsNvlinkInfo() &&
		d.fabric.NvleEnabled() &&
		d.fabric.nvleDomainFits() &&
		d.coco.On &&
		d.coco.MultiGPUMode == nvml.CC_SYSTEM_MULTIGPU_NVLE
}

// nvleGate runs the checks every NVLE call starts with.
func (d *ConfigurableDevice) nvleGate(op string) nvml.Return {
	if ret := d.handleLookupReturn(); ret != nvml.SUCCESS {
		return ret
	}
	if !d.supportsNvle() {
		debugLog("[NVML] %s -> NOT_SUPPORTED (NVLE is off)\n", op)
		return nvml.ERROR_NOT_SUPPORTED
	}
	return nvml.SUCCESS
}

// nvlinkDomainSize is the number of ALIDs the node's NVLink domain spans, one
// block of MaxDevices per node, which is the number of entries in the remap
// table.
func (d *ConfigurableDevice) nvlinkDomainSize() int {
	return d.fabric.domain.alids()
}

// alids is how many ALIDs the domain spans: a block of MaxDevices per node.
func (p NVLinkDomainPlacement) alids() int {
	return max(p.Nodes, 1) * MaxDevices
}

// nvleDomainFits reports whether every ALID of the node's NVLink domain fits in
// the remap table. A larger clique runs without NVLE on every node, because
// capping the table would leave GPUs with ALIDs their peers cannot set a key
// up with.
func (f *NodeFabric) nvleDomainFits() bool {
	return f.domain.alids() <= NvlinkMaxRemapTableEntries
}

// nvleDomainWarnings explains why NVLE stays off on a node whose clique is too
// large, which nothing else would tell an operator who enabled it.
func (f *NodeFabric) nvleDomainWarnings() []string {
	if !f.nvleEnabled || f.nvleDomainFits() {
		return nil
	}
	return []string{fmt.Sprintf(
		"NVLink clique of %d nodes needs %d ALIDs, more than the %d-entry remap table holds; NVLE calls answer NOT_SUPPORTED",
		f.domain.Nodes, f.domain.alids(), NvlinkMaxRemapTableEntries)}
}

// nvlinkAlidOf is the ALID of GPU index on this node.
func (d *ConfigurableDevice) nvlinkAlidOf(index int) uint32 {
	return uint32(d.fabric.domain.Position*MaxDevices + index)
}

// alidOnNode maps an ALID in this node's block back to a GPU index on the
// node. The index may have no GPU, when the node carries fewer than MaxDevices.
func (d *ConfigurableDevice) alidOnNode(alid uint32) (int, bool) {
	first := d.nvlinkAlidOf(0)
	if alid < first || alid >= first+MaxDevices {
		return 0, false
	}
	return int(alid - first), true
}

// nvlePrivateInfo derives the private info of the GPU with the given ALID and
// UUID. The ALID leads so a GPU on another node, whose UUID this node does not
// know, can still check that a blob belongs to the ALID it was passed with.
func nvlePrivateInfo(alid uint32, uuid string) []byte {
	blob := make([]byte, 0, nvlePrivateInfoSize)
	blob = binary.BigEndian.AppendUint32(blob, alid)
	name := identity.New("nvle-private-info").String(uuid)
	for i := range nvlePrivateInfoBodyBlocks {
		sum := name.Int(int32(i)).Sum()
		blob = append(blob, sum[:]...)
	}
	return blob
}

// nvlePeerPrivateInfo is the private info of GPU index on this node, or false
// when the node has no UUID for it.
func (d *ConfigurableDevice) nvlePeerPrivateInfo(index int) ([]byte, bool) {
	if index == d.index {
		return nvlePrivateInfo(d.nvlinkAlidOf(index), d.UUID), true
	}
	if index < 0 || index >= len(d.nodeUUIDs) || d.nodeUUIDs[index] == "" {
		return nil, false
	}
	return nvlePrivateInfo(d.nvlinkAlidOf(index), d.nodeUUIDs[index]), true
}

// linkNodeUUIDs gives every GPU the UUIDs of the others on the node, which
// the NVLE key setup checks a peer's private info against. Like
// markSharedBoards it runs once every device exists.
func linkNodeUUIDs(devices []*ConfigurableDevice) {
	uuids := make([]string, len(devices))
	for i, dev := range devices {
		if dev != nil {
			uuids[i] = dev.UUID
		}
	}
	for _, dev := range devices {
		if dev != nil {
			dev.nodeUUIDs = uuids
		}
	}
}

// GetMockNvLinkInfoV3 backs nvmlDeviceGetNvLinkInfo_v3: the v2 answer plus
// whether NVLE is ready. It answers wherever v2 does; a GPU whose NVLE is off
// is never ready.
func (d *ConfigurableDevice) GetMockNvLinkInfoV3() (info NvLinkInfo, ready bool, ret nvml.Return) {
	info, ret = d.GetMockNvLinkInfo()
	if ret != nvml.SUCCESS {
		return NvLinkInfo{}, false, ret
	}
	if d.supportsNvle() {
		if v := d.cfg().NVLinkNvleReady; v != nil {
			ready = *v
		}
	}
	debugLog("[NVML] nvmlDeviceGetNvLinkInfo_v3 -> isNvleReady=%t\n", ready)
	return info, ready, nvml.SUCCESS
}

// SetMockNvlinkNvleReady backs nvmlDeviceSetNvlinkNvleReady_v1. The state is
// recorded in the override document, so every process on the node reads it
// back through nvmlDeviceGetNvLinkInfo_v3.
func (d *ConfigurableDevice) SetMockNvlinkNvleReady(ready bool) nvml.Return {
	if ret := d.nvleGate("nvmlDeviceSetNvlinkNvleReady_v1"); ret != nvml.SUCCESS {
		return ret
	}
	return d.recordNvleWrite("nvmlDeviceSetNvlinkNvleReady_v1", func(w OverrideWriter) error {
		return w.SetNvlinkNvleReady(d.PhysicalIndex(), ready)
	})
}

// recordNvleWrite records an NVLE setter's write and applies it to the device
// before returning, because bring-up reads its own writes straight back while
// other threads may be polling the same GPU.
func (d *ConfigurableDevice) recordNvleWrite(op string, write func(OverrideWriter) error) nvml.Return {
	if ret := recordSetterWrite(op, write); ret != nvml.SUCCESS {
		return ret
	}
	d.applyOwnWrite()
	return nvml.SUCCESS
}

// GetMockNvlinkNvlePrivateInfo backs nvmlDeviceGetNvlinkNvlePrivateInfo_v1.
// The blob is opaque to callers, who pass it back into the key setup; it is
// the same on every call and in every process.
func (d *ConfigurableDevice) GetMockNvlinkNvlePrivateInfo() ([]byte, nvml.Return) {
	if ret := d.nvleGate("nvmlDeviceGetNvlinkNvlePrivateInfo_v1"); ret != nvml.SUCCESS {
		return nil, ret
	}
	blob, _ := d.nvlePeerPrivateInfo(d.index)
	debugLog("[NVML] nvmlDeviceGetNvlinkNvlePrivateInfo_v1 -> %d bytes\n", len(blob))
	return blob, nvml.SUCCESS
}

// SetupMockNvlinkNvleEncryptionKey backs
// nvmlDeviceSetupNvlinkNvleEncryptionKey_v1. The local ALID and private info
// must be this GPU's, and the remote ALID another GPU of the domain. A remote
// GPU on this node must pass its exact private info; one on another node must
// pass a blob of the right size that names the remote ALID, since this node
// does not know that GPU's UUID. Anything else is INVALID_ARGUMENT. An accepted
// setup records that a key exists for the pair.
func (d *ConfigurableDevice) SetupMockNvlinkNvleEncryptionKey(setup NvlinkNvleKeySetup) nvml.Return {
	const op = "nvmlDeviceSetupNvlinkNvleEncryptionKey_v1"
	if ret := d.nvleGate(op); ret != nvml.SUCCESS {
		return ret
	}
	if reason := d.invalidKeySetup(setup); reason != "" {
		debugLog("[NVML] %s(local=%d, remote=%d) -> INVALID_ARGUMENT: %s\n",
			op, setup.LocalAlid, setup.RemoteAlid, reason)
		return nvml.ERROR_INVALID_ARGUMENT
	}
	return d.recordNvleWrite(op, func(w OverrideWriter) error {
		return w.AddNvlinkNvleKeyPeer(d.PhysicalIndex(), setup.RemoteAlid)
	})
}

// invalidKeySetup explains why a key setup is refused, or returns "".
func (d *ConfigurableDevice) invalidKeySetup(setup NvlinkNvleKeySetup) string {
	if setup.LocalAlid != d.nvlinkAlidOf(d.index) {
		return "local ALID is not this GPU's"
	}
	local, _ := d.nvlePeerPrivateInfo(d.index)
	if !slices.Equal(setup.LocalPrivate, local) {
		return "local private info is not this GPU's"
	}
	if setup.RemoteAlid == setup.LocalAlid {
		return "remote ALID is the local GPU"
	}
	if setup.RemoteAlid >= uint32(d.nvlinkDomainSize()) {
		return "remote ALID is outside the NVLink domain"
	}
	if index, ok := d.alidOnNode(setup.RemoteAlid); ok {
		want, known := d.nvlePeerPrivateInfo(index)
		if !known || !slices.Equal(setup.RemotePrivate, want) {
			return "remote private info is not the remote GPU's"
		}
		return ""
	}
	if len(setup.RemotePrivate) != nvlePrivateInfoSize ||
		binary.BigEndian.Uint32(setup.RemotePrivate) != setup.RemoteAlid {
		return "remote private info does not belong to the remote ALID"
	}
	return ""
}

// GetMockNvlinkRemapTableInfo backs nvmlDeviceGetNvlinkRemapTableInfo_v1: the
// GPU's ALID and one FLA and one GPA entry per GPU of the NVLink domain.
func (d *ConfigurableDevice) GetMockNvlinkRemapTableInfo() (NvlinkRemapTableInfo, nvml.Return) {
	if ret := d.nvleGate("nvmlDeviceGetNvlinkRemapTableInfo_v1"); ret != nvml.SUCCESS {
		return NvlinkRemapTableInfo{}, ret
	}
	size := d.nvlinkDomainSize()
	info := NvlinkRemapTableInfo{
		Alid: d.nvlinkAlidOf(d.index),
		Fla:  make([]uint32, size),
		Gpa:  make([]uint32, size),
		Size: uint32(size),
	}
	for i := range size {
		info.Fla[i] = nvlinkRemapFlaBase + uint32(i)*nvlinkRemapStride
		info.Gpa[i] = nvlinkRemapGpaBase + uint32(i)*nvlinkRemapStride
	}
	debugLog("[NVML] nvmlDeviceGetNvlinkRemapTableInfo_v1 -> alid=%d size=%d\n", info.Alid, info.Size)
	return info, nvml.SUCCESS
}

// LockMockNvlinkRemapTable backs nvmlDeviceLockNvlinkRemapTable_v1. The lock
// is recorded in the override document and holds until a GPU reset; locking an
// already locked table succeeds. The mock never disables locking.
func (d *ConfigurableDevice) LockMockNvlinkRemapTable() (locked, lockDisabled bool, ret nvml.Return) {
	const op = "nvmlDeviceLockNvlinkRemapTable_v1"
	if ret := d.nvleGate(op); ret != nvml.SUCCESS {
		return false, false, ret
	}
	if ret := d.recordNvleWrite(op, func(w OverrideWriter) error {
		return w.LockNvlinkRemapTable(d.PhysicalIndex())
	}); ret != nvml.SUCCESS {
		return false, false, ret
	}
	return true, false, nvml.SUCCESS
}
