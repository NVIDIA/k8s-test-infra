// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package netdev

import "errors"

// errForeignLink is returned for a link with a port's name that Mokka doesn't
// own, such as a real NIC.
var errForeignLink = errors.New("a link with this name exists and is not Mokka's")

// errPortDown is returned for a frame sent to a port that is down, as a port
// moved into another network namespace is until it is set up there. It is the
// port's state, not a fault: the next announcement reaches it once it is up.
var errPortDown = errors.New("the port is down")

// errPortGone is returned for a frame sent to a port whose tap is gone or
// going, as one is when the namespace it was moved into is deleted, until the
// port is created again.
var errPortGone = errors.New("the port's tap is gone")

// links creates and deletes the taps of simulated ports. Each tap is created
// in the node's network namespace and lives as long as the agent holds its
// file descriptor, wherever the tap moves.
type links interface {
	// List returns Mokka's links in the node's namespace, and this agent's
	// taps that left it, by name.
	List() (map[string]link, error)
	// Create makes the tap for a port, replacing a link of Mokka's with
	// that name, and sets it up unless up is false: a port a NIC fault
	// holds down is created down, so it never shows up. It refuses a link
	// that isn't Mokka's with errForeignLink.
	Create(name, mac string, up bool) error
	// SetUp sets a port's tap in the node's namespace administratively up
	// or down, and does nothing when it already is, or when the port has no
	// link there, as one away in a pod has not. It refuses a link that
	// isn't Mokka's with errForeignLink.
	SetUp(name string, up bool) error
	// Delete removes a port's tap, wherever it is, and a link of Mokka's
	// with its name in the node's namespace; a missing one is not an error.
	Delete(name string) error
	// SendLLDP writes an LLDPDU to a port's tap, from the stand-in switch
	// port's MAC to the LLDP multicast address, so the port receives it as
	// a switch port's announcement. A port that is down gets errPortDown.
	SendLLDP(name string, pdu []byte) error
	// Close stops the link watch and closes every tap's file descriptor,
	// which deletes the taps wherever they are.
	Close() error
}

// link is one of Mokka's links in the node's namespace, or a tap of this
// agent's that left it.
type link struct {
	MAC string
	// Held is whether the link is one of the taps this agent holds. One it
	// doesn't hold is left over from an earlier agent, such as a veth from a
	// version before taps, or belongs to another agent.
	Held bool
	// Away is whether the tap is in another network namespace, as when
	// dranet moves a port into a pod; its MAC is then not read.
	Away bool
}

// linkEvent is a change to a port's link.
type linkEvent struct {
	Name string
	// Lost is whether this agent's tap for the port went, wherever it was,
	// as when the namespace it was moved into is deleted; otherwise the
	// event is about a link in the node's namespace.
	Lost bool
	// Deleted is whether the link left the node's namespace, or, with Lost,
	// went altogether; otherwise it was added or changed.
	Deleted bool
	// Up is whether the link just came up with a carrier in the node's
	// namespace.
	Up bool
}
