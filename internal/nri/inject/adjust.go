// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Package inject decides what the nvml-mock overlay adds to a container. It is
// the runtime-neutral half of the NRI plugin: no containerd types cross this
// boundary, so the decision is exercisable as a plain table test.
//
// Every step fails open. A missing surface degrades injection instead of
// failing container creation; that holds for a specialized workload too. The
// runtime-facing plugin separately gates adjustments while the node agent is
// staging or unavailable.
package inject

import (
	"path/filepath"

	"go.uber.org/zap"

	"github.com/NVIDIA/k8s-test-infra/internal/pcisysfs"
)

// Adjust returns what to add to a container, or ok=false when the container
// should be left exactly as authored. It routes a container a specialized
// workload recognizes to that workload, and every other one to the generic
// overlay.
//
// The steps run in a fixed order, each contributing to the same adjustment.
// None of them can fail, which is why there is no error to return.
func Adjust(cfg Config, container Container) (Adjustment, bool) {
	cfg = withDefaults(cfg)
	sel, reason, skipped := decide(cfg, container)
	if skipped {
		zap.L().Debug("skipping container injection", zap.String("namespace", container.Namespace), zap.String("reason", reason))
		return Adjustment{}, false
	}
	if sel.workload != nil {
		return sel.workload.adjust(cfg, container)
	}
	if sel.allocated && container.annotated(cfg.DeviceAnnotation, "true") {
		zap.L().Debug("GPU allocation takes precedence over the devices annotation",
			zap.String("namespace", container.Namespace))
	}

	adjustment := build(cfg, container, sel)
	if sel == (selection{pciDiscovery: true}) && len(adjustment.Mounts) == 0 {
		return Adjustment{}, false
	}
	zap.L().Debug("injecting container",
		zap.String("namespace", container.Namespace),
		zap.Int("mounts", len(adjustment.Mounts)),
		zap.Int("devices", len(adjustment.Devices)),
		zap.Int("hooks", len(adjustment.Hooks)))

	return adjustment, true
}

// build puts every selected surface into one adjustment, because NRI takes a
// single adjustment from the plugin per container: a container selected for
// GPUs and as a node daemon gets both in it.
func build(cfg Config, container Container, sel selection) Adjustment {
	// IMEX channels are plain device nodes. Mounting the overlay for them alone
	// would let mock NVML enumerate every GPU on the node.
	var adjustment Adjustment
	if sel.gpu() || sel.infiniband {
		mountOverlay(cfg, &adjustment)
		mountHostSys(cfg, &adjustment)
		setEnvironment(cfg, container, sel, &adjustment)
	}
	if sel.management {
		attachGPUs(cfg, &adjustment)
	}
	if sel.infiniband {
		warnUnlessHCAsStaged(cfg)
	}
	if sel.imex {
		attachIMEXChannels(cfg, &adjustment)
	}
	if sel.hostSys {
		mergeHostSys(cfg, container, &adjustment)
		attachProcfsHook(cfg, container, &adjustment)
	} else if sel.pciDiscovery {
		adjustment.Mounts = append(adjustment.Mounts, pciDiscoveryMounts(cfg)...)
	}
	return adjustment
}

// Skip reports whether Adjust would leave the container exactly as authored,
// and why. It reads only the container, so the plugin can ask before it
// consults the node agent.
func Skip(cfg Config, container Container) (reason string, skipped bool) {
	_, reason, skipped = decide(withDefaults(cfg), container)
	return reason, skipped
}

// Gated reports whether adjusting the container waits for the node agent's
// staging gate. Two kinds of container do not:
//
//   - The ComputeDomain daemon. NRI sees a container only when it is created,
//     and a daemon started behind a closed gate would have the shim but not
//     nvidia-imex.real. The DRA daemon then restarts the shim inside its
//     container, so NRI would not see it again until the driver's startup
//     probe gives up, about 20 minutes later.
//   - A container selected only for the host /sys view. The agent publishes
//     what that view needs without the gate and withdraws it only after the
//     plugin stops, so a node daemon created while the agent restages its
//     GPUs is still served; its procfs hook waits for the GPUs itself, under
//     its own deadline.
func Gated(cfg Config, container Container) bool {
	sel, _, skipped := decide(withDefaults(cfg), container)
	switch {
	case skipped:
		return true
	case sel.workload != nil:
		return !sel.workload.ungated
	default:
		return sel.gpu() || sel.infiniband || sel.imex || sel.pciDiscovery
	}
}

// selection records which surfaces a container asked for. It is derived from
// the container alone, never from the node's staged tree. GPU, InfiniBand and
// IMEX are chosen independently; none of them implies another.
type selection struct {
	// allocated: the container holds a device-plugin or DRA GPU allocation,
	// which it keeps exactly.
	allocated bool
	// management: the devices annotation without an allocation, which
	// delivers every staged GPU.
	management bool
	// infiniband: the InfiniBand annotation only. A privileged container
	// inherits every /dev/infiniband node under a wildcard rule without asking
	// for RDMA, so device paths are not evidence of a request.
	infiniband bool
	imex       bool
	// hostSys: a node daemon that reads the node through a hostPath /sys and
	// opted in to the simulated node there. See hostSysSelected.
	hostSys      bool
	pciDiscovery bool
	// workload is set for a container a specialized workload recognizes. Such
	// a container is routed before the opt-in checks: the DRA ComputeDomain
	// daemon carries no allocation or annotation at CreateContainer.
	workload *specializedWorkload
}

