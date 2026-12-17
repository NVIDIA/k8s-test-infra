// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package nicsysfs

import (
	"fmt"
	"maps"
	"math"
	"path/filepath"
	"slices"
	"strconv"

	"github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	"github.com/NVIDIA/k8s-test-infra/internal/nic/declaration"
	nicstate "github.com/NVIDIA/k8s-test-infra/internal/nic/state"
	"github.com/NVIDIA/k8s-test-infra/internal/rdmadev"
)

// file is one attribute of an entry and its boot value, relative to the
// entry's directory. Whether it is a runtime file is RuntimeOwned's call.
type file struct {
	rel   string
	value string
}

// gidTableLen is how many GID table entries each port shows. A kernel shows
// the whole table, unused entries as zeros, so a run-time writer adds a GID by
// writing an entry that already exists. The device's real gid_tbl_len comes
// from the NIC catalog with #1435.
const gidTableLen = 8

const zeroGID = "0000:0000:0000:0000:0000:0000:0000:0000"

// portGbps is a port's rate in Gb/s: its width times its lane rate, as the
// kernel reports it. A lane speed the declaration doesn't know rates 0.
func portGbps(width int, speed v1alpha1.LaneSpeed) float64 {
	lane, _ := declaration.LaneGbps(speed)
	return float64(width) * lane
}

// The counters a NIC monitor reads; all start at zero.
var (
	portCounters = []string{
		"port_xmit_data", "port_rcv_data", "port_xmit_packets", "port_rcv_packets",
		"port_xmit_discards", "port_rcv_errors", "symbol_error", "link_error_recovery",
		"link_downed", "port_rcv_remote_physical_errors", "port_rcv_switch_relay_errors",
		"local_link_integrity_errors", "excessive_buffer_overrun_errors",
		"VL15_dropped", "port_xmit_constraint_errors", "port_rcv_constraint_errors",
		"port_xmit_wait",
	}
	hwCounters = []string{
		"implied_nak_seq_err", "local_ack_timeout_err", "out_of_sequence",
		"packet_seq_err", "rnr_nak_retry_err", "roce_slow_restart",
	}
	netdevStatistics = []string{
		"rx_bytes", "rx_packets", "rx_errors", "rx_dropped", "rx_crc_errors", "rx_missed_errors",
		"tx_bytes", "tx_packets", "tx_errors", "tx_dropped", "tx_carrier_errors",
	}
)

// carrierChanges is the interface's count of carrier changes, a counter
// outside statistics/.
const carrierChanges = "carrier_changes"

// RDMACounterRel is the file of counter name of an RDMA device's port,
// relative to the device's directory, from the lists the renderer renders:
// ports/<port>/counters/<name> or ports/<port>/hw_counters/<name>. ok is
// false for a counter the renderer doesn't render.
func RDMACounterRel(port int, name string) (rel string, ok bool) {
	dir := filepath.Join("ports", strconv.Itoa(port))
	switch {
	case slices.Contains(portCounters, name):
		return filepath.Join(dir, "counters", name), true
	case slices.Contains(hwCounters, name):
		return filepath.Join(dir, "hw_counters", name), true
	}
	return "", false
}

// NetdevCounterRel is the file of counter name of an interface, relative to
// its directory: carrier_changes, or statistics/<name>. ok is false for a
// counter the renderer doesn't render.
func NetdevCounterRel(name string) (rel string, ok bool) {
	switch {
	case name == carrierChanges:
		return name, true
	case slices.Contains(netdevStatistics, name):
		return filepath.Join("statistics", name), true
	}
	return "", false
}

// portCounterBits are the widths the kernel reads the port counters at
// from the PMA's PortCounters attribute (drivers/infiniband/core/sysfs.c,
// PORT_PMA_ATTR(name, counter, width, offset)): link_downed is
// PORT_PMA_ATTR(link_downed, 2, 8, 56), so it never shows more than 255.
// The data and packet counters aren't here: on a port whose PMA has
// extended counters, as mlx5's has, the kernel reads them at 64 bits
// (PORT_PMA_ATTR_EXT). IBA counters stop at their maximum rather than wrap.
var portCounterBits = map[string]int{
	"symbol_error":                    16,
	"link_error_recovery":             8,
	"link_downed":                     8,
	"port_rcv_errors":                 16,
	"port_rcv_remote_physical_errors": 16,
	"port_rcv_switch_relay_errors":    16,
	"port_xmit_discards":              16,
	"port_xmit_constraint_errors":     8,
	"port_rcv_constraint_errors":      8,
	"local_link_integrity_errors":     4,
	"excessive_buffer_overrun_errors": 4,
	"VL15_dropped":                    16,
	"port_xmit_wait":                  32,
}

// CounterBits is the width the node's file shows counter name of kind at:
// a port counter's from the kernel's PMA table, 64 for every other
// counter.
func CounterBits(kind Kind, name string) int {
	if b, ok := portCounterBits[name]; ok && kind == RDMA {
		return b
	}
	return 64
}

// CounterMax is the largest value counter name of kind shows; a counter
// stops there, as the hardware's does.
func CounterMax(kind Kind, name string) uint64 {
	if b := CounterBits(kind, name); b < 64 {
		return 1<<b - 1
	}
	return math.MaxUint64
}

