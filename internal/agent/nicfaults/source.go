// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package nicfaults

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/NVIDIA/k8s-test-infra/internal/nic/faults"
)

// DefaultInterval is how often the source reads the fault document: twice a
// second, so a fault nvml-mock-ctl writes shows within a second.
const DefaultInterval = 500 * time.Millisecond

// Source is the node agent's one reader of the NIC fault document. Every
// part of the agent that shows a fault follows its snapshot rather than
// reading the document itself, so there is one parser, one version check,
// and one place to merge another source of faults later.
type Source struct {
	path    string
	changed chan struct{}

	// refreshMu orders Refresh calls, read through save, so an older read
	// never replaces a newer one.
	refreshMu sync.Mutex

	mu sync.Mutex
	// raw is the document as last read; nil for none.
	raw  []byte
	read bool
	snap Snapshot
}

// Snapshot is the NIC faults in force as the source last read them.
type Snapshot struct {
	// Doc is the last document that parsed, shared by every follower, which
	// must not change it. Nil until one parsed: with no document read, the
	// node's ports stay as they are.
	Doc *faults.Doc
	// Err says why the document on the node is not the one in force, such as
	// a version a newer Mokka wrote; nil when it is.
	Err error
}

// NewSource returns a source for the document at path. It reads nothing
// until Refresh.
func NewSource(path string) *Source {
	return &Source{path: path, changed: make(chan struct{}, 1)}
}

// Changed receives a value after a Refresh that changed the snapshot.
// Changes coalesce: a follower reads the latest snapshot.
func (s *Source) Changed() <-chan struct{} { return s.changed }

// Snapshot is the faults in force.
func (s *Source) Snapshot() Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snap
}

// Refresh reads the document and reports whether the snapshot changed. A
// document that can't be read or parsed leaves the faults last read in
// force and says why, so a bad edit or a newer document never heals a port
// that a fault holds down.
func (s *Source) Refresh() bool {
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	data, err := os.ReadFile(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		data, err = nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil && s.read && s.snap.Err == nil && bytes.Equal(data, s.raw) {
		return false
	}
	prev := s.snap
	next := Snapshot{Doc: prev.Doc}
	switch {
	case err != nil:
		next.Err = fmt.Errorf("read the NIC fault document: %w; the faults last read stay in force", err)
	default:
		doc, perr := faults.Parse(data)
		if perr != nil {
			next.Err = fmt.Errorf("NIC fault document %s: %w; the faults last read stay in force", s.path, perr)
			break
		}
		next.Doc = doc
		s.raw, s.read = data, true
	}
	if sameSnapshot(prev, next) {
		return false
	}
	s.snap = next
	if next.Err != nil {
		zap.L().Warn("NIC fault document not applied", zap.Error(next.Err))
	} else {
		zap.L().Info("NIC fault document read", zap.String("path", s.path),
			zap.Int("ports", len(next.Doc.Ports)), zap.Int("netdevs", len(next.Doc.Netdevs)),
			zap.Int("counters", len(next.Doc.Counters)), zap.Int("missingCharDevices", len(next.Doc.MissingCharDevices)))
	}
	select {
	case s.changed <- struct{}{}:
	default:
	}
	return true
}

// MissingCharDevices are the RDMA devices whose character devices the faults
// in force take away; none before a document parsed.
func (s Snapshot) MissingCharDevices() []string {
	if s.Doc == nil {
		return nil
	}
	return s.Doc.MissingCharDeviceNames()
}

func sameSnapshot(a, b Snapshot) bool {
	if (a.Err == nil) != (b.Err == nil) || (a.Err != nil && a.Err.Error() != b.Err.Error()) {
		return false
	}
	if a.Doc == nil || b.Doc == nil {
		return a.Doc == b.Doc
	}
	return slices.Equal(a.Doc.Ports, b.Doc.Ports) && slices.Equal(a.Doc.Netdevs, b.Doc.Netdevs) &&
		slices.EqualFunc(a.Doc.Counters, b.Doc.Counters, sameCounter) &&
		slices.Equal(a.Doc.MissingCharDevices, b.Doc.MissingCharDevices)
}

// sameCounter compares Since as an instant, which == on time.Time doesn't.
func sameCounter(a, b faults.CounterFault) bool {
	since := a.Since.Equal(b.Since)
	a.Since, b.Since = time.Time{}, time.Time{}
	return since && a == b
}
