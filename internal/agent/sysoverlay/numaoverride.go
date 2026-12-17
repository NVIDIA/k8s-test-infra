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
	"time"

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
	if err := writeNUMAOverrides(syslayer.NUMAOverridesDir(s.host.Root), overrides, time.Now()); err != nil {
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

// writeNUMAOverrides makes dir hold overrides, one <bdf> directory each with
// the NUMA node (numa_node) and the function's directory below /sys
// (syslayer.NUMAOverrideDirName). A file is rewritten in place, so a running
// container's bind keeps its inode and reads the new value. A node that has
// none and never had any gets no directory.
//
// An override that goes is retired first: its directory record goes, so the
// NRI plugin binds it into no new container, and a retired marker records
// when. A container the plugin is creating right now still finds the
// numa_node it was given as a bind source: containers selected only for the
// host /sys view don't wait for staging, so nothing bounds the time between
// the plugin's answer and the runtime's mount but this grace. A wave at
// least retiredNUMAOverrideGrace after now removes the rest. A container that
// bound the file keeps the old value until it restarts.
func writeNUMAOverrides(dir string, overrides map[string]numaOverride, now time.Time) error {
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
		errs = append(errs, writeNUMAOverride(filepath.Join(dir, bdf), o))
	}
	errs = append(errs, fsutil.PruneDir(dir, func(bdf string) bool {
		if _, keep := overrides[bdf]; keep {
			return true
		}
		keep, err := retire(filepath.Join(dir, bdf), now)
		errs = append(errs, err)
		return keep
	}))
	return errors.Join(errs...)
}

// writeNUMAOverride writes one override into fdir: its numa_node, then its
// directory record, which the plugin binds an override by. A value that
// wasn't written takes the record away, so the plugin binds no stale or
// missing value. An override back before its retirement grace ran out is
// not retired any more.
func writeNUMAOverride(fdir string, o numaOverride) error {
	if err := os.MkdirAll(fdir, 0o755); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(fdir, retiredMarker)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	record := filepath.Join(fdir, syslayer.NUMAOverrideDirName)
	if err := fsutil.WriteInPlace(filepath.Join(fdir, syslayer.NUMANodeName), []byte(strconv.Itoa(o.Node)+"\n"), 0o644); err != nil {
		if rmErr := os.Remove(record); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return errors.Join(err, rmErr)
		}
		return err
	}
	return fsutil.WriteInPlace(record, []byte(o.Dir+"\n"), 0o644)
}

// retiredNUMAOverrideGrace is how long a retired override keeps its
// numa_node: far longer than the runtime takes to mount what the plugin
// answered with.
const retiredNUMAOverrideGrace = 60 * time.Second

// retiredMarker, in a retired override's directory, records when it was
// retired by its modification time.
const retiredMarker = "retired"

// retire retires the override in fdir, if it isn't yet, and reports whether
// it stays: until retiredNUMAOverrideGrace after it was retired.
func retire(fdir string, now time.Time) (bool, error) {
	marker := filepath.Join(fdir, retiredMarker)
	fi, err := os.Stat(marker)
	if err == nil {
		return now.Sub(fi.ModTime()) < retiredNUMAOverrideGrace, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return true, err
	}
	// Marker first: a record gone without one would be removed whole by
	// the next wave.
	if err := os.WriteFile(marker, nil, 0o644); err != nil {
		return true, err
	}
	if err := os.Chtimes(marker, now, now); err != nil {
		return true, err
	}
	if err := os.Remove(filepath.Join(fdir, syslayer.NUMAOverrideDirName)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return true, err
	}
	return true, nil
}
