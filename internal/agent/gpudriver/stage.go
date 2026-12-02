// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package gpudriver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"go.uber.org/zap"

	"github.com/NVIDIA/k8s-test-infra/internal/fsutil"

	"sigs.k8s.io/yaml"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/cpulocality"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/host"
	"github.com/NVIDIA/k8s-test-infra/internal/cpulist"
	"github.com/NVIDIA/k8s-test-infra/internal/kmod"
	"github.com/NVIDIA/k8s-test-infra/pkg/gpu/mocknvml/engine"
)

type charDev struct {
	name         string
	major, minor uint32
}

func charDevsForDevices(devices []agent.DeviceSpec) []charDev {
	devs := make([]charDev, 0, len(devices)+3)
	for _, d := range devices {
		devs = append(devs, charDev{fmt.Sprintf("nvidia%d", d.MinorNumber), 195, uint32(d.MinorNumber)})
	}
	devs = append(devs,
		charDev{"nvidiactl", 195, 255},
		charDev{"nvidia-uvm", 510, 0},
		charDev{"nvidia-uvm-tools", 510, 1},
	)

	return devs
}

// stageCharDevs creates the GPU character devices that ioctl-based callers
// (CUDA, nvidia-smi) open to reach the driver. Without them open() fails.
// Major 195 = nvidia (per-GPU + nvidiactl); major 510 = nvidia-uvm.
func stageCharDevs(ctx context.Context, h *host.Host, state *agent.State) error {
	devRoot := h.RootPath("driver/dev")
	if err := os.MkdirAll(devRoot, 0o755); err != nil {
		return err
	}

	devs := charDevsForDevices(state.Devices)

	wanted := make(map[string]bool, len(devs))
	for _, d := range devs {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := fsutil.Mknod(filepath.Join(devRoot, d.name), d.major, d.minor); err != nil {
			return fmt.Errorf("chardev %s: %w", d.name, err)
		}
		wanted[d.name] = true
	}

	return pruneGPUNodes(devRoot, wanted)
}

// gpuNodeName matches only the per-GPU character devices. Scoped this tightly
// because the imex simulator owns other nvidia-prefixed entries in the same
// directory, notably the nvidia-caps-imex-channels/ tree.
var gpuNodeName = regexp.MustCompile(`^nvidia[0-9]+$`)

// pruneGPUNodes removes per-GPU nodes left by a larger previous device set.
// Staging alone is additive, so shrinking the GPU count would otherwise leave
// openable /dev/nvidiaN that NVML no longer reports.
func pruneGPUNodes(devRoot string, wanted map[string]bool) error {
	entries, err := os.ReadDir(devRoot)
	if err != nil {
		return fmt.Errorf("read %s: %w", devRoot, err)
	}

	var errs []error
	for _, e := range entries {
		if wanted[e.Name()] || !gpuNodeName.MatchString(e.Name()) {
			continue
		}

		p := filepath.Join(devRoot, e.Name())
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			errs = append(errs, fmt.Errorf("remove %s: %w", p, err))
		}
	}

	return errors.Join(errs...)
}

// stageNVMLShim installs the mock libnvidia-ml so that nvidia-smi, the device
// plugin, and NVML-using workloads can dlopen it without a real kernel driver.
func stageNVMLShim(ctx context.Context, h *host.Host, state *agent.State) error {
	matches, _ := filepath.Glob("/usr/local/lib/libnvidia-ml.so.*.*.*")
	if len(matches) == 0 {
		return errors.New("libnvidia-ml.so.*.*.* not found in /usr/local/lib")
	}
	lib64 := h.RootPath("driver/usr/lib64")
	if err := os.MkdirAll(lib64, 0o755); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	soVersioned := "libnvidia-ml.so." + state.Software.DriverVersion
	if err := fsutil.Copy(matches[0], filepath.Join(lib64, soVersioned), 0o755); err != nil {
		return err
	}
	if err := fsutil.Symlink(soVersioned, filepath.Join(lib64, "libnvidia-ml.so.1")); err != nil {
		return err
	}
	return fsutil.Symlink("libnvidia-ml.so.1", filepath.Join(lib64, "libnvidia-ml.so"))
}

