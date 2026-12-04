// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package health

import "sync"

// Board holds components that report a degraded surface without failing the
// probe they are served on: a part sets its entry, and Merge adds every entry
// to a composite probe's Components while leaving its OK untouched.
type Board struct {
	mu      sync.RWMutex
	entries map[string]Probe
}

// Setter publishes components on a Board. It is all a part that reports
// its own components gets, so it can't change or read another part's.
type Setter interface {
	Set(name string, p Probe)
}

var _ Setter = (*Board)(nil)

// NewBoard returns an empty Board.
func NewBoard() *Board { return &Board{entries: map[string]Probe{}} }

// Set publishes the named component's current state.
func (b *Board) Set(name string, p Probe) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.entries[name] = p
}

// Merge adds every entry to into.Components, overriding an entry of the same
// name, and never changes into.OK.
func (b *Board) Merge(into *Probe) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if len(b.entries) == 0 {
		return
	}
	if into.Components == nil {
		into.Components = make(map[string]Probe, len(b.entries))
	}
	for name, p := range b.entries {
		into.Components[name] = p
	}
}
