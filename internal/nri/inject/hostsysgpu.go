// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package inject

import (
	"os"
	"path/filepath"
	"strings"

	"go.uber.org/zap"

	"github.com/NVIDIA/k8s-test-infra/internal/syslayer"
)

// A container that gets the merged /sys and names GPUs in
// NVIDIA_VISIBLE_DEVICES meets the NVIDIA runtime after this plugin (#1634).
// In CDI mode the runtime resolves those names against Mokka's nvidia.com/gpu
// spec, which mounts the rendered PCI tree at /sys/devices, /sys/bus/pci/devices
// and /sys/bus/pci/drivers so an ordinary GPU container finds its GPUs there.
// A CDI mount replaces any spec mount at the same path, so the runtime drops
// the merged /sys overlays at those paths for the read-only rendered tree, and
// runc then fails to create the mount point of the first node entry bound back
// under it: "mkdirat .../rootfs/sys/devices/breakpoint: read-only file system".
//
// The merged /sys already holds the simulated PCI tree, so the plugin points the
// runtime at a spec that differs only in serving no /sys: it rewrites each name
// of the toolkit's kind to the same name of syslayer.GPUCDIKind. The runtime still
// delivers the GPUs, the mock driver and its hooks, as on any GPU container,
// without the rendered PCI tree; /sys/module still comes from the spec. Where the node agent has not
// written that spec, the container keeps the node's /sys and starts: the merge
// is left out, and the plugin logs why.

const (
	// visibleDevicesEnv names the GPUs the NVIDIA runtime injects.
	visibleDevicesEnv = "NVIDIA_VISIBLE_DEVICES"
	// toolkitCDIKind is the kind the NVIDIA runtime qualifies a bare name with.
	// It must match default-kind in internal/cri/nvidia-container-runtime.toml.
	toolkitCDIKind = "nvidia.com/gpu"
)

// runtimeGPUs returns the container's NVIDIA_VISIBLE_DEVICES when it asks
// the NVIDIA runtime for GPUs: set, and not void or none, which inject none.
// The last value wins, as in the runtime spec.
func runtimeGPUs(container Container) (string, bool) {
	value, found := "", false
	for _, item := range container.Env {
		if key, v, ok := strings.Cut(item, "="); ok && key == visibleDevicesEnv {
			value, found = v, true
		}
	}
	switch strings.TrimSpace(value) {
	case "", "void", "none":
		return "", false
	}
	return value, found
}

// gpuSpecSysPaths are where the toolkit's GPU spec mounts the rendered PCI
// tree in a container (pciSysfsMounts in internal/agent/cri).
var gpuSpecSysPaths = []string{"/sys/devices", "/sys/bus/pci/devices", "/sys/bus/pci/drivers"}

// overlapsGPUSpecSys reports whether a merged /sys destination is one of
// gpuSpecSysPaths, or contains or sits under one. Only there would the
// runtime's mounts replace the merge: a container that reads the merged /sys
// at /host/sys keeps the rendered tree at its own /sys, as on main.
func overlapsGPUSpecSys(dests []string) bool {
	for _, dest := range dests {
		for _, p := range gpuSpecSysPaths {
			if dest == p || strings.HasPrefix(p, dest+"/") || strings.HasPrefix(dest, p+"/") {
				return true
			}
		}
	}
	return false
}

// hostSysCDISpecPath is where the node agent writes the syslayer.GPUCDIKind spec:
// the directory of the NRI spec.
func hostSysCDISpecPath(cfg Config) string {
	return filepath.Join(filepath.Dir(cfg.CDISpecHostPath), syslayer.GPUCDISpecFile)
}

// retargetRuntimeGPUs keeps the NVIDIA runtime from replacing the merged /sys
// with the rendered PCI tree: it returns the NVIDIA_VISIBLE_DEVICES edit that
// names the same GPUs from syslayer.GPUCDIKind, or false, after logging why, when
// the container must keep the node's /sys instead. A container that asks the
// runtime for no GPU needs no edit.
func retargetRuntimeGPUs(cfg Config, container Container) (edit string, ok bool) {
	value, asks := runtimeGPUs(container)
	if !asks {
		return "", true
	}
	if _, err := os.Stat(hostSysCDISpecPath(cfg)); err != nil {
		zap.L().Warn("the container asks the NVIDIA runtime for GPUs, whose spec would replace the merged /sys, and this node has no spec without it; the container reads the node's /sys",
			zap.String("namespace", container.Namespace), zap.String("container", container.Name),
			zap.String(visibleDevicesEnv, value), zap.Error(err))
		return "", false
	}
	return visibleDevicesEnv + "=" + retargetNames(value), true
}

// retargetNames rewrites each bare name and each name of the toolkit's kind
// to syslayer.GPUCDIKind, and leaves a name of any other kind as it is.
func retargetNames(value string) string {
	names := strings.Split(value, ",")
	for i, name := range names {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		kind, device, qualified := strings.Cut(name, "=")
		switch {
		case !qualified:
			names[i] = syslayer.GPUCDIKind + "=" + name
		case kind == toolkitCDIKind:
			names[i] = syslayer.GPUCDIKind + "=" + device
		default:
			names[i] = name
		}
	}
	return strings.Join(names, ",")
}