// decide is the single source of truth shared by Adjust and Skip.
//
// The mount check is what makes re-adjustment safe: a container that already
// carries the overlay at its destination has been through here before, and
// injecting a second time would stack duplicate LD_PRELOAD entries.
func decide(cfg Config, container Container) (sel selection, reason string, skipped bool) {
	if reason, skipped := skip(cfg, container); skipped {
		return selection{}, reason, true
	}
	for i := range specializedWorkloads {
		if specializedWorkloads[i].matches(container) {
			return selection{workload: &specializedWorkloads[i]}, "", false
		}
	}
	allocated := hasGPUAllocation(container)
	sel = selection{
		allocated:  allocated,
		management: container.annotated(cfg.DeviceAnnotation, "true") && !allocated,
		infiniband: container.annotated(cfg.InfiniBandAnnotation, "true"),
		imex:       container.annotated(cfg.ImexChannelAnnotation, "true"),
		hostSys:    hostSysSelected(cfg, container),
	}
	sel.pciDiscovery = !sel.hostSys && pciDiscoverySelected(cfg, container)
	if sel == (selection{}) {
		return sel, "no GPU allocation and no opt-in", true
	}
	if hasOverlay(cfg, container) {
		return sel, "overlay already mounted", true
	}
	return sel, "", false
}

func (s selection) gpu() bool { return s.allocated || s.management }

// skip applies the explicit exclusions: the opt-out annotation and excluded
// namespaces.
func skip(cfg Config, container Container) (reason string, ok bool) {
	if container.annotated(cfg.OptOutAnnotation, "false") {
		return "opt-out annotation", true
	}
	for _, namespace := range cfg.ExcludedNamespaces {
		if container.Namespace == namespace {
			return "excluded namespace", true
		}
	}
	return "", false
}

func hasOverlay(cfg Config, container Container) bool {
	for _, mount := range container.Mounts {
		if mount.Destination == cfg.ContainerOverlayPath {
			return true
		}
	}
	return false
}

// mountOverlay binds the staged mock driver tree into the container, read-only
// except for the config directory.
//
// GPU and InfiniBand selections share this tree: the IB tools and shims are
// staged beside the mock driver. The environment decides which of the two is
// active.
//
// The config directory is writable because the container writes back through
// it: the mock serves `nvidia-smi --gpu-reset` by clearing the device's bucket
// from overrides.yaml, under the same flock every other writer takes. With the
// whole overlay read-only that write failed with EROFS, so a reset reported
// "GPU Reset couldn't run" on exactly the GPUs that had state to clear, while
// healthy ones reported success by skipping the write. Layering a narrower
// writable bind over the read-only tree keeps the mock library and nvidia-smi
// below it immutable; the order matters, since the overlay would cover this
// mount if it came second.
//
// Both binds are rprivate, the propagation a hostPath volume without
// mountPropagation gets. A container with a Bidirectional volume has an rshared
// root, and while these binds named no propagation the overlay joined the peer
// group of the node mount it came from. The config bind layered on it was then
// copied onto the node, where the copies outlived the pod and doubled with each
// such container. rslave would stop that too, but the runtime accepts it only
// when the node mount holding the overlay is shared or slave, and fails
// container creation otherwise.
func mountOverlay(cfg Config, adjustment *Adjustment) {
	adjustment.Mounts = append(adjustment.Mounts,
		Mount{
			Source:      cfg.HostOverlayPath,
			Destination: cfg.ContainerOverlayPath,
			Type:        "bind",
			Options:     []string{"rbind", "rprivate", "ro", "nosuid", "nodev"},
		},
		Mount{
			Source:      filepath.Join(cfg.HostOverlayPath, configRelPath),
			Destination: filepath.Join(cfg.ContainerOverlayPath, configRelPath),
			Type:        "bind",
			Options:     []string{"rbind", "rprivate", "rw", "nosuid", "nodev"},
		},
	)
}

// mountHostSys binds the node's own /sys/devices, read-only, where the
// staged tree's links to the node's root complexes point
// (pcisysfs.HostLink). libmockfs serves the tree at /sys, so a host function
// read through it resolves its root complex there. Only when the tree links
// one, such as a host NIC in a NIC slot. Recursive, so a device the node's
// /sys shows through a mount of its own, as a test's fake NIC is, comes too.
func mountHostSys(cfg Config, adjustment *Adjustment) {
	if len(pcisysfs.LinkedRoots(cfg.HostOverlayPath)) == 0 {
		return
	}
	adjustment.Mounts = append(adjustment.Mounts, Mount{
		Source:      filepath.Join(nodeSysfs, "devices"),
		Destination: filepath.Join(pcisysfs.HostSysMountPath, "devices"),
		Type:        "bind",
		Options:     []string{"rbind", "rprivate", "ro", "nosuid", "nodev"},
	})
}
