// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package sysoverlay

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"go.uber.org/zap"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	"github.com/NVIDIA/k8s-test-infra/internal/fsutil"
	"github.com/NVIDIA/k8s-test-infra/internal/syslayer"
)

// numaOverride is the NUMA node Mokka's /sys view shows for one PCI
// function, and where the function sits below /sys.
type numaOverride struct {
	Node int
	// Dir is the function's directory below /sys, such as
	// devices/pci0000:00/0000:00:1c.0/0000:05:00.0.
	Dir string
}

// stageNUMAOverrides writes the NUMA nodes Mokka's /sys view shows for the
// functions of the host NICs that fill NIC slots (State.HostNICNUMANodes).
// The NRI plugin binds each over its function's numa_node in a merged /sys
// and in a PCI discovery view. A failure is logged, and the containers then
// read the kernel's numa_node, as on a node that binds no NIC.
func (s *Simulator) stageNUMAOverrides(state *agent.State) {
	overrides := s.numaOverrides(state)
	if err := writeNUMAOverrides(syslayer.NUMAOverridesDir(s.host.Root), overrides); err != nil {
		zap.L().Warn("the merged /sys shows the kernel's NUMA node for host NICs", zap.Error(err))
		return
	}
	if len(overrides) > 0 {
		zap.L().Debug("host NIC functions show their slots' NUMA nodes", zap.Any("numa_nodes", overrides))
	}
}

// numaOverrides are the State's NUMA nodes with each function's directory,
// read from its lookup link in the node's /sys, which the agent reads
// through a hostPath, as the containers that get the merged /sys do. A
// function whose numa_node isn't there, as on a kernel without CONFIG_NUMA,
// gets none: the plugin's bind needs it as a mount point.
func (s *Simulator) numaOverrides(state *agent.State) map[string]numaOverride {
	nodes := state.HostNICNUMANodes()
	out := make(map[string]numaOverride, len(nodes))
	for _, hn := range state.HostNICs {
		for _, f := range hn.Functions {
			node, ok := nodes[f.Address]
			if !ok {
				continue
			}
			dir, err := functionDir(f.Link)
			if err == nil {
				_, err = os.Stat(s.host.SysPath(dir, syslayer.NUMANodeName))
			}
			if err != nil {
				zap.L().Warn("not overriding a host NIC function's NUMA node", zap.String("function", f.Address), zap.Error(err))
				continue
			}
			out[f.Address] = numaOverride{Node: node, Dir: dir}
		}
	}
	return out
}

// functionDir is the directory below /sys that link, a function's lookup
// link in bus/pci/devices, leads to.
func functionDir(link string) (string, error) {
	dir := filepath.Clean(filepath.Join(syslayer.PCIDevicesRelPath, link))
	if !strings.HasPrefix(dir, syslayer.DevicesRelPath+"/") {
		return "", fmt.Errorf("lookup link %q leads outside /sys/devices", link)
	}
	return dir, nil
}

// writeNUMAOverrides makes dir hold exactly overrides, one <bdf> directory
// each with the NUMA node (numa_node) and the function's directory below
// /sys (syslayer.NUMAOverrideDirName). A file is rewritten in place, so a
// running container's bind keeps its inode and reads the new value; an
// override that goes is removed, and a container that bound it keeps the
// old value until it restarts. A node that has none and never had any gets
// no directory.
func writeNUMAOverrides(dir string, overrides map[string]numaOverride) error {
	if len(overrides) == 0 {
		if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
			return nil
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	var errs []error
	for bdf, o := range overrides {
		fdir := filepath.Join(dir, bdf)
		if err := os.MkdirAll(fdir, 0o755); err != nil {
			errs = append(errs, err)
			continue
		}
		errs = append(errs,
			fsutil.WriteInPlace(filepath.Join(fdir, syslayer.NUMANodeName), []byte(strconv.Itoa(o.Node)+"\n"), 0o644),
			fsutil.WriteInPlace(filepath.Join(fdir, syslayer.NUMAOverrideDirName), []byte(o.Dir+"\n"), 0o644))
	}
	errs = append(errs, fsutil.PruneDir(dir, func(name string) bool {
		_, keep := overrides[name]
		return keep
	}))
	return errors.Join(errs...)
}
