// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package pcisysfs

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/NVIDIA/k8s-test-infra/internal/fsutil"
)

// The two directories that together make the tree readable. Exported because a
// server naming different paths fails open: entries list, every attribute read
// returns ENOENT, and the result is indistinguishable from no tree at all.
const (
	// PCIDevicesRelPath is the flat lookup directory of BDF symlinks.
	PCIDevicesRelPath = "sys/bus/pci/devices"
	// SysDevicesRelPath is the hierarchy those symlinks point into.
	SysDevicesRelPath = "sys/devices"
	// PCIDriversRelPath holds a directory per bound driver, with a BDF
	// symlink for every function the driver binds.
	PCIDriversRelPath = "sys/bus/pci/drivers"
	// PCIDriverNvidiaRelPath holds a BDF symlink for every GPU bound to the
	// nvidia driver. Slurm's gres AutoDetect=nvidia reads each GPU's
	// local_cpulist through it.
	PCIDriverNvidiaRelPath = PCIDriversRelPath + "/" + gpuDriver
)

// gpuDriver is the driver a GPU binds to when its identity names none.
const gpuDriver = "nvidia"

// driverOf is the driver bound to a function: the one its identity names, or
// nvidia for a GPU. A Declared function binds to its own driver alone, so a
// NIC that declares class 0 is no GPU. Anything else, such as an NVSwitch,
// which binds to nvidia-nvswitch on a real node, is rendered unbound.
func driverOf(pci PCI) string {
	if pci.Driver != "" || pci.Declared {
		return pci.Driver
	}
	if pci.Class == 0 || pci.Class == PCIClass3DController {
		return gpuDriver
	}
	return ""
}

// Options controls a single rendering pass.
type Options struct {
	// Topology is the resolved layout to render. Nil or empty renders an
	// empty tree rather than leaving the previous one served.
	Topology *PCIeTopology

	// Identities carries the per-device PCI identity (device_id /
	// subsystem_id) keyed by lowercased BDF. A BDF present in the topology
	// but absent here still gets attribute files with the NVIDIA vendor
	// default, so lspci never fatals on a missing `vendor`.
	Identities map[string]PCI

	// OverlayRoot is the fake-root directory. The renderer writes to
	// <OverlayRoot>/sys/... and creates OverlayRoot itself if it is missing.
	// Required when Topology is non-empty. Otherwise Render returns an error.
	// An empty Topology empties the tree under OverlayRoot rather than
	// leaving it alone.
	OverlayRoot string

	// KernelFiles renders what the kernel adds to every function beyond the
	// attributes libpci reads: modalias, uevent, the subsystem link, the
	// driver link, and a directory under sys/bus/pci/drivers for every bound
	// driver. Without it a render removes them, and only GPUs are linked from
	// the nvidia driver's directory.
	KernelFiles bool

	// HostLinks are functions of the node's own that the tree shows as the
	// node's kernel has them (see HostLink). A link whose root complex the
	// topology renders is left out.
	HostLinks []HostLink

	// HostSys is the node's own /sys as a reader of the tree sees it, where
	// a host link's root complex points; /sys when empty. A tree served over
	// /sys/devices replaces that /sys/devices in its readers, so a link
	// there would point at itself: such a tree sets HostSysMountPath, where
	// those readers get the node's own.
	HostSys string
}

// HostSysMountPath is where a container served the tree over /sys/devices
// finds the node's own /sys/devices, read-only, at HostSysMountPath/devices.
// A host link's root complex in that tree points there (Options.HostSys).
const HostSysMountPath = "/run/nvml-mock/host-sys"

