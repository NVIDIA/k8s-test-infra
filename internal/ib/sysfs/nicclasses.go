// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package sysfs

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/NVIDIA/k8s-test-infra/internal/ibroot"
	"github.com/NVIDIA/k8s-test-infra/internal/rdmadev"
)

// NICClassDirs are the RDMA stack's device-class directories, below the
// overlay root, on a node whose RDMA devices come from its NIC slots. The
// devices themselves, sys/class/infiniband and sys/class/infiniband_verbs are
// the NIC renderer's (nicsysfs), which places each verbs device on its NIC's
// PCI function as the kernel does.
var NICClassDirs = []string{madClassDir, devDir}

// madClassDir is ib_umad's class directory.
const madClassDir = "sys/class/infiniband_mad"

// ClassDevice is one RDMA device as the device classes name it.
type ClassDevice struct {
	Name  string
	Ports []ClassPort
}

// ClassPort is one port of a ClassDevice.
type ClassPort struct {
	Number int
	// SMI says whether the port has a subnet-management interface, which
	// ib_umad gives an issm file: an InfiniBand port without planes. A
	// multi-plane port has none; its planes' SMI devices do.
	SMI bool
}

// UMAD is what ib_umad shows of the RDMA devices.
type UMAD struct {
	// Loaded says whether ib_umad loads: without it there is no
	// infiniband_mad class and no umad or issm device files.
	Loaded bool
	// Mode is the file mode udev gives the umad and issm device files.
	Mode os.FileMode
}

// Mknod makes path a character device with number n and mode, as
// rdmadev.Mknod does.
type Mknod func(path string, n rdmadev.Number, mode os.FileMode) error

// RenderNICClasses brings the device-class files under root onto devices:
//
//	sys/class/infiniband_mad/    abi_version, umadN/{ibdev,port,dev} per port, issmN per SMI port
//	dev/infiniband/              the device files' directory; see StageDeviceFiles
//
// The infiniband_mad class exists only when umad.Loaded. Anything else in it
// is removed. No devices clears NICClassDirs, device files included.
func RenderNICClasses(root string, devices []ClassDevice, umad UMAD) error {
	if len(devices) == 0 {
		return ClearNICClasses(root)
	}
	want := classFiles(devices, umad)
	var errs []error
	for rel, value := range want {
		errs = append(errs, writeIfDifferent(filepath.Join(root, rel), value, 0o644))
	}
	errs = append(errs, pruneUnwanted(root, madClassDir, want), os.MkdirAll(filepath.Join(root, devDir), 0o755))
	if !umad.Loaded {
		// The class itself goes with the module.
		errs = append(errs, os.RemoveAll(filepath.Join(root, madClassDir)))
	}
	return errors.Join(errs...)
}

// StageDeviceFiles brings dev/infiniband under root onto the device files of
// devices, character devices on rdmadev.Major:
//
//	uverbsN   0666, the verbs device the NIC renderer numbers N, whose dev file names the same number
//	umadN     umad.Mode, one per port, where umad.Loaded
//	issmN     umad.Mode, one per SMI port, with its umad's N, likewise
//	rdma_cm   0666
//
// and, under each name in placeholders that none of those takes, a
// placeholder: rdmadev.Placeholder, rdmadev.PlaceholderMode (see
// MakePlaceholders).
//
// mknod makes them; a nil mknod makes none, as on a node whose kernel uses
// rdmadev.Major. Anything else in the directory goes, a file mknod failed to
// make included, so the directory never holds an empty file or a file with
// another number. The directory itself stays, so the NRI plugin still serves
// it in place of the node's.
func StageDeviceFiles(root string, devices []ClassDevice, umad UMAD, mknod Mknod, placeholders []string) error {
	want := map[string]string{}
	errs := []error{os.MkdirAll(filepath.Join(root, devDir), 0o755)}
	if mknod != nil {
		files := deviceFiles(devices, umad)
		for _, name := range placeholders {
			rel := filepath.Join(devDir, name)
			if _, ok := files[rel]; !ok && rdmadev.ValidPlaceholderName(name) == nil {
				files[rel] = deviceFile{rdmadev.Placeholder, rdmadev.PlaceholderMode}
			}
		}
		for rel, f := range files {
			if err := ensureNode(filepath.Join(root, rel), f, mknod); err != nil {
				errs = append(errs, err)
				continue
			}
			want[rel] = ""
		}
	}
	errs = append(errs, pruneUnwanted(root, devDir, want))
	return errors.Join(errs...)
}

