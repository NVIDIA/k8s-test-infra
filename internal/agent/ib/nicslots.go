// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package ib

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"go.uber.org/zap"

	"github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/host"
	"github.com/NVIDIA/k8s-test-infra/internal/fsutil"
	"github.com/NVIDIA/k8s-test-infra/internal/ib/sysfs"
	"github.com/NVIDIA/k8s-test-infra/internal/ibroot"
	nicstate "github.com/NVIDIA/k8s-test-infra/internal/nic/state"
	"github.com/NVIDIA/k8s-test-infra/internal/nicsysfs"
)

// On a node whose RDMA devices come from its NIC slots (State.RDMASource),
// pcibus renders every device, port and netdev in the overlay root, and this
// simulator keeps the rest of the RDMA stack there: the device classes, the
// tools and shims, the mock-ib daemon, and the subnet manager's LIDs. It
// writes the renderer's files only through nicsysfs.WriteRuntime. Every other
// node runs the legacy code in ib.go and stage.go, unchanged.

// compatLinks make the legacy root, ib/, show the overlay root's RDMA tree on
// a node on its NIC slots. The agent container's MOCK_IB_ROOT is fixed by the
// chart to the legacy root, so the tools exec'd there find the node's devices
// through them; the NRI plugin points other containers at the overlay root.
var compatLinks = map[string]string{
	"sys/class/infiniband":       "../../../sys/class/infiniband",
	"sys/class/infiniband_mad":   "../../../sys/class/infiniband_mad",
	"sys/class/infiniband_verbs": "../../../sys/class/infiniband_verbs",
	"dev/infiniband":             "../../dev/infiniband",
}

// stageNICSlots is Stage on a node on its NIC slots.
func (s *Simulator) stageNICSlots(state *agent.State) error {
	root := s.host.Root
	s.ibRootPath.Store(&root)

	devices := classDevices(state.NICs.Devices)
	simulating := s.opts.Mode != ModeOff && len(devices) > 0
	zap.L().Debug("resolved ib stage decision", zap.String("rdma_source", state.RDMASource),
		zap.String("mode", string(s.opts.Mode)), zap.Int("rdma_devices", len(devices)),
		zap.Bool("simulating", simulating))

	if !simulating {
		devices = nil
	}
	if err := sysfs.RenderNICClasses(root, devices); err != nil {
		return fmt.Errorf("render RDMA device classes: %w", err)
	}
	// The legacy tree goes; its root shows this node's instead.
	if err := stageCompatLinks(s.host); err != nil {
		return err
	}

	s.recordShape(nicShape(state.NICs.Devices))
	sweep := sweepPorts(state)
	s.sweep.Store(&sweep)

	if err := writeRDMASource(s.host, state.RDMASource); err != nil {
		return err
	}
	if !simulating {
		if err := retractTools(s.host); err != nil {
			return err
		}
		s.ready.Store(true)
		zap.L().Info("simulator staged; not simulating", zap.String("simulator", name))
		return nil
	}
	for _, stage := range []func(*host.Host) error{stageIBTools, stageVerbsConfig, stageCheckFabric} {
		if err := stage(s.host); err != nil {
			return err
		}
	}
	s.ready.Store(true)
	zap.L().Info("simulator staged", zap.String("simulator", name), zap.String("rdma_source", state.RDMASource))
	return nil
}

// leaveNICSlots removes what stageNICSlots made, on a node on the legacy
// path, before the legacy tree renders: a compat link would otherwise take
// the legacy writes into the overlay root. It records the legacy source.
func (s *Simulator) leaveNICSlots() error {
	h := s.host
	s.sweep.Store(nil)
	errs := []error{sysfs.ClearNICClasses(h.Root), writeRDMASource(h, agent.RDMASourceLegacy)}
	for rel := range compatLinks {
		full := filepath.Join(ibRoot(h), rel)
		if fi, err := os.Lstat(full); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			errs = append(errs, os.Remove(full))
		}
	}
	return errors.Join(errs...)
}

// stageCompatLinks makes the legacy root hold compatLinks and nothing else.
// A root that already does is left alone, so a reader never finds it empty.
func stageCompatLinks(h *host.Host) error {
	legacy := ibRoot(h)
	if compatLinksStaged(legacy) {
		return nil
	}
	if err := removeTree(legacy); err != nil {
		return err
	}
	var errs []error
	for rel, target := range compatLinks {
		errs = append(errs, fsutil.Symlink(target, filepath.Join(legacy, rel)))
	}
	return errors.Join(errs...)
}