// RDMACounters are the counters the renderer renders for each RDMA port.
func RDMACounters() []string { return slices.Concat(portCounters, hwCounters) }

// NetdevCounters are the counters the renderer renders for each interface.
func NetdevCounters() []string { return slices.Concat([]string{carrierChanges}, netdevStatistics) }

// verbsFiles are the attributes of verbs device n, which serves d: its RDMA
// device, the uverbs ABI, and the character device's number, which
// libibverbs opens by. The number is the one the ib simulator gives
// /dev/infiniband/uverbsN, on Mokka's own major (see package rdmadev).
func verbsFiles(n int, d *nicstate.RDMADevice) []file {
	return []file{
		{rel: "ibdev", value: d.Name},
		{rel: "abi_version", value: "1"},
		{rel: "dev", value: rdmadev.Verbs(n).String()},
	}
}

// rdmaFiles are an RDMA device's attributes at boot: identity from the
// state, each port as the driver brings it up, before a subnet manager or an
// address assignment changes anything.
func rdmaFiles(d *nicstate.RDMADevice, host string) []file {
	desc := ""
	if host != "" {
		desc = host + " " + d.Name
	}
	files := []file{
		{rel: "node_desc", value: desc},
		{rel: "node_type", value: d.NodeType},
		{rel: "node_guid", value: d.NodeGUID},
		{rel: "sys_image_guid", value: d.SystemImageGUID},
	}
	for _, k := range slices.Sorted(maps.Keys(d.Attributes)) {
		files = append(files, file{rel: k, value: d.Attributes[k]})
	}
	for _, p := range d.Ports {
		port := filepath.Join("ports", strconv.Itoa(p.Number))
		at := func(rel string) string { return filepath.Join(port, rel) }
		layer := nicstate.LinkLayerEthernet
		if p.Technology == v1alpha1.NICTechnologyIB {
			layer = nicstate.LinkLayerInfiniBand
		}
		files = append(files,
			file{rel: at("link_layer"), value: layer},
			file{rel: at("rate"), value: fmt.Sprintf("%s Gb/sec (%dX %s)", strconv.FormatFloat(portGbps(int(p.Width), p.LaneSpeed), 'f', -1, 64), p.Width, p.LaneSpeed)},
			file{rel: at("cap_mask"), value: p.CapMask},
			// The port as the driver brings it up; NIC faults change
			// both at run time.
			file{rel: at("state"), value: "4: ACTIVE"},
			file{rel: at("phys_state"), value: "5: LinkUp"},
			file{rel: at("pkeys/0"), value: "0xffff"},
			// Subnet manager values: a port boots without them.
			file{rel: at("lid"), value: "0x0"},
			file{rel: at("sm_lid"), value: "0x0"},
			file{rel: at("sm_sl"), value: "0"},
			file{rel: at("lid_mask_count"), value: strconv.Itoa(int(p.LMC))},
		)
		gids := map[int]nicstate.GID{}
		for _, g := range p.GIDs {
			gids[g.Index] = g
		}
		for i := range gidTableLen {
			g, ok := gids[i]
			addr := zeroGID
			if ok {
				addr = g.Address
			}
			files = append(files,
				file{rel: at(fmt.Sprintf("gids/%d", i)), value: addr},
				file{rel: at(fmt.Sprintf("gid_attrs/types/%d", i)), value: g.Type},
				file{rel: at(fmt.Sprintf("gid_attrs/ndevs/%d", i)), value: g.Netdev},
			)
		}
		for _, c := range portCounters {
			files = append(files, file{rel: at("counters/" + c), value: "0"})
		}
		for _, c := range hwCounters {
			files = append(files, file{rel: at("hw_counters/" + c), value: "0"})
		}
	}
	return files
}

// netdevFiles are a netdev's attributes at boot.
func netdevFiles(n *nicstate.Netdev) []file {
	// The driver's default MTUs: Ethernet's, and IPoIB's datagram mode on a
	// 2048-byte IB MTU.
	typ, mtu := "1", "1500"
	if n.LinkLayer == nicstate.LinkLayerInfiniBand {
		typ, mtu = "32", "2044"
	}
	files := []file{
		{rel: "address", value: n.Address},
		{rel: "type", value: typ},
		{rel: "mtu", value: mtu},
		{rel: "duplex", value: "full"},
		{rel: "dev_id", value: "0x0"},
		{rel: "dev_port", value: strconv.Itoa(int(n.DevPort))},
		{rel: "speed", value: strconv.Itoa(int(portGbps(int(n.Width), n.LaneSpeed) * 1000))},
		{rel: "operstate", value: "up"},
		{rel: "carrier", value: "1"},
		{rel: carrierChanges, value: "0"},
	}
	if n.PhysPortName != "" {
		files = append(files, file{rel: "phys_port_name", value: n.PhysPortName})
	}
	if n.SwitchID != "" {
		files = append(files, file{rel: "phys_switch_id", value: n.SwitchID})
	}
	for _, c := range netdevStatistics {
		files = append(files, file{rel: "statistics/" + c, value: "0"})
	}
	return files
}
