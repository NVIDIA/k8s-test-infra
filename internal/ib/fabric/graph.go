// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Package fabric models the mock InfiniBand subnet for SMP synthesis.
package fabric

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/NVIDIA/k8s-test-infra/internal/ib/gid"
	"github.com/NVIDIA/k8s-test-infra/internal/ib/protocol"
	"github.com/NVIDIA/k8s-test-infra/internal/ib/registry"
)

// Port is one HCA port in the fabric graph.
type Port struct {
	PortGUID string
	NodeGUID string
	LID      uint16
	CAName   string
	// Num is the port's number on its device, from 1, and NumPorts how many
	// ports the graph holds of that device (same NodeGUID).
	Num      int
	NumPorts int
	NodeName string
	PodIP    string
	Local    bool
}

// Graph holds all known ports and full-mesh neighbor rules.
type Graph struct {
	ports  []Port
	byLID  map[uint16]Port
	byGUID map[string]Port
}

// addressed reports whether p has a LID: a RoCE port, or an InfiniBand port
// before the sweep, has none, and 0xFFFF is the permissive LID.
func addressed(p Port) bool { return p.LID != 0 && p.LID != 0xffff }

// inSubnet reports whether p takes part in the InfiniBand subnet: it has a
// LID, or no port in the graph has one, as on a node whose ports are all
// RoCE and are served the legacy way.
func (g *Graph) inSubnet(p Port) bool { return addressed(p) || len(g.byLID) == 0 }

// Build merges local sysfs ports and registered peer ports.
func Build(local []protocol.PortAdvert, peers map[string]registry.Peer) *Graph {
	ports := make([]Port, 0, len(local)+len(peers))
	for _, p := range local {
		ports = append(ports, Port{
			PortGUID: p.PortGUID,
			NodeGUID: coalesceGUID(p.NodeGUID, p.PortGUID),
			LID:      p.LID,
			CAName:   p.CAName,
			Num:      max(p.Port, 1),
			Local:    true,
		})
	}
	for guid, peer := range peers {
		ports = append(ports, Port{
			PortGUID: guid,
			NodeGUID: coalesceGUID(peer.NodeGUID, guid),
			LID:      peer.LID,
			CAName:   peer.CAName,
			Num:      max(peer.Port, 1),
			NodeName: peer.NodeName,
			PodIP:    peer.PodIP,
			Local:    false,
		})
	}
	perNode := map[string]int{}
	for _, p := range ports {
		perNode[p.NodeGUID]++
	}
	for i := range ports {
		ports[i].NumPorts = perNode[ports[i].NodeGUID]
	}
	slices.SortFunc(ports, func(a, b Port) int {
		return cmp.Compare(a.PortGUID, b.PortGUID)
	})
	g := &Graph{
		ports:  ports,
		byLID:  make(map[uint16]Port, len(ports)),
		byGUID: make(map[string]Port, len(ports)),
	}
	for _, p := range ports {
		if addressed(p) {
			g.byLID[p.LID] = p
		}
		g.byGUID[p.PortGUID] = p
	}
	return g
}

// Ports returns all ports in the graph.
func (g *Graph) Ports() []Port {
	return append([]Port(nil), g.ports...)
}

// ByLID looks up a port by LID.
func (g *Graph) ByLID(lid uint16) (Port, bool) {
	p, ok := g.byLID[lid]

	return p, ok
}

// MasterSM returns the fabric's master subnet manager: the lowest-PortGUID port
// in the subnet, so never a RoCE port beside InfiniBand ones. There is no election protocol — every pod that has converged on
// the same peer set picks the same port, so sminfo reports one identity fabric
// wide. Pods disagree only during the pre-REGISTER convergence window.
//
// Assumes a CA-only graph. A synthetic switch node would have to be excluded
// here to keep the elected SM an HCA port.
func (g *Graph) MasterSM() (Port, bool) {
	for _, p := range g.ports {
		if g.inSubnet(p) {
			return p, true
		}
	}
	return Port{}, false
}

// ByCAPort returns the local port num of an HCA, such as mlx5_0's port 1.
func (g *Graph) ByCAPort(caName string, num int) (Port, bool) {
	for _, p := range g.ports {
		if p.CAName == caName && p.Num == num && p.Local {
			return p, true
		}
	}
	return Port{}, false
}

// Sibling returns port num of p's device, which is p itself when it is that
// port; false when the graph holds no such port.
func (g *Graph) Sibling(p Port, num int) (Port, bool) {
	if p.Num == num {
		return p, true
	}
	for _, q := range g.ports {
		if q.NodeGUID == p.NodeGUID && q.Local == p.Local && q.Num == num {
			return q, true
		}
	}
	return Port{}, false
}

// ByCAName returns the first local port for an HCA name (e.g. mlx5_0).
func (g *Graph) ByCAName(caName string) (Port, bool) {
	for _, p := range g.ports {
		if p.CAName == caName && p.Local {
			return p, true
		}
	}
	return Port{}, false
}

// coalesceGUID is a port's node GUID: the one its device advertised, or, for a
// device that advertised none, one derived from the port GUID.
func coalesceGUID(nodeGUID, portGUID string) string {
	if nodeGUID != "" {
		return gid.NormalizePortGUID(nodeGUID)
	}
	return nodeGUIDFromPortGUID(portGUID)
}

// nodeGUIDFromPortGUID derives CA node_guid from port_guid (clear port U/L bit).
// That matches the legacy tree only: a NIC slot's first port carries the node
// GUID itself and its other ports their own GUIDs.
func nodeGUIDFromPortGUID(portGUID string) string {
	n := gid.NormalizePortGUID(portGUID)
	parts := strings.Split(n, ":")
	if len(parts) != 4 {
		return n
	}
	var last uint64
	if _, err := fmt.Sscanf(parts[3], "%x", &last); err != nil {
		return n
	}
	last &^= 1
	parts[3] = fmt.Sprintf("%04x", last&0xffff)
	return strings.Join(parts, ":")
}
