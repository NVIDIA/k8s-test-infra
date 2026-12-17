// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package inject

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.uber.org/zap"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"

	"github.com/NVIDIA/k8s-test-infra/internal/ibroot"
	"github.com/NVIDIA/k8s-test-infra/internal/procfshook"
	"github.com/NVIDIA/k8s-test-infra/internal/syslayer"
)

// nodeSysfs is the node's /sys. A hostPath volume of it reaches the runtime
// as a bind mount with this source; the container's own sysfs has the
// source "sysfs".
const nodeSysfs = "/sys"

// Node daemons such as Topograph, NFD and node_exporter read the node itself
// through a hostPath /sys and their own /proc, not through the overlay, so the
// GPU and InfiniBand selections never reach them. MEP-0014 serves them the
// simulated node instead, the merged /sys and /proc/driver, under one rule:
//
//	the container mounts the node's /sys through a hostPath
//	AND (its pod carries the host-sys label OR matches a configured pod selector)
//	AND its pod doesn't set the host-sys label to "false"
//
// GPU-only users opt nothing in, so they see no change. Mokka's own pods read
// the node's real /sys on purpose and are never served.

// hostSysSelected applies that rule. Excluded namespaces never get here.
func hostSysSelected(cfg Config, container Container) bool {
	if !cfg.NodeNetworkSurfaces || len(hostSysMounts(cfg, container)) == 0 {
		return false
	}
	// An explicit "false" keeps a pod out even when a selector matches it,
	// so one DaemonSet can leave a broad selector without opting out of
	// everything else with the inject annotation.
	if value, ok := container.PodLabels[cfg.HostSysLabel]; ok {
		switch {
		case strings.EqualFold(value, "true"):
			return true
		case strings.EqualFold(value, "false"):
			return false
		}
	}
	set := labels.Set(container.PodLabels)
	for _, selector := range cfg.HostSysPodSelectors {
		if selector.Matches(set) {
			return true
		}
	}
	return false
}

// hostSysMounts returns the container's mounts of the node's /sys, or nil
// for a container that mounts Mokka's own tree: Mokka's pods read the node's
// real /sys, and must not get the merged view.
func hostSysMounts(cfg Config, container Container) []Mount {
	var mounts []Mount
	for _, m := range container.Mounts {
		source := filepath.Clean(m.Source)
		if source == cfg.HostOverlayPath || strings.HasPrefix(source, cfg.HostOverlayPath+"/") {
			return nil
		}
		if source == nodeSysfs && m.Type != "sysfs" {
			mounts = append(mounts, m)
		}
	}
	return mounts
}

// sharedWithNode reports whether mounts made under m reach the node, as with
// mountPropagation Bidirectional: an overlay there would cover the node's
// own /sys for every process on it.
func sharedWithNode(m Mount) bool {
	for _, option := range m.Options {
		if option == "shared" || option == "rshared" {
			return true
		}
	}
	return false
}

// attachProcfsHook has the runtime run the procfs hook in the container, so
// a static Go reader finds the simulated GPUs under /proc/driver. runc
// refuses a spec mount inside /proc, so a hook makes the mount instead.
//
// The node agent marks a node that serves the view and installs the binary
// there. It withdraws the marker as soon as the node stops serving, or, when
// the agent itself stops, once this plugin stops. It never removes the
// binary; the next install replaces it. A node without NIC slots says no by
// the marker's absence. Injecting a hook the runtime cannot run would fail
// the container, so the reference is emitted only while the binary has the
// size the marker records.
func attachProcfsHook(cfg Config, container Container, adjustment *Adjustment) {
	binary := procfshook.BinaryPath(cfg.HostOverlayPath)
	want, err := procfshook.ReadServing(procfshook.ServingPath(cfg.HostOverlayPath))
	if errors.Is(err, fs.ErrNotExist) {
		zap.L().Debug("this node serves no /proc/driver; the container keeps its own",
			zap.String("namespace", container.Namespace), zap.String("container", container.Name))
		return
	}
	if err == nil {
		var info fs.FileInfo
		if info, err = os.Stat(binary); err == nil && info.Size() != want.Size {
			err = fmt.Errorf("the procfs hook binary has %d bytes, the node agent installed %d (sha256 %s)", info.Size(), want.Size, want.SHA256)
		}
	}
	if err != nil {
		zap.L().Warn("the procfs hook is not as the node agent installed it; the container keeps its own /proc/driver",
			zap.String("namespace", container.Namespace), zap.String("container", container.Name), zap.Error(err))
		return
	}
	adjustment.Hooks = append(adjustment.Hooks, Hook{
		Path: binary,
		Args: procfshook.Args(binary, procfshook.Options{
			Source:   procfshook.SourcePath(cfg.HostOverlayPath),
			Reports:  procfshook.ReportsPath(cfg.HostOverlayPath),
			Deadline: procfshook.Deadline,
			Wait:     procfshook.Wait,
		}),
		Timeout: procfshook.Timeout,
	})
	zap.L().Debug("serving /proc/driver to a node daemon",
		zap.String("namespace", container.Namespace), zap.String("container", container.Name))
}

