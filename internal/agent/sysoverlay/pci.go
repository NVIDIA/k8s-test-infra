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
	"github.com/NVIDIA/k8s-test-infra/internal/pcisysfs"
	"github.com/NVIDIA/k8s-test-infra/internal/syslayer"
)

// FinishStage runs after pcibus renders the tree and before the staging gate
// opens. The GPU plugin reads topology at startup, so waiting until Apply can
// leave it without attributes for the lifetime of the container.
func (s *Simulator) FinishStage(state *agent.State) {
	s.work.Lock()
	defer s.work.Unlock()
	s.pciWanted = s.opts.StagingLockPath != "" && state.HasPCITopology()
	s.pciReady = false
	// The previous network view may describe a different profile. Never
	// advertise it over freshly staged roots, even on a NIC to GPU transition.
	for _, marker := range []string{syslayer.PCIReadyPath(s.host.Root), syslayer.ReadyPath(s.host.Root)} {
		withdrawMarker(marker)
	}
	if s.pciWanted {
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
		zap.L().Warn("DRA GPU plugin will keep its original sysfs", zap.Error(err))
	}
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
// can tolerate a missing lookup link until a retry, but DRA needs both.
func (s *Simulator) renderPCI(layer string) (complete bool, err error) {
	if s.pciReady {
		return true, nil
	}
	defer func() {
		if err != nil && s.pciWanted {
			withdrawMarker(syslayer.PCIReadyPath(s.host.Root))
		}
	}()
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
	}
	return true, nil
}

func isRootComplex(name string) bool { return strings.HasPrefix(name, "pci") }
