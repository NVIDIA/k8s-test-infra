// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Package pcibus implements the PCI bus simulator: it renders a fake
// /sys/bus/pci/devices tree and stages libmockfs.so so that lspci and
// topology-aware schedulers see mock GPU BDFs and, on a node whose profile
// declares NIC slots, its NIC functions. It also writes the NFD
// local-source feature file so NFD can label the node with
// feature.node.kubernetes.io/pci-10de.present=true.
package pcibus

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"

	"go.uber.org/zap"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/host"
	"github.com/NVIDIA/k8s-test-infra/internal/nfd"
	"github.com/NVIDIA/k8s-test-infra/internal/nicsysfs"
	"github.com/NVIDIA/k8s-test-infra/internal/pcisysfs"
)

const (
	name           = "pcibus"
	nfdFeatureFile = nfd.FeaturesDir + "/nvml-mock.features"
)

var nfdFeatures = nfd.Features{"pci-10de.present": "true"}

var (
	_ agent.Simulator = (*Simulator)(nil)
	_ agent.Applier   = (*Simulator)(nil)
	_ agent.Reasoner  = (*Simulator)(nil)
)

// Options configures a pcibus Simulator. The NIC functions take no option: on
// a node whose State has NetworkSurfaces, the tree holds the NIC functions of
// the node's resolved NIC state next to the GPUs, and every function gets the
// files the kernel adds (modalias, uevent, and the subsystem and driver
// links); on any other node, GPU-only ones included, it holds neither.
type Options struct {
	// SkipNFD leaves the NFD feature file unwritten, on a host where no NFD
	// reads it. Revoke still removes the file, so one an earlier run wrote
	// goes when the agent stops.
	SkipNFD bool
}

// Simulator implements agent.Simulator and agent.Applier.
type Simulator struct {
	host   *host.Host
	opts   Options
	ready  atomic.Bool
	nicLog nicLog
}

// New returns a pcibus Simulator.
func New(h *host.Host, opts Options) *Simulator { return &Simulator{host: h, opts: opts} }

// Name returns the simulator's stable identifier.
func (s *Simulator) Name() string { return name }

// Ready reports whether the PCI surfaces, and the NFD feature file unless
// SkipNFD, are published.
func (s *Simulator) Ready() bool { return s.ready.Load() }

// Reason says why the tree holds the GPUs without the NIC functions, or
// nothing while they render or none are declared.
func (s *Simulator) Reason() string { return s.nicLog.reason() }

// Stage renders the PCI sysfs tree under host.Root and stages libmockfs.so.
// When the state carries no topology the render is a no-op.
func (s *Simulator) Stage(_ context.Context, state *agent.State) error {
	s.ready.Store(false)
	zap.L().Info("staging simulator", zap.String("simulator", name))

	if err := stageSysfs(s.host, state, state.NetworkSurfaces, &s.nicLog); err != nil {
		return fmt.Errorf("render pci sysfs: %w", err)
	}

	if err := stagePCIShim(s.host); err != nil {
		return err
	}

	if err := writePCIDomainRecord(s.host, state); err != nil {
		return err
	}

	zap.L().Info("simulator staged", zap.String("simulator", name))
	return nil
}

// Discard empties the rendered PCI sysfs tree and removes the staged shim.
// pcibus owns both, so clearing absent or partially staged paths is safe.
func (s *Simulator) Discard(_ context.Context) error {
	zap.L().Info("discarding simulator", zap.String("simulator", name))

	var errs []error

	// Emptied rather than removed: the CDI spec mounts these directories, and a
	// container holding one keeps the inode it started with.
	// The RDMA devices and netdevs first, so no class link outlives its
	// function.
	if err := nicsysfs.Clear(s.host.Root); err != nil {
		errs = append(errs, fmt.Errorf("clear NIC entries: %w", err))
	}
	for _, root := range []string{s.host.Root, s.host.RootPath(driverRootRelPath)} {
		if err := pcisysfs.Clear(root); err != nil {
			errs = append(errs, fmt.Errorf("clear pci sysfs under %s: %w", root, err))
		}
	}

	// Remove staged shim files.
	shimGlob := s.host.RootPath("driver/usr/local/lib/libmockfs.so*")
	matches, _ := filepath.Glob(shimGlob)
	for _, p := range matches {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			errs = append(errs, fmt.Errorf("remove %s: %w", p, err))
		}
	}

	return errors.Join(errs...)
}

// Apply writes the NFD local-source feature file so NFD can derive
// feature.node.kubernetes.io/pci-10de.present=true from it, unless SkipNFD.
func (s *Simulator) Apply(_ context.Context, _ *agent.State) error {
	s.ready.Store(false)

	if !s.opts.SkipNFD {
		if err := nfd.Write(s.host.EtcPath(nfdFeatureFile), nfdFeatures); err != nil {
			return err
		}
	}

	s.ready.Store(true)

	return nil
}

// Revoke removes the NFD feature file.
func (s *Simulator) Revoke(_ context.Context) error {
	zap.L().Info("revoking simulator", zap.String("simulator", name))
	s.ready.Store(false)

	return nfd.Delete(s.host.EtcPath(nfdFeatureFile))
}