// mergeHostSys stacks Mokka's sysfs layer over each hostPath /sys of the
// container ("ports" mode, MEP-0014), so the node daemon finds the simulated
// PCI tree beside the node's own devices, and each simulated port's NIC:
//
//	<dest>/devices                   Mokka's root complexes over /sys/devices
//	<dest>/devices/<entry>           each of the node's own entries, bound back as it is
//	<dest>/devices/virtual/net/<p>   per live port: its device link over the kernel's entry
//	<dest>/bus/pci/devices           Mokka's lookup links over /sys/bus/pci/devices
//	<dest>/bus/pci/drivers           Mokka's driver directories over /sys/bus/pci/drivers
//	<dest>/class/infiniband          Mokka's RDMA class links over the node's, where the kernel has one
//	<dest>/class/infiniband_verbs    Mokka's verbs class links over the node's, likewise
//	<dest>/class/infiniband_mad      Mokka's MAD class entries over the node's, likewise
//	<dest>/class                     Mokka's class directories over the node's, where it lacks an RDMA class
//	<dest>/class/net                 each simulated port's class link into its NIC function, over the node's
//
// and, with any of them, the agent's RDMA device files over the container's
// hostPath /dev/infiniband (see rdmaDeviceFiles). On a node that simulates
// RDMA devices, a container that would keep any of the node's RDMA device
// files gets no merged /sys at all, so it never pairs a simulated device with
// a file of the node's.
//
// The node's own entries are bound back because an overlay caches its
// lookups: a host device removed and created again under the same name, as a
// CNI does with interfaces, would read "stale file handle" through it (see
// nodeDevices). Only the simulated root complexes stay behind the overlay.
// Mokka's own ports get their small overlay each, and a port created after
// the container started has no device link there until it restarts. The
// binds are recursive, so the NUMA tree the node agent's NUMA simulator
// mounts over the node's devices/system/node shows through system, and
// bus/node/devices, outside the overlay, still resolves.
//
// Each RDMA class overlay needs the node's class directory as its mount
// point, which exists only once the kernel has loaded ib_core (ib_uverbs for
// infiniband_verbs, ib_umad for infiniband_mad); sysfs takes no mkdir, and a
// missing mount point fails the container. The plugin checks its own /sys,
// where a class directory exists whenever the node's does, and stacks a class
// only where the layer has simulated entries in it. A simulated device named
// like one of the node's hides the node's there; the node agent reports that.
// Where the node lacks an RDMA class the layer has entries in, as on a kernel
// without RDMA support such as Docker Desktop's, /sys/class itself is the
// only mount point: the layer's class directory is stacked over the node's,
// and each of the node's own classes is bound back as it is, so only the
// classes the node lacks sit behind that overlay and no node entry goes stale
// there (see nodeClasses). Each RDMA class the node lacks is then bound from
// the layer above that overlay, as the node's own classes are bound back:
//
//	<dest>/class                     Mokka's class directories over /sys/class
//	<dest>/class/<class>             each of the node's own classes, bound back
//	<dest>/class/<rdma class>        each RDMA class the node lacks, bound from the layer
//
// An overlay keeps what it looked up, so an entry the agent removes from the
// layer, as a missing character device fault does with a device's umad and
// uverbs entries, would still read by name through it, and one it puts back
// would stay unreadable to a consumer that looked it up while it was gone. A
// bind serves the layer's entries as they are. A class the node has stays
// overlaid, beside the node's own entries, and the agent applies no such
// fault there.
//
// class/net links each simulated port into its function's net/<port>, as
// the kernel links a physical NIC's netdev, so a consumer that reads the PCI
// function from the target of /sys/class/net/<port>, such as dranet, finds
// it; the kernel's link for a virtual link, such as a tap, leads to
// devices/virtual/net. The node's own links show through below, a link
// created after the container started included. It is stacked even while no
// port is on the node, as while the agent restarts: the overlay keeps what
// it looks up, so a port's link must be there before the port is. Like the
// bus/pci overlays, a node link the container looked up, deleted and created
// again reads "stale file handle" there until it restarts. A link that took
// a port's name while the agent was down would be hidden by the port's, so
// then class/net is left as the node's.
//
// The node agent writes the layer's ready marker, holding the node's boot
// ID, only once the kernel has accepted sysfs as an overlay lower layer. A
// mount the runtime rejects fails the container, so without a marker from
// the current boot nothing is mounted: a node rebooted onto a kernel that
// refuses the overlay keeps the old marker until the agent probes again.
func mergeHostSys(cfg Config, container Container, adjustment *Adjustment) {
	if err := layerReady(cfg, syslayer.ReadyPath(cfg.HostOverlayPath)); err != nil {
		zap.L().Debug("this node serves no merged /sys; the container reads the node's",
			zap.String("namespace", container.Namespace), zap.String("container", container.Name), zap.Error(err))
		return
	}
	dests := mergeDests(cfg, container)
	if len(dests) == 0 {
		return
	}
	gpus, ok := "", true
	if overlapsGPUSpecSys(dests) {
		gpus, ok = retargetRuntimeGPUs(cfg, container)
	}
	if !ok {
		return
	}
	binds, err := rdmaDeviceFiles(cfg, container)
	if err != nil {
		if simulatesRDMA(cfg) {
			zap.L().Warn("not merging /sys: the container would pair the simulated RDMA devices with the node's own device files; it reads the node's /sys",
				zap.String("namespace", container.Namespace), zap.String("container", container.Name), zap.Error(err))
			return
		}
		// Without a simulated RDMA device, the node's files pair with
		// nothing in the merged /sys.
		zap.L().Debug("serving no RDMA device files; this node simulates no RDMA device",
			zap.String("namespace", container.Namespace), zap.String("container", container.Name), zap.Error(err))
	}
	plan := planSysMerge(cfg)
	for _, dest := range dests {
		adjustment.Mounts = append(adjustment.Mounts, plan.deviceMounts(dest)...)
		stampPorts(cfg, plan.ports, adjustment)
		adjustment.Mounts = append(adjustment.Mounts, plan.classMounts(dest)...)
	}
	adjustment.Mounts = append(adjustment.Mounts, binds...)
	if gpus != "" {
		adjustment.Env = append(adjustment.Env, gpus)
	}
	zap.L().Debug("serving the merged /sys to a node daemon",
		zap.String("namespace", container.Namespace), zap.String("container", container.Name), zap.Int("ports", len(plan.ports)))
}

