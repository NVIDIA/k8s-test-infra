// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package ib

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"go.uber.org/zap"

	"github.com/NVIDIA/k8s-test-infra/internal/fsutil"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/host"
	ibconfig "github.com/NVIDIA/k8s-test-infra/internal/ib/config"
	"github.com/NVIDIA/k8s-test-infra/internal/ib/sysfs"
)

// Source paths inside the container image. Package vars so tests can exercise
// both the present and absent branches without depending on the host. All but
// verbsConfDir are read under the host's payload root.
var (
	// Built by bundle-ib-tools.sh, whose RPATHs make the tree relocatable.
	toolBundleRoot = "/usr/local/nvml-mock-ib"
	shimGlob       = "/usr/local/lib/libibmock*.so*"
	verbsConfDir   = "/etc/libibverbs.d"
	checkFabric    = "/usr/local/bin/check-fabric"
)

// fallbackTools are looked up on PATH when the image did not pre-stage them.
// In practice this is ibstatus, a /bin/sh script with no RPATH to give it.
var fallbackTools = []string{
	"ibnetdiscover", "ibstat", "iblinkinfo", "ibstatus", "sminfo", "ibping", "ibv_devinfo",
}

// ibRoot returns the rendered sysfs tree. It is the same directory the chart
// exposes as MOCK_IB_ROOT: the DaemonSet mounts one hostPath at both
// /host/var/lib/nvml-mock and /var/lib/nvml-mock.
func ibRoot(h *host.Host) string { return h.RootPath("ib") }

// stageSysfs renders the fake IB sysfs tree real tools read through
// libibmocksys.so's path redirection. A tier that simulates nothing renders an
// empty tree, which is what retracts HCAs an earlier shape left behind.
func stageSysfs(h *host.Host, state *agent.State, simulating bool) error {
	ib := buildIB(state.NodeShape.Network)
	ib.Enabled = ib.Enabled && simulating
	gpus, occupied := hostPCI(state)

	return sysfs.Render(sysfs.Options{
		IB:       ib,
		NodeName: state.Node.NodeName,
		RootDir:  ibRoot(h),
		GPUs:     gpus,
		Occupied: occupied,
	})
}

// hostPCI returns the GPUs to place HCAs beside, in index order with the NUMA
// node of their root complex, and the address of every function already on the
// bus. Both come from the reconciled PCI topology, so an HCA reports the NUMA
// node the PCI tree gives its GPU. A GPU absent from that topology has no
// usable address and pairs with no HCA.
func hostPCI(state *agent.State) ([]sysfs.PCIFunction, []string) {
	numa := map[string]int{}
	var occupied []string
	for _, rc := range state.PCITopology() {
		for _, bdf := range rc.DeviceBDFs {
			numa[bdf] = rc.NUMANode
			occupied = append(occupied, bdf)
		}
	}

	gpus := make([]sysfs.PCIFunction, 0, len(state.Devices))
	for _, d := range state.Devices {
		bdf := strings.ToLower(d.PCIBusID)
		if n, ok := numa[bdf]; ok {
			gpus = append(gpus, sysfs.PCIFunction{Address: bdf, NUMANode: n})
		}
	}
	return gpus, occupied
}

// buildIB maps the compiled NetworkShape back onto the renderer's schema.
// HCACount is already resolved, so it goes in as an explicit override and
// Options.GPUCount is left unused.
func buildIB(n agent.NetworkShape) ibconfig.Infiniband {
	return ibconfig.Infiniband{
		Enabled:          n.IBEnabled,
		HCAType:          n.HCAType,
		FWVersion:        n.FWVersion,
		HWRev:            n.HWRev,
		BoardID:          n.BoardID,
		NodeDescTemplate: n.NodeDescTemplate,
		LinkLayer:        n.LinkLayer,
		RateGbps:         n.RateGbps,
		PortState:        n.PortState,
		PhysState:        n.PhysState,
		HCACountOverride: n.HCACount,
		GUIDPrefix:       n.GUIDPrefix,
	}
}

// stageIBTools copies the patched IB tools and their libraries into the overlay the NRI
// plugin mounts into workloads. The libraries must travel with them: no common
// base image ships the IB stack. See NVIDIA/k8s-test-infra#438.
func stageIBTools(h *host.Host) error {
	binDir := h.RootPath("driver/usr/bin")
	libDir := h.RootPath("driver/usr/lib64")
	bundle := h.PayloadPath(toolBundleRoot)

	staged, err := copyTree(filepath.Join(bundle, "bin"), binDir)
	if err != nil {
		return err
	}
	if _, err := copyTree(filepath.Join(bundle, "lib64"), libDir); err != nil {
		return err
	}

	// Never overwrite a pre-staged tool: the PATH copy has no RPATH.
	for _, tool := range fallbackTools {
		if staged[tool] {
			continue
		}
		src, err := exec.LookPath(tool)
		if err != nil {
			zap.L().Warn("ib fallback tool not found on PATH; workloads calling it will fail",
				zap.String("tool", tool))
			continue
		}
		if err := fsutil.Copy(src, filepath.Join(binDir, tool), 0o755); err != nil {
			return fmt.Errorf("stage %s: %w", tool, err)
		}
	}
	return nil
}

// stageIBShims installs the LD_PRELOAD shims that forward UMAD and verbs traffic
// to the mock-ib daemon and redirect sysfs reads into ibRoot.
func stageIBShims(h *host.Host) error {
	return copyGlob(h.PayloadPath(shimGlob), h.RootPath("driver/usr/local/lib"))
}

// stageVerbsConfig carries the ibverbs provider set alongside the tools it
// belongs to. It redirects nothing — libibverbs reads /etc/libibverbs.d from a
// compile-time path and the mock answers verbs through the shim — but consumers
// that mount the overlay as a root expect to find it.
func stageVerbsConfig(h *host.Host) error {
	_, err := copyTree(verbsConfDir, h.RootPath("driver/etc/libibverbs.d"))
	return err
}

// stageCheckFabric stages the fabric consumer so NRI-injected pods can verify
// their per-node ComputeDomain identity via nvmlDeviceGetGpuFabricInfo.
//
// TODO: check-fabric is an NVML fabric consumer rather than an IB tool, so it
// belongs in gpudriver or nvlink rather than here.
func stageCheckFabric(h *host.Host) error {
	src := h.PayloadPath(checkFabric)
	if _, err := os.Stat(src); err != nil {
		return nil
	}

	return fsutil.Copy(src, h.RootPath("driver/usr/bin/check-fabric"), 0o755)
}

// copyTree copies srcDir's regular files into dstDir, returning the base names
// it wrote. A missing srcDir is not an error: not every image pre-stages one.
func copyTree(srcDir, dstDir string) (map[string]bool, error) {
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read %s: %w", srcDir, err)
	}
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		return nil, err
	}

	written := make(map[string]bool, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if err := fsutil.Copy(filepath.Join(srcDir, name), filepath.Join(dstDir, name), 0o755); err != nil {
			return nil, fmt.Errorf("stage %s: %w", name, err)
		}
		written[name] = true
	}
	return written, nil
}

// copyGlob copies every match of pattern into dstDir. No matches is not an
// error: the shims are absent from images built without them.
func copyGlob(pattern, dstDir string) error {
	matches, _ := filepath.Glob(pattern)
	if len(matches) == 0 {
		return nil
	}
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		return err
	}
	for _, src := range matches {
		dst := filepath.Join(dstDir, filepath.Base(src))
		if err := fsutil.Copy(src, dst, 0o755); err != nil {
			return fmt.Errorf("stage %s: %w", filepath.Base(src), err)
		}
	}
	return nil
}
