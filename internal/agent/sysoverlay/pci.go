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
	if err := syncTree(s.host.RootPath(pcisysfs.SysDevicesRelPath), filepath.Join(layer, syslayer.DevicesRelPath), isRootComplex); err != nil {
		return false, fmt.Errorf("copy the root complexes: %w", err)
	}
	if err := syncTree(s.host.RootPath(pcisysfs.PCIDevicesRelPath), filepath.Join(layer, syslayer.PCIDevicesRelPath), func(string) bool { return true }); err != nil {
		return true, err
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