// mergeDests are the destinations of the container's hostPath /sys mounts
// that mergeHostSys can merge into: a mount shared with the node is left as
// the node's, since a mount under it would show on the node too.
func mergeDests(cfg Config, container Container) []string {
	var dests []string
	for _, m := range hostSysMounts(cfg, container) {
		dest := filepath.Clean(m.Destination)
		if sharedWithNode(m) {
			zap.L().Warn("not merging /sys into a mount shared with the node; the container reads the node's own",
				zap.String("namespace", container.Namespace), zap.String("container", container.Name), zap.String("destination", dest))
			continue
		}
		dests = append(dests, dest)
	}
	return dests
}

// sysMerge is what mergeHostSys stacks over each hostPath /sys of a
// container, read once from the node and the layer.
type sysMerge struct {
	layer string
	// ports are the live simulated ports, each with its own overlay.
	ports []string
	// hostEntries are the node's own /sys/devices entries, bound back.
	hostEntries []string
	// rdmaClasses are the RDMA classes stacked over the node's own.
	rdmaClasses []string
	// layerClasses are the RDMA classes the node lacks, bound from the layer
	// over the overlay of /sys/class.
	layerClasses []string
	// hostClasses are the node's own classes, bound back over an overlay of
	// /sys/class as a whole; nil where the node lacks no RDMA class the
	// layer has entries in.
	hostClasses []string
	classNet    bool
}

func planSysMerge(cfg Config) sysMerge {
	layer := syslayer.Dir(cfg.HostOverlayPath)
	plan := sysMerge{layer: layer, ports: livePorts(cfg), hostEntries: nodeDevices(cfg, layer), classNet: servesClassNet(cfg, layer)}
	lacking := false
	var lackingClasses []string
	for _, class := range syslayer.RDMAClasses {
		switch {
		case servesClass(cfg, class):
			plan.rdmaClasses = append(plan.rdmaClasses, class)
		case !layerHasDir(cfg, class), nodeHas(cfg, class):
			// A class the node has, with no simulated entry in it, is the
			// node's own: it is bound back as it is, never covered by the
			// layer's empty copy.
		default:
			// Bound even while a fault leaves it empty, so its entries
			// show once the fault clears.
			lackingClasses = append(lackingClasses, class)
			lacking = lacking || layerHas(cfg, class)
		}
	}
	if lacking {
		plan.hostClasses = nodeClasses(cfg)
		if len(plan.hostClasses) > 0 {
			plan.layerClasses = lackingClasses
		}
	}
	return plan
}

// overlay stacks the layer's rel over the node's at dest/rel, so the node's
// own entries there still show beside the simulated ones.
func (p sysMerge) overlay(dest, rel string) Mount {
	return sysOverlay(filepath.Join(p.layer, rel), filepath.Join(nodeSysfs, rel), filepath.Join(dest, rel))
}

