// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package inject

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/internal/syslayer"
)

const hostFunctionDir = "devices/pci0000:00/0000:00:1c.0/0000:05:00.0"

// stage writes what the node agent stages for bdf: its files, by name, and
// a record of its directory below /sys and the files to bind. It returns
// the directory of the files.
func stage(t *testing.T, cfg Config, bdf, dir string, files map[string]string) string {
	t.Helper()
	base := filepath.Join(syslayer.FunctionOverridesDir(cfg.HostOverlayPath), bdf)
	require.NoError(t, os.MkdirAll(base, 0o755))
	record := make([]string, 0, len(files)+1)
	record = append(record, dir)
	for _, name := range slices.Sorted(maps.Keys(files)) {
		require.NoError(t, os.WriteFile(filepath.Join(base, name), []byte(files[name]), 0o644))
		record = append(record, name)
	}
	require.NoError(t, os.WriteFile(filepath.Join(base, syslayer.OverrideRecordName), []byte(strings.Join(record, "\n")+"\n"), 0o644))
	return base
}

// stageNUMA stages bdf's NUMA node and returns its numa_node file.
func stageNUMA(t *testing.T, cfg Config, bdf, node, dir string) string {
	t.Helper()
	return filepath.Join(stage(t, cfg, bdf, dir, map[string]string{syslayer.NUMANodeName: node + "\n"}), syslayer.NUMANodeName)
}

// ownNUMANode writes numa_node at dir below the plugin's own /sys.
func ownNUMANode(t *testing.T, cfg Config, dir string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Join(cfg.OwnSysfsPath, dir), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(cfg.OwnSysfsPath, dir, syslayer.NUMANodeName), []byte("-1\n"), 0o644))
}

// Each staged function gets a read-only bind at the directory the agent
// recorded. A record that leaves /sys/devices or names a file Mokka doesn't
// override, or a missing record (as one the agent retired keeps its
// numa_node but not its record), gets none;
// on the PCI discovery view, neither does a function the plugin's own /sys
// lacks.
func TestFunctionOverrideMounts(t *testing.T) {
	t.Parallel()
	cfg := Config{HostOverlayPath: t.TempDir(), OwnSysfsPath: t.TempDir()}
	host := stageNUMA(t, cfg, "0000:05:00.0", "0", hostFunctionDir)
	stageNUMA(t, cfg, "0000:06:00.0", "1", "devices/pci0000:00/0000:00:1c.1/0000:06:00.0")
	stageNUMA(t, cfg, "0000:07:00.0", "1", "devices/../../etc")
	stageNUMA(t, cfg, "0000:08:00.0", "1", "class/net/eth0")
	require.NoError(t, os.MkdirAll(filepath.Join(syslayer.FunctionOverridesDir(cfg.HostOverlayPath), "0000:09:00.0"), 0o755))
	retired := stageNUMA(t, cfg, "0000:0a:00.0", "1", "devices/pci0000:00/0000:00:1c.3/0000:0a:00.0")
	require.NoError(t, os.Remove(filepath.Join(filepath.Dir(retired), syslayer.OverrideRecordName)))
	odd := stage(t, cfg, "0000:0b:00.0", "devices/pci0000:00/0000:00:1c.4/0000:0b:00.0", map[string]string{"config": "x"})
	require.NoError(t, os.WriteFile(filepath.Join(odd, syslayer.OverrideRecordName),
		[]byte("devices/pci0000:00/0000:00:1c.4/0000:0b:00.0\n../../../etc/passwd\n"), 0o644))
	ownNUMANode(t, cfg, hostFunctionDir)

	bind := func(source, dest string) Mount {
		return Mount{Source: source, Destination: dest, Type: "bind",
			Options: []string{"bind", "rprivate", "ro", "nosuid", "nodev", "noexec"}}
	}
	require.Equal(t, []Mount{
		bind(host, "/host/sys/"+hostFunctionDir+"/numa_node"),
		bind(filepath.Join(syslayer.FunctionOverridesDir(cfg.HostOverlayPath), "0000:06:00.0", "numa_node"),
			"/host/sys/devices/pci0000:00/0000:00:1c.1/0000:06:00.0/numa_node"),
	}, functionOverrideMounts(cfg, "/host/sys", false), "the merged /sys takes the agent's record")
	require.Equal(t, []Mount{bind(host, "/sys/"+hostFunctionDir+"/numa_node")}, functionOverrideMounts(cfg, "/sys", true),
		"a container's own /sys also needs the function in the plugin's")

	require.Empty(t, functionOverrideMounts(Config{HostOverlayPath: t.TempDir(), OwnSysfsPath: cfg.OwnSysfsPath}, "/sys", false),
		"a node that binds no host NIC stages nothing and gets no bind")
}

// In a merged /sys, the bind over a host NIC's numa_node comes after the
// bind of the node's root complex it sits in, which would otherwise cover
// it.
func TestMergedSysShowsTheSlotsNUMANode(t *testing.T) {
	t.Parallel()
	cfg := mergedSysConfig(t)
	ownNUMANode(t, cfg, hostFunctionDir)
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

// A slot with Mokka's V3 gets its vpd and its NUMA node bound over the
// function's own; a file the record no longer lists, one the agent is
// retiring, gets no bind.
func TestFunctionOverrideMountsBindVPD(t *testing.T) {
	t.Parallel()
	cfg := Config{HostOverlayPath: t.TempDir(), OwnSysfsPath: t.TempDir()}
	base := stage(t, cfg, "0000:05:00.0", hostFunctionDir, map[string]string{syslayer.NUMANodeName: "0\n", syslayer.VPDName: "vpd"})
	bind := func(name string) Mount {
		return Mount{Source: filepath.Join(base, name), Destination: "/host/sys/" + hostFunctionDir + "/" + name, Type: "bind",
			Options: []string{"bind", "rprivate", "ro", "nosuid", "nodev", "noexec"}}
	}
	require.Equal(t, []Mount{bind(syslayer.NUMANodeName), bind(syslayer.VPDName)}, functionOverrideMounts(cfg, "/host/sys", false))

	require.NoError(t, os.WriteFile(filepath.Join(base, syslayer.OverrideRecordName), []byte(hostFunctionDir+"\nnuma_node\n"), 0o644))
	require.Equal(t, []Mount{bind(syslayer.NUMANodeName)}, functionOverrideMounts(cfg, "/host/sys", false))
}