// Render writes the entire tree. It is idempotent and converging: existing
// directories are reused, existing files are truncated and rewritten, existing
// symlinks are removed and recreated so a stale relative target does not linger,
// and entries the new topology no longer declares are pruned.
func Render(o Options) error {
	empty := o.Topology == nil || len(o.Topology.RootComplexes) == 0
	if o.OverlayRoot == "" {
		if empty {
			return nil
		}
		return errors.New("pcisysfs render: OverlayRoot is required")
	}

	// A profile declaring no PCI devices means an empty tree, not the previous
	// profile's: leftovers would go on being served at the kernel paths as if
	// the node still simulated those GPUs.
	if empty {
		return prune(o.OverlayRoot, &PCIeTopology{}, nil, &layout{}, nil)
	}

	l, err := newLayout(o.Topology, o.Identities)
	if err != nil {
		return fmt.Errorf("pcisysfs render: %w", err)
	}

	root := o.OverlayRoot
	if err := mkdirServed(root, o.KernelFiles); err != nil {
		return err
	}

	for _, rc := range o.Topology.RootComplexes {
		if err := renderRootComplex(root, rc, o.Identities, l, o.KernelFiles); err != nil {
			return fmt.Errorf("rendering %s: %w", rc.ID, err)
		}
	}

	roots := hostRoots(o.HostLinks, o.Topology)
	if err := renderHostLinks(root, o.HostSys, o.HostLinks, roots); err != nil {
		return fmt.Errorf("pcisysfs render: link host functions: %w", err)
	}

	// Pruning last means a wanted device is never briefly absent: the window
	// holds the union of the old and new trees rather than a gap.
	return prune(root, o.Topology, o.Identities, l, o.HostLinks)
}

// mkdirServed creates the directories the CDI spec serves. With kernel that
// includes the drivers' directory, served whole beside the devices, so it
// exists even with nothing bound.
func mkdirServed(root string, kernel bool) error {
	dirs := []string{PCIDevicesRelPath, SysDevicesRelPath}
	if kernel {
		dirs = append(dirs, PCIDriversRelPath)
	}
	for _, d := range dirs {
		if err := mkdirAll(root, d); err != nil {
			return err
		}
	}
	return nil
}

// Clear tears the tree down for good, emptying the three served directories
// without replacing them.
//
// The distinction matters because those directories are CDI mount sources: a
// consumer container binds their inodes when it starts and keeps them across an
// agent restart, so removing and re-rendering leaves it reading an empty tree
// until something recreates the pod. Everything below them goes, DMI included,
// which is what separates this from rendering an empty topology.
func Clear(root string) error {
	return errors.Join(
		prune(root, &PCIeTopology{}, nil, &layout{}, nil),
		// prune spares what the renderer does not own; a teardown owns all of it.
		fsutil.PruneDir(filepath.Join(root, SysDevicesRelPath), func(string) bool { return false }),
	)
}