// deviceMounts are the mounts under dest/devices and dest/bus/pci. The node's
// own devices entries are bound back live over the overlay, as an overlay
// keeps what it looked up and their file handles would go stale. That bind
// hides the layer's files of a live port under devices/virtual/net, so each
// port gets an overlay of its own above it.
func (p sysMerge) deviceMounts(dest string) []Mount {
	return append(p.pciMounts(dest), p.overlay(dest, syslayer.PCIDriversRelPath))
}

// pciMounts keeps the PCI lookup links and their targets together. Only the
// network view adds port links and PCI driver bindings.
func (p sysMerge) pciMounts(dest string) []Mount {
	mounts := []Mount{p.overlay(dest, syslayer.DevicesRelPath)}
	for _, name := range p.hostEntries {
		rel := filepath.Join(syslayer.DevicesRelPath, name)
		mounts = append(mounts, sysBind(filepath.Join(nodeSysfs, rel), filepath.Join(dest, rel)))
	}
	for _, port := range p.ports {
		mounts = append(mounts, p.overlay(dest, filepath.Join(syslayer.NetRelPath, port)))
	}
	return append(mounts, p.overlay(dest, syslayer.PCIDevicesRelPath))
}

// classMounts are the mounts under dest/class. An RDMA class the node lacks
// has no directory to mount on, so then /sys/class as a whole is the mount
// point, with the node's own classes bound back so none goes stale behind it.
func (p sysMerge) classMounts(dest string) []Mount {
	var mounts []Mount
	if len(p.hostClasses) > 0 {
		mounts = append(mounts, p.overlay(dest, syslayer.ClassRelPath))
		for _, name := range p.hostClasses {
			rel := filepath.Join(syslayer.ClassRelPath, name)
			// A class with an overlay of its own below gets no bind: the
			// runtime takes one mount per destination.
			if (p.classNet && rel == syslayer.ClassNetRelPath) || slices.Contains(p.rdmaClasses, rel) {
				continue
			}
			mounts = append(mounts, sysBind(filepath.Join(nodeSysfs, rel), filepath.Join(dest, rel)))
		}
		for _, class := range p.layerClasses {
			mounts = append(mounts, sysBind(filepath.Join(p.layer, class), filepath.Join(dest, class)))
		}
	}
	if p.classNet {
		mounts = append(mounts, p.overlay(dest, syslayer.ClassNetRelPath))
	}
	for _, class := range p.rdmaClasses {
		mounts = append(mounts, p.overlay(dest, class))
	}
	return mounts
}

// nodeRDMADevices is the node's directory of RDMA device files. A hostPath
// volume of it, as dranet's chart mounts, reaches the runtime as a bind
// mount with this source.
const nodeRDMADevices = "/dev/infiniband"

// rdmaDeviceFiles returns the binds of the node agent's RDMA device files,
// read-only, over each hostPath /dev/infiniband of a container that gets the
// merged /sys, on a node whose RDMA devices come from its NIC slots. A DRA
// driver such as dranet finds a device's name in the merged /sys, through
// the simulated function's infiniband directory or the RDMA classes, then
// hands the pod rdma_cm and the files whose class entries name that device,
// with the major and minor it stats under /dev/infiniband. With the
// simulated devices and the node's own device files, a node with its own
// RDMA device, such as a cloud VM's mlx5_0 with uverbs0, would hand a pod
// that requested the simulated mlx5_0 the node's real files. The container
// sees the simulated files only, so it never does: their numbers are on a
// major no real RDMA device has (package rdmadev), and a device with no file
// there gets none. The runtime creates the pod's device nodes from those
// numbers, so the node needs no file of its own.
//
// It returns an error, and no bind, when the container would keep any of the
// node's RDMA device files: a hostPath /dev/infiniband shared with the node,
// on a node whose RDMA devices don't come from its NIC slots or without a
// staged directory, or with a device file in the spec the bind can't hold;
// a hostPath of a parent, such as the node's /dev at /dev, that shows the
// node's files at /dev/infiniband with no bind over it; a hostPath of one of
// the node's device files at or under a /dev/infiniband; or, for a privileged
// container, the node's device files in its spec outside any hostPath
// /dev/infiniband. mergeHostSys then serves no merged
// /sys on a node that simulates RDMA devices. A container that has neither
// gets neither error nor bind.
//
// A privileged container also gets each of the node's own device files under
// /dev/infiniband in its spec, which the runtime creates after the mounts. One
// the bind has is left as it is; one it lacks, such as a real umad0 where the
// profile renders no MAD class, can't be made in the read-only bind and would
// fail the container. NRI can't take it out of the spec either: the runtime
// drops a plugin's removal of a device it put there itself (containerd/nri
// v0.12.5). So the plugin asks the node agent for a placeholder under each
// such name (cfg.RDMAPlaceholders): a device file on rdmadev.Placeholder,
// which opens no device and no class entry names, so the runtime finds the
// name taken and the container still sees no device of the node's. It asks
// only once every other check has passed. Where the agent makes none, the
// container keeps the node's /sys and files.
//
// The directory is bound, not copied, so a file the agent makes later shows,
// as long as the directory itself stays; it goes only when the node stops
// simulating RDMA devices or the agent stops, and a container created before
// then keeps the old, empty one until it restarts, as with the ports.
func rdmaDeviceFiles(cfg Config, container Container) ([]Mount, error) {
	dests, err := rdmaDeviceDests(container)
	if err != nil || len(dests) == 0 {
		return nil, err
	}
	dir, err := stagedRDMADeviceDir(cfg)
	if err != nil {
		return nil, err
	}
	return stagedRDMABinds(cfg, dir, dests, container.IncomingDevices)
}

