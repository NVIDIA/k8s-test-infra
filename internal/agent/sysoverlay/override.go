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
	"time"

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
	if err := writeFunctionOverrides(syslayer.FunctionOverridesDir(s.host.Root), overrides, time.Now()); err != nil {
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
// content; the record, which nothing binds, is replaced whole. A node that has none and never had any gets no directory.
//
// What goes is retired first: it leaves the record (a whole override loses
// its record), so the NRI plugin binds it into no new container, and a
// retired marker records when. A container the plugin is creating right now
// still finds the file it was given as a bind source: containers selected
// only for the host /sys view don't wait for staging, so nothing bounds the
// time between the plugin's answer and the runtime's mount but this grace. A
// wave at least retiredOverrideGrace after now removes the file. A container
// that bound it keeps the old content until it restarts.
func writeFunctionOverrides(dir string, overrides map[string]functionOverride, now time.Time) error {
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
		errs = append(errs, writeFunctionOverride(filepath.Join(dir, bdf), o, now))
	}
	errs = append(errs, fsutil.PruneDir(dir, func(bdf string) bool {
		if _, keep := overrides[bdf]; keep {
			return true
		}
		keep, err := retire(filepath.Join(dir, bdf), syslayer.OverrideRecordName, retiredMarker, now)
		errs = append(errs, err)
		return keep
	}))
	return errors.Join(errs...)
}

// writeFunctionOverride writes one function's files, then its record, which
// the plugin binds a file by. A file that wasn't written takes the record
// away and is left out of the new one, so the plugin binds no stale or
// missing content. A file the previous record listed, or any file when there
// was no record, that o no longer has is retired; one neither lists nor
// retired goes. An override or a file back before its retirement grace ran
// out is not retired any more.
func writeFunctionOverride(fdir string, o functionOverride, now time.Time) error {
	if err := os.MkdirAll(fdir, 0o755); err != nil {
		return err
	}
	if err := removeIfExists(filepath.Join(fdir, retiredMarker)); err != nil {
		return err
	}
	record := filepath.Join(fdir, syslayer.OverrideRecordName)
	_, listed, err := readOverrideRecord(fdir)
	if err != nil {
		// No record: a new override, which has no file yet, or one retired
		// or withdrawn, whose files a container may still be given.
		listed = syslayer.OverrideFiles
	}
	written, errs := writeOverrideFiles(fdir, o.Files)
	if len(errs) > 0 || len(written) == 0 {
		errs = append(errs, removeIfExists(record))
	}
	for _, name := range syslayer.OverrideFiles {
		if _, want := o.Files[name]; !want {
			errs = append(errs, retireFile(fdir, name, slices.Contains(listed, name), now))
		}
	}
	if len(written) > 0 {
		// The plugin reads the record and binds only the files, so the
		// record is replaced whole (temp file, then rename): a list that
		// shrinks, rewritten in place, would read half old while the plugin
		// reads it, and a record that doesn't parse binds nothing.
		errs = append(errs, fsutil.Write(record,
			[]byte(strings.Join(append([]string{o.Dir}, written...), "\n")+"\n"), 0o644))
	}
	return errors.Join(errs...)
}

// writeOverrideFiles writes files into fdir, each no longer retired, and
// returns the names it wrote, sorted, and what failed.
func writeOverrideFiles(fdir string, files map[string][]byte) ([]string, []error) {
	var written []string
	var errs []error
	for _, name := range slices.Sorted(maps.Keys(files)) {
		err := removeIfExists(filepath.Join(fdir, name+retiredSuffix))
		if err == nil {
			err = fsutil.WriteInPlace(filepath.Join(fdir, name), files[name], fileMode(name))
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		written = append(written, name)
	}
	return written, errs
}

// removeIfExists removes path; one that isn't there is no error.
func removeIfExists(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// retiredOverrideGrace is how long a retired override or file keeps its
// bind source: far longer than the runtime takes to mount what the plugin
// answered with.
const retiredOverrideGrace = 60 * time.Second

// retiredMarker, in a retired override's directory, records when it was
// retired by its modification time; <file>retiredSuffix does the same for
// one file of an override that stays.
const (
	retiredMarker = "retired"
	retiredSuffix = ".retired"
)

// retireFile retires the override file name in fdir that the function no
// longer shows. A file the record listed is retired and kept until its grace
// is over; one already retired goes then; one neither listed nor retired
// was never bound and goes now.
func retireFile(fdir, name string, listed bool, now time.Time) error {
	file := filepath.Join(fdir, name)
	if _, err := os.Lstat(file); errors.Is(err, os.ErrNotExist) {
		return removeIfExists(file + retiredSuffix)
	}
	if _, err := os.Stat(file + retiredSuffix); errors.Is(err, os.ErrNotExist) && !listed {
		return os.Remove(file)
	}
	keep, err := retire(fdir, "", name+retiredSuffix, now)
	if err != nil || keep {
		return err
	}
	return errors.Join(os.Remove(file), os.Remove(file+retiredSuffix))
}

// retire retires what marker names in fdir, if it isn't yet, removing its
// record (none for a file, which leaves the record when the record is
// rewritten), and reports whether it stays: until retiredOverrideGrace after
// it was retired.
func retire(fdir, record, marker string, now time.Time) (bool, error) {
	marker = filepath.Join(fdir, marker)
	fi, err := os.Stat(marker)
	if err == nil {
		return now.Sub(fi.ModTime()) < retiredOverrideGrace, nil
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
	if record == "" {
		return true, nil
	}
	return true, removeIfExists(filepath.Join(fdir, record))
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
