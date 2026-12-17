// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package inject

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/internal/syslayer"
)

const hostFunctionDir = "devices/pci0000:00/0000:00:1c.0/0000:05:00.0"

// stageNUMA writes what the node agent stages for bdf: its NUMA node and
// its directory below /sys. It returns the numa_node file.
func stageNUMA(t *testing.T, cfg Config, bdf, node, dir string) string {
	t.Helper()
	base := filepath.Join(syslayer.NUMAOverridesDir(cfg.HostOverlayPath), bdf)
	require.NoError(t, os.MkdirAll(base, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(base, syslayer.NUMANodeName), []byte(node+"\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(base, syslayer.NUMAOverrideDirName), []byte(dir+"\n"), 0o644))
	return filepath.Join(base, syslayer.NUMANodeName)
}

// ownNUMANode writes numa_node at dir below the plugin's own /sys.
func ownNUMANode(t *testing.T, cfg Config, dir string) {
	t.Helper()
	writeNUMANode(t, cfg.OwnSysfsPath, dir)
}

// nodeNUMANode writes numa_node at dir below the node's /sys as the plugin
// sees it.
func nodeNUMANode(t *testing.T, cfg Config, dir string) {
	t.Helper()
	writeNUMANode(t, cfg.NodeSysfsPath, dir)
}

func writeNUMANode(t *testing.T, sysfs, dir string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Join(sysfs, dir), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(sysfs, dir, syslayer.NUMANodeName), []byte("-1\n"), 0o644))
}

// Each staged function gets a read-only bind at the directory the agent
// recorded. A record that leaves /sys/devices, or misses a file (as one the
// agent retired keeps its numa_node but not its directory, and one whose
// value failed to write has neither), gets none, and
// so does a function the /sys the container reads lacks: the node's, for a
// merged /sys, such as a NIC removed since the agent staged (0000:0b:00.0),
// or the plugin's own, on the PCI discovery view.
func TestNUMAOverrideMounts(t *testing.T) {
	t.Parallel()
	cfg := Config{HostOverlayPath: t.TempDir(), OwnSysfsPath: t.TempDir(), NodeSysfsPath: t.TempDir()}
	host := stageNUMA(t, cfg, "0000:05:00.0", "0", hostFunctionDir)
	stageNUMA(t, cfg, "0000:06:00.0", "1", "devices/pci0000:00/0000:00:1c.1/0000:06:00.0")
	stageNUMA(t, cfg, "0000:07:00.0", "1", "devices/../../etc")
	stageNUMA(t, cfg, "0000:08:00.0", "1", "class/net/eth0")
	require.NoError(t, os.MkdirAll(filepath.Join(syslayer.NUMAOverridesDir(cfg.HostOverlayPath), "0000:09:00.0"), 0o755))
	retired := stageNUMA(t, cfg, "0000:0a:00.0", "1", "devices/pci0000:00/0000:00:1c.3/0000:0a:00.0")
	require.NoError(t, os.Remove(filepath.Join(filepath.Dir(retired), syslayer.NUMAOverrideDirName)))
	stageNUMA(t, cfg, "0000:0b:00.0", "1", "devices/pci0000:00/0000:00:1c.4/0000:0b:00.0")
	// A record whose value the agent didn't write.
	noValue := stageNUMA(t, cfg, "0000:0c:00.0", "1", "devices/pci0000:00/0000:00:1c.5/0000:0c:00.0")
	require.NoError(t, os.Remove(noValue))
	ownNUMANode(t, cfg, hostFunctionDir)
	for _, dir := range []string{hostFunctionDir, "devices/pci0000:00/0000:00:1c.1/0000:06:00.0", "devices/pci0000:00/0000:00:1c.3/0000:0a:00.0", "devices/pci0000:00/0000:00:1c.5/0000:0c:00.0"} {
		nodeNUMANode(t, cfg, dir)
	}

	bind := func(source, dest string) Mount {
		return Mount{Source: source, Destination: dest, Type: "bind",
			Options: []string{"bind", "rprivate", "ro", "nosuid", "nodev", "noexec"}}
	}
	require.Equal(t, []Mount{
		bind(host, "/host/sys/"+hostFunctionDir+"/numa_node"),
		bind(filepath.Join(syslayer.NUMAOverridesDir(cfg.HostOverlayPath), "0000:06:00.0", "numa_node"),
			"/host/sys/devices/pci0000:00/0000:00:1c.1/0000:06:00.0/numa_node"),
	}, numaOverrideMounts(cfg, "/host/sys", false), "the merged /sys takes the agent's record")
	require.Equal(t, []Mount{bind(host, "/sys/"+hostFunctionDir+"/numa_node")}, numaOverrideMounts(cfg, "/sys", true),
		"a container's own /sys also needs the function in the plugin's")

	cfg.NodeSysfsPath = ""
	require.Empty(t, numaOverrideMounts(cfg, "/host/sys", false), "without the node's /sys there is nothing to check against")
	require.Empty(t, numaOverrideMounts(Config{HostOverlayPath: t.TempDir(), OwnSysfsPath: cfg.OwnSysfsPath}, "/sys", true),
		"a node that binds no host NIC stages nothing and gets no bind")
}

// In a merged /sys, the bind over a host NIC's numa_node comes after the
// bind of the node's root complex it sits in, which would otherwise cover
// it.
func TestMergedSysShowsTheSlotsNUMANode(t *testing.T) {
	t.Parallel()
	cfg := mergedSysConfig(t)
	ownNUMANode(t, cfg, hostFunctionDir)
	nodeNUMANode(t, cfg, hostFunctionDir)
	source := stageNUMA(t, cfg, "0000:05:00.0", "0", hostFunctionDir)
	container := Container{Namespace: "dranet", Mounts: []Mount{hostSys},
		PodLabels: map[string]string{"nvml-mock.nvidia.com/host-sys": "true"}}

	adjustment, ok := Adjust(cfg, container)
	require.True(t, ok)
	dests := make([]string, 0, len(adjustment.Mounts))
	for _, m := range adjustment.Mounts {
		dests = append(dests, m.Destination)
	}
	root := slices.Index(dests, "/host/sys/devices/pci0000:00")
	numa := slices.Index(dests, "/host/sys/"+hostFunctionDir+"/numa_node")
	require.GreaterOrEqual(t, root, 0, "the node's root complex is bound back")
	require.Greater(t, numa, root, "the NUMA node goes over the bound root complex")
	require.Equal(t, source, adjustment.Mounts[numa].Source)
	require.Contains(t, adjustment.Mounts[numa].Options, "ro")
}

// A container on PCI discovery reads its own /sys; the NUMA node goes over
// it too, after the PCI mounts.
func TestPCIDiscoveryShowsTheSlotsNUMANode(t *testing.T) {
	t.Parallel()
	cfg := hostSysConfig(t, "")
	cfg.NodeNetworkSurfaces = false
	var err error
	cfg.PCIDiscoveryPodSelectors, err = ParseHostSysPodSelectors(`[{"matchLabels":{"app":"scan"}}]`)
	require.NoError(t, err)
	layer := syslayer.Dir(cfg.HostOverlayPath)
	require.NoError(t, os.MkdirAll(filepath.Join(layer, "devices"), 0o755))
	require.NoError(t, os.WriteFile(syslayer.PCIReadyPath(cfg.HostOverlayPath), syslayer.ReadyMarker(thisBoot), 0o644))
	ownNUMANode(t, cfg, hostFunctionDir)
	source := stageNUMA(t, cfg, "0000:05:00.0", "1", hostFunctionDir)
	consumer := Container{Name: "sriov", PodLabels: map[string]string{"app": "scan"},
		Mounts: []Mount{{Source: "sysfs", Destination: "/sys", Type: "sysfs"}}}

	got, ok := Adjust(cfg, consumer)
	require.True(t, ok)
	require.NotEmpty(t, got.Mounts)
	last := got.Mounts[len(got.Mounts)-1]
	require.Equal(t, "/sys/"+hostFunctionDir+"/numa_node", last.Destination)
	require.Equal(t, source, last.Source)
}