// rdmaDeviceDests returns where the container mounts the node's
// /dev/infiniband, or an error if the container would keep any of the node's
// RDMA device files however the plugin binds those.
func rdmaDeviceDests(container Container) ([]string, error) {
	dests, parent, files, err := rdmaMounts(container.Mounts)
	if err != nil {
		return nil, err
	}
	if parent != "" && !slices.Contains(dests, nodeRDMADevices) {
		return nil, fmt.Errorf("the node's %s shows its RDMA device files at %s", parent, nodeRDMADevices)
	}
	for _, f := range files {
		if under(f.Destination, nodeRDMADevices) || slices.ContainsFunc(dests, func(dest string) bool { return under(f.Destination, dest) }) {
			return nil, fmt.Errorf("the node's %s is bound at %s", f.Source, f.Destination)
		}
	}
	if outside := devicesOutside(container.IncomingDevices, dests); len(outside) > 0 {
		return nil, fmt.Errorf("the spec lists the node's RDMA device files outside a hostPath %s: %s", nodeRDMADevices, strings.Join(outside, ", "))
	}
	return dests, nil
}

// rdmaMounts sorts the container's binds of the node's paths: the dests of
// its /dev/infiniband, a parent shown at /dev/infiniband, and the files
// inside it. A /dev/infiniband shared with the node is an error.
func rdmaMounts(mounts []Mount) (dests []string, parent string, files []Mount, err error) {
	for _, m := range mounts {
		if m.Type != "bind" {
			continue
		}
		source, dest := filepath.Clean(m.Source), filepath.Clean(m.Destination)
		switch {
		case source == nodeRDMADevices:
			if sharedWithNode(m) {
				return nil, "", nil, fmt.Errorf("%s is a mount shared with the node", dest)
			}
			dests = append(dests, dest)
		case under(source, nodeRDMADevices):
			files = append(files, Mount{Source: source, Destination: dest})
		case showsNodeRDMADevices(source, dest):
			parent = source
		}
	}
	return dests, parent, files, nil
}

// stagedRDMABinds binds the staged directory at each dest, once the node
// agent has a placeholder for every device file in the spec it lacks.
func stagedRDMABinds(cfg Config, dir string, dests []string, devices []RuntimeDevice) ([]Mount, error) {
	binds := make([]Mount, 0, len(dests))
	for _, dest := range dests {
		if lacking, why := placeholdersFor(cfg, dir, dest, devices); len(lacking) > 0 {
			paths := make([]string, 0, len(lacking))
			for _, name := range lacking {
				paths = append(paths, filepath.Join(dest, name))
			}
			return nil, fmt.Errorf("the spec lists device files the simulation lacks, which the runtime can't make in the read-only bind: %s: %w", strings.Join(paths, ", "), why)
		}
		binds = append(binds, Mount{
			Source:      dir,
			Destination: dest,
			Type:        "bind",
			Options:     []string{"rbind", "rprivate", "ro", "nosuid", "nodev", "noexec"},
		})
	}
	return binds, nil
}

// showsNodeRDMADevices says whether a bind of the node's source at dest puts
// the node's /dev/infiniband at the container's, as a hostPath of the whole
// /dev mounted at /dev does.
func showsNodeRDMADevices(source, dest string) bool {
	rel, err := filepath.Rel(source, nodeRDMADevices)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../") && filepath.Join(dest, rel) == nodeRDMADevices
}

// under says whether path lies inside dir, not at dir itself.
func under(path, dir string) bool {
	return strings.HasPrefix(path, dir+"/")
}

// devicesOutside returns the devices under the node's /dev/infiniband that
// lie under none of dests: a privileged container gets them as the node's
// own files.
func devicesOutside(devices []RuntimeDevice, dests []string) []string {
	var outside []string
	for _, d := range devices {
		path := filepath.Clean(d.Path)
		if !under(path, nodeRDMADevices) {
			continue
		}
		if !slices.ContainsFunc(dests, func(dest string) bool { return under(path, dest) }) {
			outside = append(outside, path)
		}
	}
	return outside
}

