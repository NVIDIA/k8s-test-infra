// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package netdev

import (
	"context"
	"errors"
)

// DefaultLLDPSocket is where the node's lldpd listens for lldpcli: a
// directory of Mokka's own, so it never meets a node's own lldpd at
// /run/lldpd.socket, or Debian's chroot at /run/lldpd.
const DefaultLLDPSocket = "/run/nvml-mock/lldpd/lldpd.socket"

// lldpdRunner runs the node's lldpd; tests replace it.
type lldpdRunner interface {
	// Start runs lldpd on ifaces and returns once its socket answers, or
	// ctx ends. The returned channel gets lldpd's exit.
	Start(ctx context.Context, ifaces []string) (<-chan error, error)
	// SetInterfaces sets the running lldpd's interface pattern to ifaces
	// without starting it again, so the ports that stay keep their
	// neighbors.
	SetInterfaces(ctx context.Context, ifaces []string) error
	// Stop ends the running lldpd, if any, and removes its socket.
	Stop()
	// Neighbors lists the neighbors lldpd holds, by the node's port.
	Neighbors(ctx context.Context) (map[string][]neighbor, error)
}

// lldpdOptions configures the node's lldpd.
type lldpdOptions struct {
	// NodeNetNS is the node's network namespace, where lldpd runs.
	NodeNetNS string
	// Socket is lldpd's control socket.
	Socket string
	// SocketGroup is the group the socket gets, with mode 0660.
	SocketGroup int
	// SystemName is the name lldpd announces for the node.
	SystemName string
}

// errCleanExit stands for lldpd's exit with status 0, which it only takes
// when told to stop.
var errCleanExit = errors.New("exit status 0")

// exitError is lldpd's exit as an error, a clean exit included.
func exitError(err error) error {
	if err == nil {
		return errCleanExit
	}
	return err
}
