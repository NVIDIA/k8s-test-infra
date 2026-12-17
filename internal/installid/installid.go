// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Package installid is the marker that names the install of Mokka the node's
// state belongs to, and the guard a writer of install-owned state checks
// before it writes (MEP-0020 D8). Package install, in the agent, claims the
// node; this package has no dependencies, so the packages that write
// install-owned state, such as nicsysfs, can check the marker themselves.
package installid

import (
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
)

// RelPath is the marker below the agent's host path that names the install
// the node's state belongs to.
const RelPath = "state/install-id"

// own is the install this process claimed the node for; empty until it has.
var own atomic.Value

// SetOwn records id as the install this process claimed the node for.
func SetOwn(id string) { own.Store(id) }

// Own is the install this process claimed the node for; empty when it never
// learned or claimed one.
func Own() string {
	id, _ := own.Load().(string)
	return id
}

// Read is the install the marker below root names; empty when there is no
// marker or it can't be read.
func Read(root string) string {
	b, err := os.ReadFile(filepath.Join(root, RelPath))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// Foreign returns the install the marker below root names when that is
// another install than this process's own: an agent still shutting down
// after an uninstall, with the next install's agent already started on the
// node. Such an agent must not write install-owned state, or it brings back
// what the new install dropped. It fails open: with no own install, or no
// marker, it reports none.
func Foreign(root string) (string, bool) {
	id := Own()
	if id == "" {
		return "", false
	}
	if marker := Read(root); marker != "" && marker != id {
		return marker, true
	}
	return "", false
}
