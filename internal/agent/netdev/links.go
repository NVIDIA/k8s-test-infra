// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package netdev

import "errors"

// errForeignLink is returned for a link with a port's name that Mokka doesn't
// own, such as a real NIC.
var errForeignLink = errors.New("a link with this name exists and is not Mokka's")

// links creates and deletes the veth pairs of simulated ports: the node end
// in the node's network namespace, the far end, under the same name, in a
// namespace that lives as long as the links do.
type links interface {
	// List returns Mokka's links in the node's namespace, by name.
	List() (map[string]link, error)
	// Create makes the pair for a port, replacing a link of Mokka's with
	// that name. It refuses a link that isn't Mokka's with errForeignLink.
	Create(name, mac string) error
	// Delete removes the pair of a port, wherever its node end is; a missing
	// one is not an error.
	Delete(name string) error
	// SendLLDP sends an LLDPDU out of a port's far end, from the far end's
	// MAC to the LLDP multicast address, so the node end receives it as a
	// switch port's announcement.
	SendLLDP(name string, pdu []byte) error
	// Close stops the link watch and releases the far ends' namespace,
	// which takes every pair still in it with it.
	Close() error
}

// link is one of Mokka's links in the node's namespace, or a far end whose
// node end left it.
type link struct {
	MAC string
	// Paired is whether its far end is in the namespace this agent holds.
	// One that isn't is left over from an earlier agent.
	Paired bool
	// Away is whether the node end is in another network namespace, as when
	// dranet moves a port into a pod; its MAC is then unknown.
	Away bool
}

// linkEvent is a change to a port's link on either end.
type linkEvent struct {
	Name string
	// Far is whether the far end changed, rather than the node end.
	Far bool
	// Deleted is whether the link left the namespace; otherwise it was
	// added or changed.
	Deleted bool
	// Running is whether the link is up with a carrier.
	Running bool
}
