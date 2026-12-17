// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package hostnic

import (
	"fmt"
	"slices"
	"strings"

	"go.uber.org/zap"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	"github.com/NVIDIA/k8s-test-infra/internal/pcisysfs"
)

// v3Keyword is the VPD keyword consumers pair a NIC with its Data Direct
// function by: the ASIC's UUID.
const v3Keyword = "V3"

// assignV3s gives each host NIC in bound whose slot pairs by V3 (v3Slots)
// and whose V3 is missing, or shared with another Mellanox network device of
// the host, bound or not, its slot's V3 (slotV3, the one a simulated NIC in
// the slot has), so each slot pairs by a V3 of its own. A NIC in a slot that
// pairs by nothing keeps the host's V3, or none, and needs nothing. Some hosts give every NIC the same V3, such as emulated
// ConnectX NICs whose VPD is one fixed image; every GPU's Data Direct
// function would then match every NIC, and a NIC no binding names still
// shows in the merged /sys. hostV3s is the host's devices by V3 (HostV3s);
// bound's devices count even when it is nil. Mokka's /sys view shows the
// slot's V3 in each function's vpd: the host's own bytes with only V3
// replaced (agent.HostFunction.VPD). devices are bound's devices, in the
// same order. A NIC with a unique V3 keeps it. The problems name the NICs
// this can't help, which keep the host's V3.
func assignV3s(bound []agent.HostNIC, devices []Device, slotV3 map[string]string, v3Slots map[string]bool, hostV3s map[string][]string) []string {
	owners := map[string]map[string]bool{}
	own := func(v3, dev string) {
		if v3 == "" {
			return
		}
		if owners[v3] == nil {
			owners[v3] = map[string]bool{}
		}
		owners[v3][dev] = true
	}
	for v3, devs := range hostV3s {
		for _, dev := range devs {
			own(v3, dev)
		}
	}
	for _, hn := range bound {
		own(hn.HostV3, hn.Address)
	}
	var problems []string
	for i := range bound {
		hn := &bound[i]
		if !needsSlotV3(*hn, v3Slots, owners) {
			continue
		}
		if p := giveSlotV3(hn, devices[i], slotV3[hn.Slot]); p != "" {
			problems = append(problems, p)
		}
	}
	return problems
}

// needsSlotV3 reports whether hn's slot pairs by V3 (v3Slots) while hn's
// own V3 is missing or held by another host device (owners, by V3).
func needsSlotV3(hn agent.HostNIC, v3Slots map[string]bool, owners map[string]map[string]bool) bool {
	return v3Slots[hn.Slot] && (hn.HostV3 == "" || len(owners[hn.HostV3]) > 1)
}

// giveSlotV3 makes hn, whose V3 is missing or shared, pair by v3, its
// slot's, on d, its device. It says why when it can't: the slot declares no
// V3, or no function of d has a vpd file that can carry it.
func giveSlotV3(hn *agent.HostNIC, d Device, v3 string) string {
	why, outcome := "has no VPD V3", "its GPUs pair with no NIC"
	if hn.HostV3 != "" {
		why, outcome = "shares its VPD V3 with another host NIC", "pairing by V3 is ambiguous"
	}
	if v3 == "" {
		return fmt.Sprintf("%s: %s %s, and the slot declares none, so %s", hn.Slot, hn.Address, why, outcome)
	}
	errs := showV3(hn, d, v3)
	if !slices.ContainsFunc(hn.Functions, func(f agent.HostFunction) bool { return f.VPD != nil }) {
		cause := "no vpd file to show Mokka's in"
		if len(errs) > 0 {
			cause = "no vpd file Mokka can show its V3 in (" + strings.Join(errs, "; ") + ")"
		}
		return fmt.Sprintf("%s: %s %s and %s, so %s", hn.Slot, hn.Address, why, cause, outcome)
	}
	if len(errs) > 0 {
		zap.L().Warn("some functions of a host NIC show the host's V3", zap.String("slot", hn.Slot), zap.Strings("errors", errs))
	}
	hn.V3, hn.MokkaV3 = v3, true
	return ""
}

// showV3 sets the vpd each function of hn shows to the host's with v3 for
// its V3; d is hn's device, its functions in the same order. A function
// without a vpd file gets none, and one whose file can't carry v3 is named
// in the errors.
func showV3(hn *agent.HostNIC, d Device, v3 string) []string {
	var errs []string
	for j, f := range d.Functions {
		if f.RawVPD == nil {
			continue
		}
		b, err := pcisysfs.SetVPDKeyword(f.RawVPD, v3Keyword, v3)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", f.Address, err))
			continue
		}
		hn.Functions[j].VPD = b
	}
	return errs
}

// mokkaV3Summary says which slots show Mokka's V3 and why, such as "Mokka V3
// on nic0, nic1 (host V3 shared)"; empty when none does.
func mokkaV3Summary(bound []agent.HostNIC) []string {
	var shared, missing []string
	for _, hn := range bound {
		switch {
		case !hn.MokkaV3:
		case hn.HostV3 == "":
			missing = append(missing, hn.Slot)
		default:
			shared = append(shared, hn.Slot)
		}
	}
	var out []string
	if len(shared) > 0 {
		out = append(out, "Mokka V3 on "+strings.Join(shared, ", ")+" (host V3 shared)")
	}
	if len(missing) > 0 {
		out = append(out, "Mokka V3 on "+strings.Join(missing, ", ")+" (no host V3)")
	}
	return out
}