// safeName reports whether name can be joined under OverlayRoot as a single
// directory. Every root-complex ID and BDF becomes a path component, so one
// carrying a separator or a parent reference writes outside the tree. Callers
// are expected to have validated their input; this is the backstop that keeps a
// hand-authored bus_id from reaching the host filesystem.
func safeName(name string) bool {
	return name != "" && name != "." && name != ".." &&
		!strings.ContainsAny(name, `/\`)
}

// wanted is what the topology renders: the functions on each root complex's
// root bus, every BDF, and the driver each one binds to.
func wanted(topo *PCIeTopology, ids map[string]PCI, l *layout) (
	perRoot map[string]map[string]bool, allBDFs map[string]bool, bound map[string]string) {
	perRoot = make(map[string]map[string]bool, len(topo.RootComplexes))
	allBDFs = make(map[string]bool)
	bound = make(map[string]string)
	for _, rc := range topo.RootComplexes {
		devs := make(map[string]bool, len(rc.Devices))
		for _, bdf := range rc.Devices {
			bdfLower := strings.ToLower(bdf)
			allBDFs[bdfLower] = true
			// A root complex directory holds the functions on its root bus.
			if filepath.Dir(l.dir[bdfLower]) == filepath.Join(SysDevicesRelPath, rc.ID) {
				devs[bdfLower] = true
			}
			bound[bdfLower] = driverOf(ids[bdfLower])
		}
		perRoot[rc.ID] = devs
	}
	return perRoot, allBDFs, bound
}

// prune removes entries the topology no longer declares. Rendering alone is
// additive, so a device set that shrinks or is re-addressed would otherwise
// leave orphans that lspci keeps enumerating and NVML no longer reports.
// The host links the tree still shows stay; one it no longer shows loses its
// link, and nothing below a linked root is ever walked.
func prune(root string, topo *PCIeTopology, ids map[string]PCI, l *layout, links []HostLink) error {
	perRoot, allBDFs, bound := wanted(topo, ids, l)
	roots := hostRoots(links, topo)
	for addr := range hostAddrs(links, roots) {
		allBDFs[addr] = true
	}

	errs := []error{
		// The flat lookup directory holds only BDF symlinks.
		fsutil.PruneDir(filepath.Join(root, PCIDevicesRelPath),
			func(name string) bool { return allBDFs[name] }),
		pruneDrivers(root, bound),
	}

	devicesDir := filepath.Join(root, SysDevicesRelPath)
	entries, err := os.ReadDir(devicesDir)
	if err != nil && !os.IsNotExist(err) {
		errs = append(errs, fmt.Errorf("read %s: %w", devicesDir, err))
	}

	for _, e := range entries {
		rcDir := filepath.Join(devicesDir, e.Name())
		if e.Type()&fs.ModeSymlink != 0 {
			// Never walked, which would prune the kernel's tree.
			errs = append(errs, pruneRootLink(rcDir, roots))
			continue
		}
		// libmockfs rewrites only /sys/devices/pci*, so anything without that
		// prefix belongs to something other than this renderer.
		if !strings.HasPrefix(e.Name(), "pci") {
			continue
		}

		devs, wanted := perRoot[e.Name()]
		if !wanted {
			if err := os.RemoveAll(rcDir); err != nil {
				errs = append(errs, fmt.Errorf("remove %s: %w", rcDir, err))
			}
			continue
		}

		// A rendered root complex contains device directories and nothing else.
		errs = append(errs, fsutil.PruneDir(rcDir, func(name string) bool { return devs[name] }))
		for name := range devs {
			errs = append(errs, pruneBelow(root, filepath.Join(SysDevicesRelPath, e.Name(), name), l))
		}
	}

	return errors.Join(errs...)
}

// pruneRootLink unlinks the link at path, an entry of sys/devices, unless
// it is a host link's root the tree still shows. A link that is neither a
// root complex nor one renderHostLinks made belongs to something else.
func pruneRootLink(path string, roots map[string]bool) error {
	name := filepath.Base(path)
	if roots[name] {
		return nil
	}
	target, err := os.Readlink(path)
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	if !strings.HasPrefix(name, "pci") && !isHostRootLink(name, target) {
		return nil
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove %s: %w", path, err)
	}
	return nil
}

// pruneBelow removes the functions below the device directory rel that the
// layout no longer places there, and so on down. Attributes, and the
// directories other renderers keep in a function, such as infiniband and
// net, are left alone.
func pruneBelow(root, rel string, l *layout) error {
	entries, err := os.ReadDir(filepath.Join(root, rel))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read %s: %w", rel, err)
	}
	var errs []error
	for _, e := range entries {
		if !e.IsDir() || !bdfPattern.MatchString(e.Name()) {
			continue
		}
		child := filepath.Join(rel, e.Name())
		if l.dir[e.Name()] != child {
			if err := os.RemoveAll(filepath.Join(root, child)); err != nil {
				errs = append(errs, fmt.Errorf("remove %s: %w", child, err))
			}
			continue
		}
		errs = append(errs, pruneBelow(root, child, l))
	}
	return errors.Join(errs...)
}

// pruneDrivers leaves each driver directory with the functions bound says it
// binds, unbinding those that stopped existing or moved to another driver.
func pruneDrivers(root string, bound map[string]string) error {
	driversDir := filepath.Join(root, PCIDriversRelPath)
	drivers, err := os.ReadDir(driversDir)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("read %s: %w", driversDir, err)
	}
	var errs []error
	for _, d := range drivers {
		dir := filepath.Join(driversDir, d.Name())
		errs = append(errs, fsutil.PruneDir(dir, func(name string) bool { return bound[name] == d.Name() }))
		// A driver that binds nothing any more goes, but nvidia's directory
		// stays, since the GPUs are linked from it with or without kernel
		// files.
		if d.Name() != gpuDriver {
			if err := os.Remove(dir); err != nil && !os.IsNotExist(err) && !isNotEmpty(err) {
				errs = append(errs, fmt.Errorf("remove %s: %w", dir, err))
			}
		}
	}
	return errors.Join(errs...)
}

func renderRootComplex(root string, rc RootComplex, ids map[string]PCI, l *layout, kernel bool) error {
	if !safeName(rc.ID) {
		return fmt.Errorf("root complex id %q is not a path component", rc.ID)
	}

	if err := mkdirRootComplex(root, rc.ID); err != nil {
		return err
	}

	for _, bdf := range rc.Devices {
		if !safeName(bdf) {
			return fmt.Errorf("device %q is not a path component", bdf)
		}

		// Normalize once: sysfs paths are case-insensitive on most
		// filesystems but tooling (libpciaccess, lspci) compares
		// strings literally, so render lowercase to match the kernel.
		bdfLC := strings.ToLower(bdf)

		devDir := l.dir[bdfLC]
		if err := mkdirAll(root, devDir); err != nil {
			return err
		}
		pci := ids[bdfLC]
		if err := renderLocality(root, devDir, rc, pci); err != nil {
			return err
		}

		if err := renderDeviceAttrs(root, devDir, bdfLC, pci, l, kernel); err != nil {
			return fmt.Errorf("attrs for %s: %w", bdfLC, err)
		}

		// Relative target matches what the kernel emits, so readlink()
		// consumers (realpath, deviceattribute) resolve to the same
		// canonical path they would on real Linux.
		linkPath := filepath.Join(root, PCIDevicesRelPath, bdfLC)
		linkTarget := filepath.Join("..", "..", "..", strings.TrimPrefix(devDir, "sys/"))
		if err := replaceSymlink(linkPath, linkTarget); err != nil {
			return fmt.Errorf("symlink %s -> %s: %w",
				filepath.Join(PCIDevicesRelPath, bdfLC), linkTarget, err)
		}

		if err := renderDriverBinding(root, devDir, bdfLC, driverOf(pci), kernel); err != nil {
			return err
		}
	}
	return nil
}

// renderLocality writes where a device sits relative to the CPUs: the NUMA
// node of its root complex, unless the function names its own, and, when
// known, the CPUs local to the root complex.
func renderLocality(root, devDir string, rc RootComplex, pci PCI) error {
	numa := rc.NUMANode
	if pci.NUMANode != nil {
		numa = *pci.NUMANode
	}
	if err := writeFile(root, filepath.Join(devDir, "numa_node"), fmt.Sprintf("%d\n", numa)); err != nil {
		return err
	}
	cpuListPath := filepath.Join(devDir, "local_cpulist")
	if rc.CPUList == "" {
		if err := os.Remove(filepath.Join(root, cpuListPath)); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove %s: %w", cpuListPath, err)
		}
		return nil
	}
	return writeFile(root, cpuListPath, rc.CPUList+"\n")
}

// renderDriverBinding binds a function to its driver both ways, as the kernel
// does: the driver's directory links to the function and, with kernel, the
// function's driver link names the driver. A function without a driver loses
// its driver link; prune drops it from the driver directory it had.
func renderDriverBinding(root, devDir, bdf, driver string, kernel bool) error {
	driverLink := filepath.Join(root, devDir, "driver")
	if driver == "" || !kernel {
		if err := os.Remove(driverLink); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("unbind %s: %w", bdf, err)
		}
	}
	if driver == "" {
		return nil
	}
	if !safeName(driver) {
		return fmt.Errorf("driver %q is not a path component", driver)
	}

	linkPath := filepath.Join(root, PCIDriversRelPath, driver, bdf)
	linkTarget := filepath.Join("..", "..", "..", "..", strings.TrimPrefix(devDir, "sys/"))
	if err := replaceSymlink(linkPath, linkTarget); err != nil {
		return fmt.Errorf("symlink %s -> %s: %w",
			filepath.Join(PCIDriversRelPath, driver, bdf), linkTarget, err)
	}
	if !kernel {
		return nil
	}
	// lspci -k and tools that look for GPUs bound to nvidia read this link.
	if err := replaceSymlink(driverLink, upToSys(devDir)+"bus/pci/drivers/"+driver); err != nil {
		return fmt.Errorf("driver link of %s: %w", bdf, err)
	}
	return nil
}

// upToSys is the relative path from the directory rel below sys/ back to
// sys/, such as "../../../" for sys/devices/pci0000:00/0000:07:00.0.
func upToSys(rel string) string {
	return strings.Repeat("../", strings.Count(strings.TrimPrefix(filepath.Clean(rel), "sys/"), "/")+1)
}

// nvidiaVendorID is the PCI vendor ID for NVIDIA Corporation (0x10de). It is
// the fallback vendor when a device carries no identity, so lspci never fatals
// on a missing `vendor` file.
const nvidiaVendorID = 0x10de

// PCIClass3DController is the sysfs `class` value for NVIDIA data-center GPUs:
// base class 0x03 (display controller), subclass 0x02 (3D controller),
// prog-if 0x00. This is how real H100/A100 boards enumerate under lspci.
const PCIClass3DController = 0x030200

// PCIClassBridge is the sysfs `class` value an NVSwitch enumerates with: base
// class 0x06 (bridge), subclass 0x80 (other bridge), prog-if 0x00. lspci
// renders it as the bare "Bridge" class name, which is why an NVSwitch on a
// real HGX baseboard reads "Bridge: NVIDIA Corporation GH100 [H100 NVSwitch]".
//
// Despite the bridge class the device is a PCI endpoint, not a PCI-to-PCI
// bridge, so its config-space header type stays 0x00 like a GPU's.
const PCIClassBridge = 0x068000

// pciResourceBARs is the number of "start end flags" lines a Linux kernel
// emits in a device's `resource` file (6 standard BARs + expansion ROM).
const pciResourceBARs = 7

// pciResource is the all-zero `resource` file content matching the kernel's
// `0x%016x 0x%016x 0x%016x` per-BAR layout. Zero rows mean "no BAR", which is
// truthful for a mock and keeps `lspci -v` from erroring.
var pciResource = strings.Repeat(
	"0x0000000000000000 0x0000000000000000 0x0000000000000000\n",
	pciResourceBARs,
)

// renderDeviceAttrs writes the sysfs attribute files libpci reads for a
// single device. The NVML packed identity words are unpacked as the kernel
// exposes them: device_id = (device<<16)|vendor, subsystem_id =
// (subdevice<<16)|subvendor. When no identity is known the vendor defaults
// to NVIDIA and the class to a GPU's, so the mandatory `vendor`/`device`/
// `class` files still exist for a BDF the topology names and nothing claims.
// A Declared identity renders as given.
func renderDeviceAttrs(root, devDir, bdf string, pci PCI, l *layout, kernel bool) error {
	vendor, device, subVendor, subDevice, class := identity(pci)
	modalias := fmt.Sprintf("pci:v%08Xd%08Xsv%08Xsd%08Xbc%02Xsc%02Xi%02X",
		vendor, device, subVendor, subDevice, class>>16, (class>>8)&0xff, class&0xff)
	uevent := ""
	if d := driverOf(pci); d != "" {
		uevent = "DRIVER=" + d + "\n"
	}
	uevent += fmt.Sprintf("PCI_CLASS=%X\nPCI_ID=%04X:%04X\nPCI_SUBSYS_ID=%04X:%04X\nPCI_SLOT_NAME=%s\nMODALIAS=%s\n",
		class, vendor, device, subVendor, subDevice, bdf, modalias)

	// libpci reads these with die-on-error; they must exist.
	writes := []struct{ name, val string }{
		{"vendor", fmt.Sprintf("0x%04x\n", vendor)},
		{"device", fmt.Sprintf("0x%04x\n", device)},
		{"class", fmt.Sprintf("0x%06x\n", class)},
		{"revision", fmt.Sprintf("0x%02x\n", pci.Revision)},
		{"irq", "0\n"},
		// Optional but cheap; lets lspci print the subsystem line.
		{"subsystem_vendor", fmt.Sprintf("0x%04x\n", subVendor)},
		{"subsystem_device", fmt.Sprintf("0x%04x\n", subDevice)},
		// The kernel emits one "start end flags" line per resource;
		// all-zero means "no BAR", which is truthful for a mock.
		{"resource", pciResource},
	}
	for _, w := range writes {
		if err := writeFile(root, filepath.Join(devDir, w.name), w.val); err != nil {
			return err
		}
	}
	if err := renderKernelFiles(root, devDir, modalias, uevent, kernel); err != nil {
		return err
	}
	if err := renderVPD(root, devDir, pci.VPD); err != nil {
		return err
	}

	// Providing a synthetic config space silences the
	// "pcilib: Cannot open .../config" warning and makes `lspci -x` render
	// a coherent header.
	return writeConfigSpace(root, filepath.Join(devDir, "config"), configSpace{
		vendor: uint16(vendor), device: uint16(device),
		subVendor: uint16(subVendor), subDevice: uint16(subDevice),
		class:         class,
		revision:      pci.Revision,
		vgpuHost:      pci.VGPUHostDriver,
		bridge:        pci.Bridge,
		bus:           primaryBus(bdf),
		secondary:     l.secondary[bdf],
		subordinate:   l.subordinate[bdf],
		multiFunction: l.multiFunction[bdf],
	})
}

// kernelFiles are the files renderKernelFiles owns in a function's directory.
var kernelFiles = []string{"modalias", "uevent", "subsystem"}

// renderKernelFiles writes, with kernel, the modalias, uevent and subsystem
// link the kernel creates for every function: module loading and libibverbs
// match a device by its modalias, and rdma_topo skips a function without
// one. Without kernel it removes them.
func renderKernelFiles(root, devDir, modalias, uevent string, kernel bool) error {
	if !kernel {
		for _, name := range kernelFiles {
			if err := os.Remove(filepath.Join(root, devDir, name)); err != nil && !os.IsNotExist(err) {
				return fmt.Errorf("remove %s: %w", name, err)
			}
		}
		return nil
	}
	if err := writeFile(root, filepath.Join(devDir, "modalias"), modalias+"\n"); err != nil {
		return err
	}
	if err := writeFile(root, filepath.Join(devDir, "uevent"), uevent); err != nil {
		return err
	}
	if err := replaceSymlink(filepath.Join(root, devDir, "subsystem"), upToSys(devDir)+"bus/pci"); err != nil {
		return fmt.Errorf("subsystem link: %w", err)
	}
	return nil
}

// identity is the IDs and class pci renders with: as given when Declared,
// otherwise with an NVIDIA GPU's in place of each zero.
func identity(pci PCI) (vendor, device, subVendor, subDevice, class uint32) {
	vendor = pci.DeviceID & 0xffff
	device = (pci.DeviceID >> 16) & 0xffff
	subVendor = pci.SubsystemID & 0xffff
	subDevice = (pci.SubsystemID >> 16) & 0xffff
	class = pci.Class
	if pci.Declared {
		return vendor, device, subVendor, subDevice, class
	}
	if vendor == 0 {
		vendor = nvidiaVendorID
	}
	// A bridge without a subsystem ID capability reports 0000:0000.
	if subVendor == 0 && !pci.Bridge {
		subVendor = vendor
	}
	if class == 0 {
		class = PCIClass3DController
	}
	return vendor, device, subVendor, subDevice, class
}

// primaryBus is the bus a function sits on, which is a bridge's primary bus;
// 0 for an address that names none.
func primaryBus(bdf string) uint8 {
	b, _ := busOf(bdf)
	return b
}

// renderVPD writes a function's vital product data, readable by root alone as
// the kernel has it, or removes it from a function that has none.
func renderVPD(root, devDir string, vpd []byte) error {
	path := filepath.Join(root, devDir, "vpd")
	if vpd == nil {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove vpd: %w", err)
		}
		return nil
	}
	if err := os.WriteFile(path, vpd, 0o600); err != nil {
		return fmt.Errorf("write vpd: %w", err)
	}
	// WriteFile keeps the mode of a file that exists.
	if err := os.Chmod(path, 0o600); err != nil {
		return fmt.Errorf("chmod vpd: %w", err)
	}
	return nil
}

// configSpace is the identity a synthetic PCI config-space header carries.
type configSpace struct {
	vendor, device       uint16
	subVendor, subDevice uint16
	class                uint32
	revision             uint8
	vgpuHost             *VGPUHostDriver
	// bridge selects a type 1 header with the bus numbers below; lspci -t
	// builds its tree from them.
	bridge                      bool
	bus, secondary, subordinate uint8
	multiFunction               bool
}

// writeConfigSpace emits a minimal 256-byte PCI configuration space with the
// identity, class, and header-type fields populated — enough for libpci to
// parse the header without erroring. A vGPU guest additionally carries
// the vGPU vendor capability; all other bytes are zero.
func writeConfigSpace(root, rel string, id configSpace) error {
	cfg := make([]byte, 256)
	binary.LittleEndian.PutUint16(cfg[0x00:], id.vendor)
	binary.LittleEndian.PutUint16(cfg[0x02:], id.device)
	cfg[0x08] = id.revision
	// Class code at 0x09-0x0b: prog-if, subclass, base class.
	cfg[0x09] = byte(id.class & 0xff)
	cfg[0x0a] = byte((id.class >> 8) & 0xff)
	cfg[0x0b] = byte((id.class >> 16) & 0xff)
	if id.bridge {
		// Type 1 header: primary, secondary and subordinate bus numbers.
		cfg[0x0e] = 0x01
		cfg[0x18] = id.bus
		cfg[0x19] = id.secondary
		cfg[0x1a] = id.subordinate
	} else {
		// Type 0 header (normal device).
		binary.LittleEndian.PutUint16(cfg[0x2c:], id.subVendor)
		binary.LittleEndian.PutUint16(cfg[0x2e:], id.subDevice)
	}
	if id.multiFunction {
		cfg[0x0e] |= 0x80
	}
	if id.vgpuHost != nil {
		writeVGPUCapability(cfg, *id.vgpuHost)
	}

	full := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", filepath.Dir(rel), err)
	}
	if err := os.WriteFile(full, cfg, 0o644); err != nil {
		return fmt.Errorf("write %s: %w", rel, err)
	}
	return nil
}

// The vGPU vendor-specific capability, in the layout the host driver gives a
// vGPU and GPU Feature Discovery parses: ID 0x09, next pointer, length, the
// signature "VF", then records. Record 0 holds the host driver version and
// branch in fixed 10-byte NUL-padded fields; engine validation keeps both
// within that width.
const (
	pciStatusOffset         = 0x06
	pciStatusCapabilityList = 0x10
	pciCapabilityPointer    = 0x34
	pciCapVendorSpecific    = 0x09
	vgpuCapabilityOffset    = 0xd0
	vgpuDriverFieldLength   = 10
	vgpuDriverRecordLength  = 2 + 2*vgpuDriverFieldLength
	vgpuCapabilityLength    = 5 + vgpuDriverRecordLength
)

func writeVGPUCapability(cfg []byte, host VGPUHostDriver) {
	cfg[pciStatusOffset] |= pciStatusCapabilityList
	cfg[pciCapabilityPointer] = vgpuCapabilityOffset
	c := cfg[vgpuCapabilityOffset : vgpuCapabilityOffset+vgpuCapabilityLength]
	c[0] = pciCapVendorSpecific
	c[1] = 0 // last capability in the chain
	c[2] = vgpuCapabilityLength
	c[3], c[4] = 'V', 'F'
	c[5] = 0 // host driver record
	c[6] = vgpuDriverRecordLength
	copy(c[7:7+vgpuDriverFieldLength], host.Version)
	copy(c[7+vgpuDriverFieldLength:], host.Branch)
}

// replaceSymlink ensures `path` is a symlink pointing at `target`,
// removing any stale file/symlink in the way first. Symlink atomicity
// matters less here than predictable re-render behavior: a previous run
// may have left a symlink to a different root complex if the topology
// was edited between runs.
func replaceSymlink(path, target string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", filepath.Dir(path), err)
	}
	// `os.Remove` returns nil if the path doesn't exist on some
	// platforms but errors on others; tolerate both shapes.
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("clear %s: %w", path, err)
	}
	if err := os.Symlink(target, path); err != nil {
		return fmt.Errorf("create symlink %s: %w", path, err)
	}
	return nil
}

func mkdirAll(root, rel string) error {
	if err := os.MkdirAll(filepath.Join(root, rel), 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", rel, err)
	}
	return nil
}

func writeFile(root, rel, contents string) error {
	full := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", filepath.Dir(rel), err)
	}
	if err := os.WriteFile(full, []byte(contents), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", rel, err)
	}
	return nil
}

// isNotEmpty reports whether err is the error removing a non-empty directory
// gives.
func isNotEmpty(err error) bool {
	return errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.EEXIST)
}
