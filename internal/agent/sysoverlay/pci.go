// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package sysoverlay

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"go.uber.org/zap"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	"github.com/NVIDIA/k8s-test-infra/internal/health"
	"github.com/NVIDIA/k8s-test-infra/internal/pcisysfs"
	"github.com/NVIDIA/k8s-test-infra/internal/syslayer"
)

// FinishStage runs after pcibus renders the tree and before the staging gate
// opens. Consumers can read topology just once at startup. Waiting until
// Apply could leave them without attributes until the next restart.
func (s *Simulator) FinishStage(state *agent.State) {
	s.work.Lock()
	defer s.work.Unlock()
	s.stageFunctionOverrides(state)
	s.pciWanted = s.opts.PCIDiscovery && state.HasPCITopology()
	s.pciReady = false
	// Node daemons bypass the staging gate. Leave their network marker
	// available across reconciles until Apply withdraws the network view.
	withdrawMarker(syslayer.PCIReadyPath(s.host.Root))
	switch {
	case !s.opts.PCIDiscovery:
		s.opts.Board.Set("pci-discovery", health.Probe{OK: true, Reason: "off: no PCI discovery selectors"})
	case !s.pciWanted:
		s.opts.Board.Set("pci-discovery", health.Probe{OK: true, Reason: "off: no PCI topology"})
	default:
		s.preparePCI()
	}
}

func withdrawMarker(marker string) {
	if err := os.Remove(marker); err != nil && !errors.Is(err, fs.ErrNotExist) {
		zap.L().Warn("withdrawing sysfs readiness", zap.String("path", marker), zap.Error(err))
	}
}

// The caller holds work. A missing bus or a refused overlay must leave the
// container runnable with its original sysfs.
func (s *Simulator) preparePCI() {
	layer := syslayer.Dir(s.host.Root)
	if err := s.stagePCI(layer); err != nil {
		s.pciFailure(err)
	}
}

func (s *Simulator) pciFailure(err error) {
	withdrawMarker(syslayer.PCIReadyPath(s.host.Root))
	s.opts.Board.Set("pci-discovery", health.Probe{Reason: err.Error()})
	zap.L().Warn("selected containers keep their original sysfs", zap.Error(err))
}

func (s *Simulator) stagePCI(layer string) error {
	if _, err := os.Stat(s.host.SysPath(syslayer.PCIDevicesRelPath)); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(layer, syslayer.DevicesRelPath), 0o755); err != nil {
		return err
	}
	if err := s.probe(layer); err != nil {
		return err
	}
	_, err := s.renderPCI(layer)
	return err
}

// renderPCI updates the shared roots before their links. Network consumers
// can tolerate a missing lookup link until a retry, but PCI discovery needs both.
func (s *Simulator) renderPCI(layer string) (complete bool, err error) {
	if s.pciReady {
		return true, nil
	}
	// A root complex the tree links to the node's own (pcisysfs.HostLink),
	// and the lookup links into it, are the kernel's: the merged /sys shows
	// them from the node, so the layer holds no copy that would hide them.
	linked := pcisysfs.LinkedRoots(s.host.Root)
	devices := filepath.Join(layer, syslayer.DevicesRelPath)
	if err := syncTree(s.host.RootPath(pcisysfs.SysDevicesRelPath), devices, func(name string) bool {
		return isRootComplex(name) && !linked[name]
	}); err != nil {
		return false, fmt.Errorf("copy the root complexes: %w", err)
	}
	if err := removeEntries(devices, linked); err != nil {
		return false, fmt.Errorf("drop the host's root complexes: %w", err)
	}
	lookup := filepath.Join(layer, syslayer.PCIDevicesRelPath)
	intoHost := func(name string) bool {
		return pcisysfs.LinksIntoHost(s.host.Root, filepath.Join(pcisysfs.PCIDevicesRelPath, name))
	}
	if err := syncTree(s.host.RootPath(pcisysfs.PCIDevicesRelPath), lookup, func(name string) bool { return !intoHost(name) }); err != nil {
		return true, err
	}
	if err := removeEntries(lookup, hostLookups(s.host.RootPath(pcisysfs.PCIDevicesRelPath), intoHost)); err != nil {
		return true, fmt.Errorf("drop the host's lookup links: %w", err)
	}
	if s.pciWanted {
		if err := markReady(syslayer.PCIReadyPath(s.host.Root), s.host.ProcPath(syslayer.BootIDRelPath)); err != nil {
			return true, err
		}
		s.pciReady = true
		s.opts.Board.Set("pci-discovery", health.OK())
	}
	return true, nil
}

func isRootComplex(name string) bool { return strings.HasPrefix(name, "pci") }

// hostLookups are the entries of the rendered lookup directory dir that
// intoHost says link into the node's own root complexes.
func hostLookups(dir string, intoHost func(string) bool) map[string]bool {
	out := map[string]bool{}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return out // no rendered lookups: syncTree reports why
	}
	for _, e := range entries {
		if intoHost(e.Name()) {
			out[e.Name()] = true
		}
	}
	return out
}

// removeEntries removes names from dir: copies the layer made before the
// tree linked them to the node's own, which would hide the kernel's.
func removeEntries(dir string, names map[string]bool) error {
	var errs []error
	for name := range names {
		if err := os.RemoveAll(filepath.Join(dir, name)); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
