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
// through a hostPath, and checked its numa_node there: that is what a merged
// /sys over a hostPath /sys shows. A container on PCI discovery reads a /sys
// of its own instead, like the plugin's, so for it (ownSysfs) the function's
// numa_node must also be in the plugin's /sys. A function that fails either
// is skipped and logged: a bind with no mount point fails the container.
func numaOverrideMounts(cfg Config, dest string, ownSysfs bool) []Mount {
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
		if err == nil && ownSysfs {
			_, err = os.Stat(filepath.Join(cfg.OwnSysfsPath, rel, syslayer.NUMANodeName))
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
