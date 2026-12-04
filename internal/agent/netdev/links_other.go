// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

//go:build !linux

package netdev

import "errors"

// openLinks is Linux-only: the node agent only runs there. This keeps the
// package building on a contributor's non-Linux machine.
func openLinks(string, chan<- linkEvent) (links, error) {
	return nil, errors.New("network ports need Linux")
}