// stageCUDAShim installs the mock libcuda so that CUDA workloads can link and
// run without a real driver. Absence is non-fatal — not all profiles need it.
func stageCUDAShim(ctx context.Context, h *host.Host, state *agent.State) error {
	matches, _ := filepath.Glob("/usr/local/lib/libcuda.so.*.*.*")

	if len(matches) == 0 {
		zap.L().Debug("no libcuda.so in image; skipping CUDA shim staging")
		return nil
	}

	lib64 := h.RootPath("driver/usr/lib64")
	if err := os.MkdirAll(lib64, 0o755); err != nil {
		return err
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	soVersioned := "libcuda.so." + state.Software.DriverVersion
	if err := fsutil.Copy(matches[0], filepath.Join(lib64, soVersioned), 0o755); err != nil {
		return err
	}

	// The mock exports CUDA Runtime API symbols under libcuda.so; vectorAdd and
	// similar samples link against libcudart.so, so create compatibility links.
	type symlink struct{ name, target string }

	for _, lnk := range []symlink{
		{"libcuda.so.1", soVersioned},
		{"libcuda.so", "libcuda.so.1"},
		{"libcudart.so.12", "libcuda.so.1"},
		{"libcudart.so", "libcudart.so.12"},
	} {
		if err := fsutil.Symlink(lnk.target, filepath.Join(lib64, lnk.name)); err != nil {
			return err
		}
	}

	return nil
}

// stageNvidiaSMI satisfies tooling (GPU Operator validator, health checks) that
// exec nvidia-smi to confirm driver presence. The ELF uses the NVML shim via
// RPATH; the shell fallback covers environments where the ELF is unavailable.
func stageNvidiaSMI(ctx context.Context, h *host.Host, state *agent.State) error {
	return stageNvidiaSMIFrom(ctx, h, state, defaultNvidiaSMIImage)
}

// stageNvidiaSMIFrom stages the nvidia-smi img bundles for the profile's driver
// and points the node agent's own nvidia-smi at it.
func stageNvidiaSMIFrom(ctx context.Context, h *host.Host, state *agent.State, img nvidiaSMIImage) error {
	binDir := h.RootPath("driver/usr/bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	dv := state.Software.DriverVersion
	fallback := fmt.Sprintf("#!/bin/sh\necho \"NVIDIA-SMI %s\"\necho \"Driver Version: %s\"\necho \"CUDA Version: 12.4\"\n", dv, dv)
	if err := fsutil.Write(filepath.Join(binDir, "nvidia-smi.sh"), []byte(fallback), 0o755); err != nil {
		return err
	}
	elfPath := filepath.Join(binDir, nvidiaSMIName)
	src, version, err := img.pick(dv)
	if err != nil {
		// The shipped image always bundles one, so this is a broken image:
		// the stub prints a banner and nothing else nvidia-smi does.
		zap.L().Warn("no nvidia-smi binary in the image; staging the shell stub", zap.Error(err))
		return fsutil.Symlink("nvidia-smi.sh", elfPath)
	}
	if err := fsutil.Copy(src, elfPath, 0o755); err != nil {
		return err
	}
	zap.L().Info("staged nvidia-smi", zap.String("version", version), zap.String("driver", dv))

	// Fail open: consumers already get the staged binary, and the pod keeps
	// the image's own nvidia-smi if its PATH entry cannot be repointed.
	if err := repoint(elfPath, img.podPath); err != nil {
		zap.L().Warn("node agent's own nvidia-smi still runs the image default, not the staged one",
			zap.String("path", img.podPath), zap.Error(err))
	}
	return nil
}

// writeProcFS provides the procfs entries that libnvidia-ml and
// nvidia-container-toolkit read to discover driver version without dlopen.
func writeProcFS(ctx context.Context, h *host.Host, state *agent.State) error {
	procDir := h.RootPath(procDriverRelPath)
	if err := os.MkdirAll(procDir, 0o755); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	version := fmt.Sprintf(
		"NVRM version: NVIDIA UNIX x86_64 Kernel Module  %s  Thu Feb 20 23:41:34 UTC 2026\n"+
			"GCC version:  gcc version 12.2.0 (Debian 12.2.0-14)\n",
		state.Software.DriverVersion,
	)
	if err := fsutil.Write(filepath.Join(procDir, "version"), []byte(version), 0o644); err != nil {
		return err
	}
	// The driver prints its registry table as "<Key>: <value>" on the bare key
	// name, in table order, then each string key with its value quoted.
	// NVreg_ is only the module-parameter spelling (modprobe nvidia NVreg_...).
	const params = "ModifyDeviceFiles: 1\n" +
		"DeviceFileUID: 0\n" +
		"DeviceFileGID: 0\n" +
		"DeviceFileMode: 438\n" +
		"EnableMSI: 1\n" +
		"PreserveVideoMemoryAllocations: 0\n" +
		"EnableResizableBar: 0\n" +
		"RegistryDwords: \"\"\n"
	if err := fsutil.Write(filepath.Join(procDir, "params"), []byte(params), 0o644); err != nil {
		return err
	}
	if err := writeGPUInformation(filepath.Join(procDir, "gpus"), state.Devices); err != nil {
		return err
	}
	// libmockfs serves /proc/driver/nvidia from here, beside /proc/modules; the
	// driver tree keeps the canonical copy for /run/nvidia/driver consumers.
	if err := fsutil.Symlink(filepath.Join("..", "..", procDriverRelPath), h.RootPath(procDriverLinkRelPath)); err != nil {
		return err
	}
	return writeNVSwitchInformation(h, state.Switches)
}

const (
	procDriverRelPath       = "driver/proc/driver/nvidia"
	procDriverLinkRelPath   = "proc/driver/nvidia"
	procNVSwitchRelPath     = "driver/proc/driver/nvidia-nvswitch"
	procNVSwitchLinkRelPath = "proc/driver/nvidia-nvswitch"
)

// writeGPUInformation writes the per-GPU directories the driver keeps under
// /proc/driver/nvidia/gpus, named by lowercase BDF, and prunes those of GPUs
// that are gone. Slurm's gres AutoDetect=nvidia enumerates GPUs from them.
// Only the lines backed by the device spec are written: a consumer that needs
// the IRQ or VBIOS gets nothing rather than a value no profile declares.
func writeGPUInformation(dir string, devices []agent.DeviceSpec) error {
	keep := make(map[string]bool, len(devices))
	for _, d := range devices {
		bdf := strings.ToLower(d.PCIBusID)
		if !agent.ValidBDF(bdf) {
			continue
		}
		keep[bdf] = true

		info := fmt.Sprintf("Model: \t\t %s\n"+
			"GPU UUID: \t %s\n"+
			"Bus Type: \t PCIe\n"+
			"Bus Location: \t %s\n"+
			"Device Minor: \t %d\n"+
			"GPU Excluded:\t No\n",
			d.Name, d.UUID, bdf, d.MinorNumber)
		if err := os.MkdirAll(filepath.Join(dir, bdf), 0o755); err != nil {
			return err
		}
		if err := fsutil.Write(filepath.Join(dir, bdf, "information"), []byte(info), 0o444); err != nil {
			return err
		}
	}

	return fsutil.PruneDir(dir, func(name string) bool { return keep[name] })
}

// writeNVSwitchInformation stages /proc/driver/nvidia-nvswitch/devices/<bdf>/information
// for PCIe-attached switches (DeviceID != 0), and removes the tree when the
// profile has none so NVL/PCIe-only nodes do not advertise switch proc entries.
func writeNVSwitchInformation(h *host.Host, switches []agent.SwitchSpec) error {
	baseDir := h.RootPath(procNVSwitchRelPath)
	linkPath := h.RootPath(procNVSwitchLinkRelPath)
	devicesDir := filepath.Join(baseDir, "devices")

	keep := make(map[string]bool, len(switches))
	for _, sw := range switches {
		bdf := strings.ToLower(sw.PCIBusID)
		if !agent.ValidBDF(bdf) {
			continue
		}
		keep[bdf] = true

		var info string
		if sw.UUID != "" {
			info = fmt.Sprintf("UUID: %s\n", sw.UUID)
		}
		if err := os.MkdirAll(filepath.Join(devicesDir, bdf), 0o755); err != nil {
			return err
		}
		if err := fsutil.Write(filepath.Join(devicesDir, bdf, "information"), []byte(info), 0o444); err != nil {
			return err
		}
	}

	if len(keep) == 0 {
		if err := os.Remove(linkPath); err != nil && !os.IsNotExist(err) {
			return err
		}
		return os.RemoveAll(baseDir)
	}
	if err := fsutil.PruneDir(devicesDir, func(name string) bool { return keep[name] }); err != nil {
		return err
	}
	return fsutil.Symlink(filepath.Join("..", "..", procNVSwitchRelPath), linkPath)
}

const kernelSysModuleDir = "module"

// kernelProcModules is the agent's own /proc/modules, not h.ProcPath("modules"):
// the kernel does not namespace the module list, so the DaemonSet mounts no
// /host/proc. A package var, as pcibus and ib hold theirs, so a test can retarget it.
var kernelProcModules = "/proc/modules"

func writeKernelModules(ctx context.Context, h *host.Host, state *agent.State) error {
	mods := kmod.Modules(state.Software.DriverVersion, state.RDMAFabric())

	// Absent and empty both mean a node that loads no module, and a masked /proc
	// entry reads as empty. A read that fails is fatal: this file is the only
	// source of host presence for both surfaces.
	src, err := os.ReadFile(kernelProcModules)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("read %s: %w", kernelProcModules, err)
	}
	hostMods := kmod.ParseProcModules(string(src))

	if err := ctx.Err(); err != nil {
		return err
	}

	skipped, err := kmod.Render(kmod.Options{
		Modules:     mods,
		SourceRoot:  h.SysPath(kernelSysModuleDir),
		OverlayRoot: h.Root,
		Host:        hostMods,
	})
	if err != nil {
		return err
	}
	if len(skipped) > 0 {
		slog.Debug("kernel module sources unreadable", "count", len(skipped), "paths", skipped)
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	procModules := kmod.ProcModules(hostMods, mods)
	if err := fsutil.Write(h.RootPath(kmod.ProcModulesRelPath), []byte(procModules), 0o644); err != nil {
		return err
	}

	return fsutil.Write(h.RootPath(kmod.LsmodRelPath), []byte(kmod.LsmodScript), 0o755)
}

// machineTypeRel is the machine type served to containers at
// /etc/nvml-mock/machine-type, alongside config.yaml under the same CDI mount.
const machineTypeRel = "driver/config/machine-type"

// writeMachineType serves the string GFD turns into nvidia.com/gpu.machine,
// pointed at by GFD_MACHINE_TYPE_FILE in the chart's GPU Operator values.
//
// GFD defaults to /sys/class/dmi/id/product_name, which cannot carry a mocked
// value under kind: the node image writes "kind" there and re-binds it into
// every container after the container's own mounts are set up, and on hosts
// without DMI (Docker Desktop) the path does not exist at all (#681). A file of
// our own sidesteps both.
//
// The value is the profile's system.product_name, the DMI product name a real
// node reports. A profile without one falls back to the GPU's product name, so
// gpu.machine reads NVIDIA-GB300-NVL rather than the NVIDIA-GB300-NVL72 a real
// tray reports.
func writeMachineType(ctx context.Context, h *host.Host, state *agent.State) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	name := state.NodeShape.ProductName
	if name == "" && len(state.Devices) > 0 {
		name = state.Devices[0].Name
	}
	if name == "" {
		return nil
	}
	return fsutil.Write(h.RootPath(machineTypeRel), []byte(name+"\n"), 0o644)
}

// writeEngineConfig writes the GPU profile so the mock NVML shim knows how many
// GPUs to expose and their properties at dlopen time.
// Written to two locations: h.Root/config/ (device-plugin) and
// h.Root/driver/config/ (auto-discovered by the .so via /proc/self/maps).
func writeEngineConfig(ctx context.Context, h *host.Host, state *agent.State) error {
	if state.NVML == nil {
		return errors.New("state has no NVML configuration")
	}

	doc, migTable := engineConfigDocument(h, state)
	configBytes, err := yaml.Marshal(&doc)
	if err != nil {
		return fmt.Errorf("marshal engine config: %w", err)
	}
	for _, p := range []string{
		h.RootPath("config/config.yaml"),
		h.RootPath("driver/config/config.yaml"),
	} {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := fsutil.Write(p, configBytes, 0o644); err != nil {
			return err
		}
		if err := writeMIGProfiles(p, migTable); err != nil {
			return err
		}
	}
	return nil
}

func engineConfigDocument(h *host.Host, state *agent.State) (engine.ConfigDocument, []byte) {
	// Render host affinity using the same calculation as the PCI simulator.
	// Clone only the blocks that are changed so the baseline stays immutable.
	cfg := *state.NVML
	if cfg.PCIeTopology != nil {
		topology := *cfg.PCIeTopology
		topology.RootComplexes = slices.Clone(topology.RootComplexes)
		limitCPUAffinity(&topology, cpulocality.Online(h), state.NodeShape.NUMA)
		cfg.PCIeTopology = &topology
	}
	migTable := state.MIGProfilesRaw
	if state.IgnoreProfileOverlays {
		migTable = nil
	}
	// File mode keeps the resolved table in State, but stages it separately.
	// The file-mode NVML loader rejects both an inline and a sibling table.
	if len(migTable) > 0 && cfg.DeviceDefaults.MIG != nil {
		mig := *cfg.DeviceDefaults.MIG
		mig.SupportedProfiles = nil
		cfg.DeviceDefaults.MIG = &mig
	}
	return engine.ConfigDocument{YAMLConfig: &cfg, IgnoreProfileOverlays: state.IgnoreProfileOverlays}, migTable
}

// limitCPUAffinity pins each root complex's CPU affinity to the set the PCI
// stager serves as local_cpulist, so NVML and the driver files agree on which
// CPUs are local to a GPU. Roots with no CPUs on this host are left for the
// engine to synthesize, as they would be with no host limit at all.
func limitCPUAffinity(topo *engine.PCIeTopologyConfig, online []int, layout *agent.NUMATopology) {
	if topo == nil || (online == nil && layout == nil) {
		return
	}
	for i, rc := range topo.RootComplexes {
		cpus := cpulocality.Local(agent.RootComplex{
			ID:          rc.ID,
			NUMANode:    rc.NUMANode,
			CPUAffinity: rc.CPUAffinity,
		}, topo.CoresPerNUMA, online, layout)
		if len(cpus) > 0 {
			topo.RootComplexes[i].CPUAffinity = cpulist.Format(cpus)
		}
	}
}

// writeMIGProfiles stages the board's partition table beside a config just
// written, or withdraws a previously staged one where the board has none.
//
// The table is a document of its own, and a consumer process — the device
// plugin above all — is handed the config with no environment that could name
// the table anywhere else, so the sibling beside the config is the only way it
// resolves. Withdrawal is the same fact in reverse: a node reconfigured onto a
// board without partitions must not keep the previous board's table, which the
// sibling rule would otherwise still resolve.
func writeMIGProfiles(configPath string, table []byte) error {
	path := engine.MIGProfilesSiblingPath(configPath)

	if len(table) == 0 {
		return fsutil.Remove(path)
	}
	return fsutil.Write(path, table, 0o644)
}
