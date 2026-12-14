// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package engine

import (
	"encoding/binary"
	"errors"
	"strings"

	"github.com/NVIDIA/k8s-test-infra/internal/identity"
)

// IdentityDeriveNode makes every identity a profile hard-codes unique to the
// node: GPU UUIDs, board serials and, for a node a topology places in a rack,
// the chassis serial, slot and tray. Empty leaves the profile's values alone,
// which is what a cluster of one node, or one release per node, wants.
const IdentityDeriveNode = "node"

// EnvIdentityDerive is the environment variable the node agent reads for its
// --identity-derive flag. The agent derives the config it stages, which every
// NVML reader on the node loads, so the library itself never derives.
const EnvIdentityDerive = "MOKKA_IDENTITY_DERIVE"

const (
	// nvl72ComputeTrays is how many compute trays a rack holds.
	nvl72ComputeTrays = 18

	// serialDigits is how many trailing digits of a serial are replaced. The
	// leading digits stay, so a derived serial still looks like the family of
	// board the profile models, while 10^9 values keep a cluster of thousands
	// of boards collision-free in practice.
	serialDigits = 9
)

// ApplyNodeIdentity rewrites the identities cfg hard-codes so that no two nodes
// running the same profile report the same one. It is a pure function of the
// node name, the profile and the topology, so a restart or a second agent
// derives the same values and nothing needs coordinating.
//
// topo is optional. A node the topology places in a domain also gets the
// domain's chassis serial and a tray and slot from its position in the domain;
// without one those fields stay as the profile has them, because a chassis is
// shared by the nodes of a rack and nothing says which nodes those are.
func ApplyNodeIdentity(cfg *YAMLConfig, nodeName string, topo *TopologyDocument) error {
	if nodeName == "" {
		return errors.New("deriving node identity needs the node name (NODE_NAME)")
	}
	for i := range cfg.Devices {
		dev := &cfg.Devices[i]
		if dev.UUID != "" {
			dev.UUID = derivedUUID(nodeName, dev.UUID)
		}
		if dev.Serial != "" {
			dev.Serial = derivedSerial(nodeName, dev.Serial)
		}
	}
	if cfg.DeviceDefaults.Serial != "" {
		cfg.DeviceDefaults.Serial = derivedSerial(nodeName, cfg.DeviceDefaults.Serial)
	}

	applyPlatformPosition(cfg, nodeName, topo)
	return nil
}

// applyPlatformPosition places the node in its rack: one chassis per topology
// domain, one tray per node of the domain. A device entry that sets its own
// platform fields replaces the default for that field, so those are placed too.
func applyPlatformPosition(cfg *YAMLConfig, nodeName string, topo *TopologyDocument) {
	if topo == nil {
		return
	}
	domain, position, ok := topo.PositionOf(nodeName)
	if !ok {
		return
	}
	defaults := cfg.DeviceDefaults.Platform
	var defaultTray, defaultSlot uint8
	if defaults != nil {
		defaultTray, defaultSlot = defaults.TrayIndex, defaults.SlotNumber
	}
	if position > nvl72ComputeTrays {
		warnLog("[CONFIG] identity: node %s is node %d of domain %q, past the %d compute trays of a rack; keeping the profile's slot and tray\n",
			nodeName, position, domain.Name, nvl72ComputeTrays)
	}

	if defaults != nil {
		placeInRack(defaults, defaultTray, defaultSlot, domain, position)
	}
	for i := range cfg.Devices {
		if p := cfg.Devices[i].Platform; p != nil {
			// The device's tray and slot count against the defaults it leaves unset.
			tray, slot := defaultTray, defaultSlot
			if p.TrayIndex != 0 {
				tray = p.TrayIndex
			}
			if p.SlotNumber != 0 {
				slot = p.SlotNumber
			}
			placeInRack(p, tray, slot, domain, position)
		}
	}
}

// placeInRack rewrites the rack fields p sets. The slot keeps the offset from
// the tray the profile was captured with (tray, slot). Slots count the switch
// trays that sit between compute trays, and that gap differs between racks (the
// captured VR NVL72 tray 3 is in slot 4, the GB200 profile's tray 11 in slot
// 21), so the offset is data rather than a layout this code could get wrong.
// Slots stay unique and the node at the captured tray reports exactly the
// captured slot; trays on the other side of the switch trays are off by the gap.
func placeInRack(p *PlatformConfig, tray, slot uint8, domain TopologyDomain, position int) {
	if p.ChassisSerialNumber != "" {
		p.ChassisSerialNumber = derivedSerial(domain.UUID, p.ChassisSerialNumber)
	}
	if position > nvl72ComputeTrays {
		return
	}
	offset := int(slot) - int(tray)
	if p.SlotNumber != 0 {
		p.SlotNumber = uint8(max(position+offset, 1)) //nolint:gosec // position <= 18, offset is a uint8 difference
	}
	if p.TrayIndex != 0 {
		p.TrayIndex = uint8(position) //nolint:gosec // position <= 18
	}
}

// PositionOf returns the domain holding node and its 1-based position among
// the domain's nodes, counting cliques in the order the document lists them.
func (t *TopologyDocument) PositionOf(node string) (TopologyDomain, int, bool) {
	for _, domain := range t.Domains {
		position := 0
		for _, clique := range domain.Cliques {
			for _, n := range clique.Nodes {
				position++
				if n == node {
					return domain, position, true
				}
			}
		}
	}
	return TopologyDomain{}, 0, false
}

// derivedUUID keeps the prefixed UUID shape NVML reports. The original is part
// of the name, so the GPUs of one node stay distinct from each other and two
// profiles on one node do not collide.
func derivedUUID(nodeName, original string) string {
	prefix, _, found := strings.Cut(original, "-")
	if !found {
		prefix = "GPU"
	}
	return prefix + "-" + identity.New("gpu-uuid").String(nodeName).String(original).UUID()
}

// derivedSerial replaces the last digits of original. Boards that share a
// serial in the profile, such as the two GPUs of a Grace superchip, still
// share one afterwards, because the original is the only varying input.
func derivedSerial(scope, original string) string {
	keep := max(len(original)-serialDigits, 0)
	sum := identity.New("gpu-serial").String(scope).String(original).Sum()
	value := binary.BigEndian.Uint64(sum[:8])
	tail := make([]byte, len(original)-keep)
	for i := len(tail) - 1; i >= 0; i-- {
		tail[i] = byte('0' + value%10)
		value /= 10
	}
	return original[:keep] + string(tail)
}
