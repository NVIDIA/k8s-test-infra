// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package sysoverlay

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"go.uber.org/zap"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	"github.com/NVIDIA/k8s-test-infra/internal/fsutil"
	"github.com/NVIDIA/k8s-test-infra/internal/syslayer"
)

// functionOverride is what Mokka's /sys view shows for one PCI function in
// place of some of the kernel's attribute files, and where the function sits
// below /sys.
type functionOverride struct {
	// Dir is the function's directory below /sys, such as
	// devices/pci0000:00/0000:00:1c.0/0000:05:00.0.
	Dir string
	// Files are the attribute files, by name (syslayer.OverrideFiles), and
	// what each shows.
	Files map[string][]byte
}

// stageFunctionOverrides writes what Mokka's /sys view shows for the
// functions of the host NICs that fill NIC slots: their slot's NUMA node
// (State.HostNICNUMANodes) and, where Mokka gives the slot its V3, their vpd
// (HostFunction.VPD). The NRI plugin binds each file over the function's own
// in a merged /sys and in a PCI discovery view. A failure is logged, and the
// containers then read the kernel's files, as on a node that binds no NIC.
func (s *Simulator) stageFunctionOverrides(state *agent.State) {
	overrides := s.functionOverrides(state)
	if err := writeFunctionOverrides(syslayer.FunctionOverridesDir(s.host.Root), overrides); err != nil {
		zap.L().Warn("the merged /sys shows the kernel's files for host NICs", zap.Error(err))
		return
	}
	if len(overrides) > 0 {
		staged := make(map[string][]string, len(overrides))
		for bdf, o := range overrides {
			staged[bdf] = slices.Sorted(maps.Keys(o.Files))
		}
		zap.L().Debug("host NIC functions show their slots' attributes", zap.Any("files", staged))
	}
}

// functionOverrides are the State's per-function files with each function's
// directory, read from its lookup link in the node's /sys, which the agent
// reads through a hostPath, as the containers that get the merged /sys do. A
// file the function doesn't have there, such as numa_node on a kernel
// without CONFIG_NUMA, is left out: the plugin's bind needs it as a mount
// point.
func (s *Simulator) functionOverrides(state *agent.State) map[string]functionOverride {
	nodes := state.HostNICNUMANodes()
	out := map[string]functionOverride{}
	for _, hn := range state.HostNICs {
		for _, f := range hn.Functions {
			files := map[string][]byte{}
			if node, ok := nodes[f.Address]; ok {
				files[syslayer.NUMANodeName] = []byte(strconv.Itoa(node) + "\n")
			}
			if f.VPD != nil {
				files[syslayer.VPDName] = f.VPD
			}
			if len(files) == 0 {
				continue
			}
			dir, err := functionDir(f.Link)
			if err != nil {
				zap.L().Warn("not overriding a host NIC function's files", zap.String("function", f.Address), zap.Error(err))
				continue
			}
			for name := range files {
				if _, err := os.Stat(s.host.SysPath(dir, name)); err != nil {
					zap.L().Warn("not overriding a host NIC function's file", zap.String("function", f.Address),
						zap.String("file", name), zap.Error(err))
					delete(files, name)
				}
			}
			if len(files) > 0 {
				out[f.Address] = functionOverride{Dir: dir, Files: files}
			}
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

// fileMode is the mode of a staged file, as the kernel's: vpd is readable by
// root only.
func fileMode(name string) os.FileMode {
	if name == syslayer.VPDName {
		return 0o600
	}
	return 0o644
}

// writeFunctionOverrides makes dir hold overrides, one <bdf> directory each
// with its files and its record (syslayer.OverrideRecordName): the
// function's directory below /sys and the files to bind. A file is rewritten
// in place, so a running container's bind keeps its inode and reads the new
// content. A node that has none and never had any gets no directory.
//
// What goes is removed in two waves. The first drops it from the record (a
// whole override loses its record), so the NRI plugin binds it into no new
// container, while a container the plugin is creating right now still finds
// the file it was given as a bind source: containers selected only for the
// host /sys view don't wait for staging. The next wave removes the file. A
// container that bound it keeps the old content until it restarts.
func writeFunctionOverrides(dir string, overrides map[string]functionOverride) error {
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
		errs = append(errs, writeFunctionOverride(filepath.Join(dir, bdf), o))
	}
	errs = append(errs, fsutil.PruneDir(dir, func(bdf string) bool {
		if _, keep := overrides[bdf]; keep {
			return true
		}
		err := os.Remove(filepath.Join(dir, bdf, syslayer.OverrideRecordName))
		if errors.Is(err, os.ErrNotExist) {
			return false // retired in an earlier wave
		}
		errs = append(errs, err)
		return true
	}))
	return errors.Join(errs...)
}

// writeFunctionOverride writes one function's files, then its record. A file
// the previous record listed and o no longer has stays for this wave; one
// neither lists goes.
func writeFunctionOverride(fdir string, o functionOverride) error {
	if err := os.MkdirAll(fdir, 0o755); err != nil {
		return err
	}
	_, listed, _ := readOverrideRecord(fdir) // none yet on a new override
	var errs []error
	// The files first: the plugin binds a file only once the record names
	// it.
	for name, content := range o.Files {
		errs = append(errs, fsutil.WriteInPlace(filepath.Join(fdir, name), content, fileMode(name)))
	}
	for _, name := range syslayer.OverrideFiles {
		if _, want := o.Files[name]; want || slices.Contains(listed, name) {
			continue
		}
		if err := os.Remove(filepath.Join(fdir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	record := append([]string{o.Dir}, slices.Sorted(maps.Keys(o.Files))...)
	errs = append(errs, fsutil.WriteInPlace(filepath.Join(fdir, syslayer.OverrideRecordName),
		[]byte(strings.Join(record, "\n")+"\n"), 0o644))
	return errors.Join(errs...)
}

// readOverrideRecord reads a function override's record: its directory below
// /sys and the files to bind.
func readOverrideRecord(fdir string) (string, []string, error) {
	b, err := os.ReadFile(filepath.Join(fdir, syslayer.OverrideRecordName))
	if err != nil {
		return "", nil, err
	}
	lines := strings.Fields(string(b))
	if len(lines) == 0 {
		return "", nil, fmt.Errorf("%s: empty record", fdir)
	}
	return lines[0], lines[1:], nil
}
