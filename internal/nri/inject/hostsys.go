// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package inject

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.uber.org/zap"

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
//	AND its pod carries the host-sys label
//
// GPU-only users opt nothing in, so they see no change. Mokka's own pods read
// the node's real /sys on purpose and are never served.

// hostSysSelected applies that rule. Excluded namespaces never get here.
func hostSysSelected(cfg Config, container Container) bool {
	if !cfg.NodeNetworkSurfaces || len(hostSysMounts(cfg, container)) == 0 {
		return false
	}
	return strings.EqualFold(container.PodLabels[cfg.HostSysLabel], "true")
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
//	<dest>/devices/virtual           the kernel's own, bound back as it is
//	<dest>/devices/virtual/net/<p>   per live port: its device link over the kernel's entry
//	<dest>/bus/pci/devices           Mokka's lookup links over /sys/bus/pci/devices
//
// The kernel's virtual devices are bound back because an overlay caches its
// lookups: a host interface deleted and created again under the same name,
// as CNIs do, would read "stale file handle" through it. Mokka's own ports
// get their small overlay each instead, and a port created after the
// container started has no device link there until it restarts.
//
// The node agent writes the layer's ready marker only once the kernel has
// accepted sysfs as an overlay lower layer. A mount the runtime rejects fails
// the container, so without the marker nothing is mounted.
func mergeHostSys(cfg Config, container Container, adjustment *Adjustment) {
	if _, err := os.Stat(syslayer.ReadyPath(cfg.HostOverlayPath)); err != nil {
		zap.L().Debug("this node serves no merged /sys; the container reads the node's",
			zap.String("namespace", container.Namespace), zap.String("container", container.Name), zap.Error(err))
		return
	}
	layer := syslayer.Dir(cfg.HostOverlayPath)
	ports := livePorts(cfg)
	for _, m := range hostSysMounts(cfg, container) {
		dest := filepath.Clean(m.Destination)
		if sharedWithNode(m) {
			zap.L().Warn("not merging /sys into a mount shared with the node; the container reads the node's own",
				zap.String("namespace", container.Namespace), zap.String("container", container.Name), zap.String("destination", dest))
			continue
		}
		adjustment.Mounts = append(adjustment.Mounts,
			sysOverlay(filepath.Join(layer, syslayer.DevicesRelPath), filepath.Join(nodeSysfs, "devices"), filepath.Join(dest, "devices")),
			sysBind(filepath.Join(nodeSysfs, syslayer.VirtualRelPath), filepath.Join(dest, syslayer.VirtualRelPath)))
		for _, port := range ports {
			rel := filepath.Join(syslayer.NetRelPath, port)
			adjustment.Mounts = append(adjustment.Mounts,
				sysOverlay(filepath.Join(layer, rel), filepath.Join(nodeSysfs, rel), filepath.Join(dest, rel)))
		}
		adjustment.Mounts = append(adjustment.Mounts,
			sysOverlay(filepath.Join(layer, syslayer.PCIDevicesRelPath), filepath.Join(nodeSysfs, "bus/pci/devices"), filepath.Join(dest, "bus/pci/devices")))
	}
	zap.L().Debug("serving the merged /sys to a node daemon",
		zap.String("namespace", container.Namespace), zap.String("container", container.Name), zap.Int("ports", len(ports)))
}

// livePorts lists the ports the agent gave a device link whose interface
// still exists on the node. The agent lists a port only while it exists, but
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
		if _, err := os.Stat(filepath.Join(cfg.NodeSysfsPath, syslayer.NetRelPath, port)); err != nil {
			zap.L().Debug("simulated port has no interface on the node; not serving it", zap.String("port", port), zap.Error(err))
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