// MakePlaceholders makes, in dev/infiniband under root, a placeholder under
// each of names that the directory lacks: a character device with
// rdmadev.Placeholder, which opens no device. A privileged container's
// runtime creates each of the node's own RDMA device files after the NRI
// plugin's read-only bind of the directory; a name the bind already holds
// is left as it is, and one it lacks fails the container. A name the
// directory already holds, a device file or another placeholder, is left
// alone. Each name must pass rdmadev.ValidPlaceholderName, and the directory
// must exist: a node that stages no device files gets none.
func MakePlaceholders(root string, names []string, mknod Mknod) error {
	dir := filepath.Join(root, devDir)
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return fmt.Errorf("no RDMA device files are staged in %s", dir)
	}
	var errs []error
	for _, name := range names {
		if err := rdmadev.ValidPlaceholderName(name); err != nil {
			errs = append(errs, err)
			continue
		}
		full := filepath.Join(dir, name)
		if _, err := os.Lstat(full); err == nil {
			continue
		}
		if err := mknod(full, rdmadev.Placeholder, rdmadev.PlaceholderMode); err != nil && !errors.Is(err, fs.ErrExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// devDir holds the device files, below root.
const devDir = ibroot.DevRelPath

// deviceFile is one device file's number and mode.
type deviceFile struct {
	number rdmadev.Number
	mode   os.FileMode
}

// deviceFiles are the device files of devices, by path below root: a
// uverbsN per device, a umadN per port and an issmN per SMI port where
// umad.Loaded, and rdma_cm. A port's issm takes its umad's N, as the
// kernel's ib_umad numbers both by the port. A port past the layout's room
// for umad and issm files gets none.
func deviceFiles(devices []ClassDevice, umad UMAD) map[string]deviceFile {
	files := map[string]deviceFile{filepath.Join(devDir, "rdma_cm"): {rdmadev.RDMACM, 0o666}}
	for i := range devices {
		files[filepath.Join(devDir, "uverbs"+strconv.Itoa(i))] = deviceFile{rdmadev.Verbs(i), 0o666}
	}
	if !umad.Loaded {
		return files
	}
	for _, p := range madPorts(devices) {
		if n, ok := rdmadev.UMAD(p.n); ok {
			files[filepath.Join(devDir, "umad"+strconv.Itoa(p.n))] = deviceFile{n, umad.Mode}
		}
		if n, ok := rdmadev.ISSM(p.n); ok && p.SMI {
			files[filepath.Join(devDir, "issm"+strconv.Itoa(p.n))] = deviceFile{n, umad.Mode}
		}
	}
	return files
}

// madPort is a port as ib_umad numbers it: n is its umad's N, and its issm's
// where it has one.
type madPort struct {
	ClassPort
	device string
	n      int
}

// madPorts are the ports of devices in order, numbered as ib_umad numbers
// them: each port, whatever its link layer, takes the next N.
func madPorts(devices []ClassDevice) []madPort {
	var out []madPort
	for _, d := range devices {
		for _, p := range d.Ports {
			out = append(out, madPort{ClassPort: p, device: d.Name, n: len(out)})
		}
	}
	return out
}

// ensureNode makes full the device file f, leaving one that already is
// alone. A device file can't change its number in place, so anything else
// there, such as the empty file an earlier version wrote or a placeholder
// under a name the simulation now renders, goes first.
func ensureNode(full string, f deviceFile, mknod Mknod) error {
	if rdmadev.IsNode(full, f.number, f.mode) {
		return nil
	}
	if err := os.RemoveAll(full); err != nil {
		return err
	}
	return mknod(full, f.number, f.mode)
}

// classFiles are the class files of devices, with each file's value.
func classFiles(devices []ClassDevice, umad UMAD) map[string]string {
	want := map[string]string{}
	if !umad.Loaded {
		return want
	}
	want["sys/class/infiniband_mad/abi_version"] = "5\n"
	for _, p := range madPorts(devices) {
		n, _ := rdmadev.UMAD(p.n)
		madClassEntry(want, "umad", p, n)
		if p.SMI {
			n, _ := rdmadev.ISSM(p.n)
			madClassEntry(want, "issm", p, n)
		}
	}
	return want
}

// madClassEntry adds the ib_umad class files of one port: kind is umad or
// issm, and number its device file's number, which a dev file names as the
// kernel's does. A port past the layout's room has no number and no dev
// file.
func madClassEntry(want map[string]string, kind string, p madPort, number rdmadev.Number) {
	class := fmt.Sprintf("%s/%s%d", madClassDir, kind, p.n)
	want[class+"/ibdev"] = p.device + "\n"
	want[class+"/port"] = strconv.Itoa(p.Number) + "\n"
	if number != (rdmadev.Number{}) {
		want[class+"/dev"] = number.String() + "\n"
	}
}

// ClearNICClasses removes NICClassDirs from root, and dev too once nothing
// else is in it, so root holds no dev a node that never rendered them lacks.
func ClearNICClasses(root string) error {
	var errs []error
	for _, dir := range NICClassDirs {
		if err := os.RemoveAll(filepath.Join(root, dir)); err != nil {
			errs = append(errs, err)
		}
	}
	if err := os.Remove(filepath.Join(root, "dev")); err != nil &&
		!os.IsNotExist(err) && !errors.Is(err, syscall.ENOTEMPTY) && !errors.Is(err, syscall.EEXIST) {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// writeIfDifferent writes value to full in place with mode, leaving a file
// that already holds both alone.
func writeIfDifferent(full, value string, mode os.FileMode) error {
	if cur, err := os.ReadFile(full); err == nil && string(cur) == value {
		return chmodIfDifferent(full, mode)
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(full, []byte(value), mode); err != nil {
		return err
	}
	// WriteFile's mode is masked by the umask and kept on an existing file.
	return chmodIfDifferent(full, mode)
}

func chmodIfDifferent(full string, mode os.FileMode) error {
	if fi, err := os.Stat(full); err == nil && fi.Mode().Perm() == mode.Perm() {
		return nil
	}
	return os.Chmod(full, mode)
}

// pruneUnwanted removes every entry below root/dir that want doesn't name, or
// lead to.
func pruneUnwanted(root, dir string, want map[string]string) error {
	var doomed []string
	err := filepath.WalkDir(filepath.Join(root, dir), func(p string, d os.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		rel, _ := filepath.Rel(root, p)
		if rel == dir {
			return nil
		}
		if _, ok := want[rel]; ok {
			return nil
		}
		if d.IsDir() {
			for w := range want {
				if strings.HasPrefix(w, rel+"/") {
					return nil
				}
			}
			doomed = append(doomed, p)
			return filepath.SkipDir
		}
		doomed = append(doomed, p)
		return nil
	})
	errs := make([]error, 0, len(doomed)+1)
	errs = append(errs, err)
	for _, p := range doomed {
		errs = append(errs, os.RemoveAll(p))
	}
	return errors.Join(errs...)
}

// LID is the LID the mock subnet manager gives InfiniBand port idx of count
// on the node: the same one the legacy tree renders for its HCA idx.
func LID(nodeName string, idx, count int) uint16 {
	return uint16(hcaLID(nodeID(nodeName), idx, count)) //nolint:gosec // hcaLID stays inside the unicast range
}
