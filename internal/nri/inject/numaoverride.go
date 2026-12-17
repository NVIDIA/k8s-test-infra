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

	"go.uber.org/zap"

	"github.com/NVIDIA/k8s-test-infra/internal/syslayer"
)

// numaOverrideMounts binds each NUMA node the node agent staged
// (syslayer.NUMAOverridesDir), read-only, over its function's numa_node
// below dest, so a DRA driver that reads numa_node publishes the NIC slot's
// NUMA node for a host NIC that fills it. The binds go after the mounts they
// cover.
//
// The agent records where each function sits, as the node's /sys shows it
// through a hostPath, and checked its numa_node there when it staged. The
// function must still be there when the container is created: a merged /sys
// over a hostPath /sys shows the node's, which the plugin sees at
// NodeSysfsPath, and a container on PCI discovery reads a /sys of its own,
// like the plugin's (ownSysfs). A function missing there, such as a NIC
// removed since, or a record an earlier install left, is skipped and logged:
// a bind with no mount point fails the container.
func numaOverrideMounts(cfg Config, dest string, ownSysfs bool) []Mount {
	sysfs := cfg.NodeSysfsPath
	if ownSysfs {
		sysfs = cfg.OwnSysfsPath
	}
	if sysfs == "" {
		zap.L().Debug("no node /sys to check NUMA overrides against; serving the kernel's numa_node")
		return nil
	}
	dir := syslayer.NUMAOverridesDir(cfg.HostOverlayPath)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			zap.L().Warn("cannot list the NUMA overrides; serving the kernel's numa_node", zap.Error(err))
		}
		return nil
	}
	var mounts []Mount
	for _, e := range entries {
		bdf := e.Name()
		rel, err := overrideDir(filepath.Join(dir, bdf))
		if err == nil {
			_, err = os.Stat(filepath.Join(sysfs, rel, syslayer.NUMANodeName))
		}
		if err != nil {
			zap.L().Warn("not overriding a PCI function's NUMA node", zap.String("function", bdf), zap.Error(err))
			continue
		}
		mounts = append(mounts, Mount{
			Source:      filepath.Join(dir, bdf, syslayer.NUMANodeName),
			Destination: filepath.Join(dest, rel, syslayer.NUMANodeName),
			Type:        "bind",
			Options:     []string{"bind", "rprivate", "ro", "nosuid", "nodev", "noexec"},
		})
	}
	return mounts
}

// overrideDir reads the function directory the agent recorded for one NUMA
// override, and checks it stays below /sys/devices.
func overrideDir(override string) (string, error) {
	if _, err := os.Stat(filepath.Join(override, syslayer.NUMANodeName)); err != nil {
		return "", err
	}
	b, err := os.ReadFile(filepath.Join(override, syslayer.NUMAOverrideDirName))
	if err != nil {
		return "", err
	}
	rel := strings.TrimSpace(string(b))
	if filepath.Clean(rel) != rel || !strings.HasPrefix(rel, syslayer.DevicesRelPath+"/") {
		return "", fmt.Errorf("function directory %q is not below /sys/devices", rel)
	}
	return rel, nil
}