// compatLinksStaged reports whether legacy holds exactly compatLinks and the
// directories above them.
func compatLinksStaged(legacy string) bool {
	want := map[string]bool{"sys": true, "sys/class": true, "dev": true}
	for rel := range compatLinks {
		want[rel] = true
	}
	found := 0
	err := filepath.WalkDir(legacy, func(p string, _ os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(legacy, p)
		if rel == "." {
			return nil
		}
		if !want[rel] {
			return errors.New("unexpected " + rel)
		}
		found++
		if target, ok := compatLinks[rel]; ok {
			if cur, err := os.Readlink(p); err != nil || cur != target {
				return errors.New("stale " + rel)
			}
		}
		return nil
	})
	return err == nil && found == len(want)
}

// writeRDMASource records the node's RDMA source for the NRI plugin.
func writeRDMASource(h *host.Host, source string) error {
	return fsutil.Write(h.RootPath(ibroot.File), []byte(source+"\n"), 0o644)
}

func classDevices(devs []nicstate.RDMADevice) []sysfs.ClassDevice {
	out := make([]sysfs.ClassDevice, 0, len(devs))
	for _, d := range devs {
		cd := sysfs.ClassDevice{Name: d.Name}
		for _, p := range d.Ports {
			cd.Ports = append(cd.Ports, sysfs.ClassPort{Number: p.Number, InfiniBand: p.Technology == v1alpha1.NICTechnologyIB})
		}
		out = append(out, cd)
	}
	return out
}

// nicShape stands for the node's RDMA devices where the legacy path keeps
// its network shape, so a change restarts the daemon and daemonExpected
// sees the devices. Only identity counts: a device's name, GUID and port
// link layers.
func nicShape(devs []nicstate.RDMADevice) agent.NetworkShape {
	var b strings.Builder
	for _, d := range devs {
		b.WriteString(d.Name + "=" + d.NodeGUID)
		for _, p := range d.Ports {
			b.WriteString("," + strconv.Itoa(p.Number) + string(p.Technology))
		}
		b.WriteString(";")
	}
	return agent.NetworkShape{IBEnabled: len(devs) > 0, NodeDescTemplate: agent.RDMASourceNICSlots + ":" + b.String()}
}

// sweepPort is one InfiniBand port the subnet manager gives a LID.
type sweepPort struct {
	device string
	port   int
	lid    uint16
}

// sweepPorts are the node's InfiniBand ports, each with the LID the legacy
// tree would give its HCA.
func sweepPorts(state *agent.State) []sweepPort {
	var ports []sweepPort
	for _, d := range state.NICs.Devices {
		for _, p := range d.Ports {
			if p.Technology == v1alpha1.NICTechnologyIB {
				ports = append(ports, sweepPort{device: d.Name, port: p.Number})
			}
		}
	}
	for i := range ports {
		ports[i].lid = sysfs.LID(state.Node.NodeName, i, len(ports))
	}
	return ports
}

// sweepLIDs is the mock subnet manager's sweep: every InfiniBand port the
// renderer shows without a LID gets its LID, and the SM's LID with it. A port
// that has one keeps it. It runs on the Stage barrier, so the renderer isn't
// writing the same files.
func (s *Simulator) sweepLIDs() {
	ports, root := s.sweep.Load(), s.ibRootPath.Load()
	if ports == nil || root == nil {
		return
	}
	for _, p := range *ports {
		lid := fmt.Sprintf("ports/%d/lid", p.port)
		cur, err := nicsysfs.ReadRuntime(*root, nicsysfs.RDMA, p.device, lid)
		if err != nil {
			zap.L().Warn("no LID file to sweep", zap.String("device", p.device), zap.Error(err))
			continue
		}
		if v, err := strconv.ParseUint(strings.TrimPrefix(cur, "0x"), 16, 16); err == nil && v != 0 {
			continue
		}
		for rel, value := range map[string]string{
			lid:                                    fmt.Sprintf("0x%04x", p.lid),
			fmt.Sprintf("ports/%d/sm_lid", p.port): smLID,
		} {
			if err := nicsysfs.WriteRuntime(*root, nicsysfs.RDMA, p.device, rel, value); err != nil {
				zap.L().Warn("LID not written", zap.String("device", p.device), zap.String("file", rel), zap.Error(err))
			}
		}
	}
}

// smLID is the subnet manager's LID, as the legacy tree shows it.
const smLID = "0x0001"