// stagedRDMADeviceDir is the node agent's directory of RDMA device files,
// or why the node has none to serve.
func stagedRDMADeviceDir(cfg Config) (string, error) {
	if source := ibroot.Read(cfg.HostOverlayPath); source != ibroot.NICSlots {
		return "", fmt.Errorf("this node's RDMA devices come from the %s source, not its NIC slots", source)
	}
	dir := filepath.Join(cfg.HostOverlayPath, ibroot.DevRelPath)
	info, err := os.Stat(dir)
	if err != nil {
		return "", fmt.Errorf("this node has no staged RDMA device files: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("this node has no staged RDMA device files: %s is not a directory", dir)
	}
	return dir, nil
}

// simulatesRDMA says whether the layer has a simulated RDMA device in any
// RDMA class: the agent links a class entry only once its device is in the
// layer's devices/, which also lists it under its function's infiniband
// directory.
func simulatesRDMA(cfg Config) bool {
	return slices.ContainsFunc(syslayer.RDMAClasses, func(class string) bool { return layerHas(cfg, class) })
}

// placeholdersFor asks the node agent for a placeholder under each device
// under dest that dir lacks, and returns the ones dir still lacks, below
// dest, with why.
func placeholdersFor(cfg Config, dir, dest string, devices []RuntimeDevice) ([]string, error) {
	lacking := devicesNotIn(dir, dest, devices)
	if len(lacking) == 0 {
		return nil, nil
	}
	if cfg.RDMAPlaceholders == nil {
		return lacking, errors.New("no node agent to ask for placeholders")
	}
	err := cfg.RDMAPlaceholders(lacking)
	if lacking = devicesNotIn(dir, dest, devices); len(lacking) > 0 && err == nil {
		err = errors.New("the node agent made too few placeholders")
	}
	return lacking, err
}

// devicesNotIn returns the devices under dest that dir has no entry for,
// below dest.
func devicesNotIn(dir, dest string, devices []RuntimeDevice) []string {
	var lacking []string
	for _, d := range devices {
		rel, ok := strings.CutPrefix(filepath.Clean(d.Path), dest+"/")
		if !ok {
			continue
		}
		if _, err := os.Lstat(filepath.Join(dir, rel)); err != nil {
			lacking = append(lacking, rel)
		}
	}
	return lacking
}

// HostSysPortsAnnotation records, on a container that got per-port mounts,
// each port's interface index when the container was created: "<port>=<ifindex>,…".
// The interface the container sees is that one; a port re-created since has
// another index, and the container needs a restart to see it.
const HostSysPortsAnnotation = "nvml-mock.nvidia.com/host-sys-ports"

// stampPorts records on the container the interface index of each port it
// gets a mount of.
func stampPorts(cfg Config, ports []string, adjustment *Adjustment) {
	indexes := PortIndexes(cfg.NodeSysfsPath, ports)
	if len(indexes) == 0 {
		return
	}
	if adjustment.Annotations == nil {
		adjustment.Annotations = map[string]string{}
	}
	adjustment.Annotations[HostSysPortsAnnotation] = FormatPorts(indexes)
}

// PortIndexes reads each port's interface index from the node's /sys at
// nodeSysfs, leaving out a port it cannot read.
func PortIndexes(nodeSysfs string, ports []string) map[string]string {
	indexes := map[string]string{}
	for _, port := range ports {
		b, err := os.ReadFile(filepath.Join(nodeSysfs, syslayer.NetRelPath, port, "ifindex"))
		if err == nil {
			indexes[port] = strings.TrimSpace(string(b))
		}
	}
	return indexes
}

// FormatPorts writes port indexes as HostSysPortsAnnotation holds them.
func FormatPorts(indexes map[string]string) string {
	parts := make([]string, 0, len(indexes))
	for port, index := range indexes {
		parts = append(parts, port+"="+index)
	}
	slices.Sort(parts)
	return strings.Join(parts, ",")
}

// ParsePorts reads HostSysPortsAnnotation's value back.
func ParsePorts(value string) map[string]string {
	indexes := map[string]string{}
	for part := range strings.SplitSeq(value, ",") {
		if port, index, ok := strings.Cut(part, "="); ok && port != "" {
			indexes[port] = index
		}
	}
	return indexes
}

// nodeDevices lists the entries of the node's /sys/devices that each merged
// /sys binds back over the devices overlay, as they are: every one the layer
// does not also have, so only the simulated root complexes sit behind the
// overlay. An overlay caches what it looks up, so a host entry left inside it
// can read as a stale file handle once the kernel removes and re-creates it,
// as it does with network links, SR-IOV functions, driver rebinds and CPU
// hotplug. virtual is always bound back, though the layer has it for the
// per-port directories mounted over it. A bind is recursive, so it also
// carries what is mounted under an entry, such as the NUMA tree the node
// agent mounts at system/node. The plugin's own /sys lists the node's
// entries: sysfs namespaces the network class directories under them, not
// the top-level entries. A simulated root complex named like one of the
// node's keeps the node's merged under it. An entry the kernel removes
// between this listing and the runtime's bind fails the container create,
// which the kubelet retries.
func nodeDevices(cfg Config, layer string) []string {
	virtual := filepath.Base(syslayer.VirtualRelPath)
	names := []string{virtual}
	// Where a listing fails, system still comes back where the node has it,
	// so the NUMA tree keeps the bind it had before.
	fallback := func() []string {
		if _, err := os.Stat(filepath.Join(cfg.OwnSysfsPath, syslayer.DevicesRelPath, "system")); err == nil {
			return []string{"system", virtual}
		}
		return names
	}
	entries, err := os.ReadDir(filepath.Join(cfg.OwnSysfsPath, syslayer.DevicesRelPath))
	if err != nil {
		zap.L().Warn("cannot list the node's /sys/devices; binding back only its system and virtual devices", zap.Error(err))
		return fallback()
	}
	simulated := map[string]bool{}
	layered, err := os.ReadDir(filepath.Join(layer, syslayer.DevicesRelPath))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		zap.L().Warn("cannot list the layer's /sys/devices; binding back only the node's system and virtual devices", zap.Error(err))
		return fallback()
	}
	for _, e := range layered {
		simulated[e.Name()] = true
	}
	for _, e := range entries {
		if name := e.Name(); name != virtual && !simulated[name] {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// servesClass says whether to stack the layer's class directory rel over the
// node's: the node has it, by the plugin's own /sys, and the layer has
// entries in it.
func servesClass(cfg Config, rel string) bool {
	return nodeHas(cfg, rel) && layerHas(cfg, rel)
}

// servesClassNet says whether to stack the layer's class/net: the layer has
// a port's link, and no other link on the node holds a port's name. The
// agent links no such port, but the plugin may run while the agent is down.
func servesClassNet(cfg Config, layer string) bool {
	if cfg.NodeSysfsPath == "" || !servesClass(cfg, syslayer.ClassNetRelPath) {
		return false
	}
	entries, err := os.ReadDir(filepath.Join(layer, syslayer.ClassNetRelPath))
	if err != nil {
		return false
	}
	for _, e := range entries {
		iface := filepath.Join(cfg.NodeSysfsPath, syslayer.NetRelPath, e.Name())
		if _, err := os.Lstat(iface); err == nil && syslayer.NotAPort(iface) {
			zap.L().Warn("an interface with a simulated port's name is not Mokka's; not stacking class/net", zap.String("port", e.Name()))
			return false
		}
	}
	return true
}

// nodeHas says whether the node has the class directory rel. The plugin's
// own /sys lists the node's classes, as for nodeClasses.
func nodeHas(cfg Config, rel string) bool {
	_, err := os.Stat(filepath.Join(cfg.OwnSysfsPath, rel))
	return err == nil
}

// layerHasDir says whether the layer has the directory rel, empty or not.
func layerHasDir(cfg Config, rel string) bool {
	info, err := os.Stat(filepath.Join(syslayer.Dir(cfg.HostOverlayPath), rel))
	return err == nil && info.IsDir()
}

// layerHas says whether the layer's class directory rel has entries: the
// agent leaves an empty one where it simulates no device of that class,
// which is no reason to mount anything.
func layerHas(cfg Config, rel string) bool {
	entries, err := os.ReadDir(filepath.Join(syslayer.Dir(cfg.HostOverlayPath), rel))
	return err == nil && len(entries) > 0
}

// nodeClasses lists the node's own classes, which a merged /sys stacked over
// /sys/class as a whole binds back as they are: an overlay caches what it
// looks up, so a node entry the kernel removes and creates again, such as a
// network link, would read as a stale file handle through it. A class with
// an overlay of its own, such as class/net, gets that instead. The plugin's
// own /sys lists the node's classes, as for nodeDevices. It returns nil, and
// the container gets no overlay of /sys/class, if the classes cannot be
// listed: without the binds, every class of the node would be behind the
// overlay.
func nodeClasses(cfg Config) []string {
	entries, err := os.ReadDir(filepath.Join(cfg.OwnSysfsPath, syslayer.ClassRelPath))
	switch {
	case err != nil:
		zap.L().Warn("cannot list the node's /sys/class; selected containers get no RDMA class the node lacks", zap.Error(err))
		return nil
	case len(entries) == 0:
		zap.L().Warn("the node's /sys/class lists no class; selected containers get no RDMA class the node lacks")
		return nil
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	slices.Sort(names)
	return names
}

// layerReady says whether the node agent marked the layer ready in the
// node's current boot.
func layerReady(cfg Config, marker string) error {
	boot, err := syslayer.ReadBootID(cfg.BootIDPath)
	if err != nil {
		return fmt.Errorf("read the node's boot ID: %w", err)
	}
	return syslayer.CheckMarker(marker, boot)
}

// livePorts lists the ports the agent gave a device link whose interface
// still exists on the node and is still the simulated port's. The agent lists a port only while it exists, but
// the agent can stop at any time, and its ports go with it: a port mounted
// over a kernel entry that is gone has no mount point, and the runtime fails
// the container.
func livePorts(cfg Config) []string {
	if cfg.NodeSysfsPath == "" {
		return nil
	}
	entries, err := os.ReadDir(filepath.Join(syslayer.Dir(cfg.HostOverlayPath), syslayer.NetRelPath))
	if err != nil {
		return nil
	}
	var ports []string
	for _, e := range entries {
		port := e.Name()
		if !e.IsDir() || !syslayer.ValidPortName(port) {
			continue
		}
		if _, err := os.Lstat(filepath.Join(syslayer.PortDir(cfg.HostOverlayPath, port), syslayer.DeviceLinkName)); err != nil {
			continue
		}
		iface := filepath.Join(cfg.NodeSysfsPath, syslayer.NetRelPath, port)
		if _, err := os.Stat(iface); err != nil {
			zap.L().Debug("simulated port has no interface on the node; not serving it", zap.String("port", port), zap.Error(err))
			continue
		}
		// While the agent is down, another link can take a port's name; the
		// port's device link must not be added over the kernel's entry for it.
		if !syslayer.IsPort(iface) {
			zap.L().Warn("an interface with a simulated port's name is not Mokka's; not serving the port", zap.String("port", port))
			continue
		}
		ports = append(ports, port)
	}
	return ports
}

// sysOverlay stacks Mokka's layer over the node's sysfs directory. Two lower
// layers and no upper make it read-only.
func sysOverlay(layer, node, destination string) Mount {
	return Mount{
		Source:      "overlay",
		Destination: destination,
		Type:        "overlay",
		Options:     []string{"ro", "nosuid", "nodev", "noexec", "lowerdir=" + layer + ":" + node},
	}
}

func sysBind(source, destination string) Mount {
	return Mount{
		Source:      source,
		Destination: destination,
		Type:        "bind",
		Options:     []string{"rbind", "rprivate", "ro", "nosuid", "nodev", "noexec"},
	}
}

// Hook is an OCI createContainer hook: a node binary the runtime runs in the
// container's mount namespace, after its mounts and before pivot_root.
type Hook struct {
	Path string
	Args []string
	// Timeout is when the runtime kills the hook and fails the container.
	Timeout time.Duration
}

// ParseHostSysPodSelectors reads --host-sys-pod-selectors: a JSON list of
// Kubernetes label selectors, each with matchLabels, matchExpressions or
// both. It fails open: it returns every selector that parses, and an error
// naming each one it ignored. A selector without a matchLabels entry or an
// In or Exists expression is ignored too: made only of NotIn and
// DoesNotExist terms, or empty, it would select nearly every pod with a
// hostPath /sys. A field the selector type doesn't have, such as a
// misspelt matchExpressions, makes its selector invalid rather than
// silently wider. A list that is not JSON gives no selectors.
func ParseHostSysPodSelectors(raw string) ([]labels.Selector, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var specs []json.RawMessage
	if err := json.Unmarshal([]byte(raw), &specs); err != nil {
		return nil, fmt.Errorf("host /sys pod selectors: %w", err)
	}
	selectors := make([]labels.Selector, 0, len(specs))
	var dropped []error
	for i, rawSpec := range specs {
		selector, err := parseHostSysPodSelector(rawSpec)
		if err != nil {
			dropped = append(dropped, fmt.Errorf("host /sys pod selector %d %s: %w", i, rawSpec, err))
			continue
		}
		selectors = append(selectors, selector)
	}
	return selectors, errors.Join(dropped...)
}

func parseHostSysPodSelector(raw json.RawMessage) (labels.Selector, error) {
	var spec metav1.LabelSelector
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&spec); err != nil {
		return nil, err
	}
	if !hasPositiveTerm(spec) {
		return nil, errors.New("it would select nearly every pod; give it a matchLabels entry or an In or Exists expression")
	}
	return metav1.LabelSelectorAsSelector(&spec)
}

// hasPositiveTerm reports whether spec requires a label a pod must carry,
// which bounds what it selects.
func hasPositiveTerm(spec metav1.LabelSelector) bool {
	if len(spec.MatchLabels) > 0 {
		return true
	}
	for _, req := range spec.MatchExpressions {
		if req.Operator == metav1.LabelSelectorOpIn || req.Operator == metav1.LabelSelectorOpExists {
			return true
		}
	}
	return false
}
