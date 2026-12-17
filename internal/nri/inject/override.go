// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package inject

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.uber.org/zap"

	"github.com/NVIDIA/k8s-test-infra/internal/syslayer"
)

// functionOverrideMounts binds each file the node agent staged for a PCI
// function (syslayer.FunctionOverridesDir), read-only, over the function's
// own below dest. For a host NIC that fills a NIC slot that is numa_node,
// so a DRA driver that reads it publishes the slot's NUMA node, and vpd,
// where Mokka gives the slot its V3 so consumers pair each GPU with one NIC.
// The binds go after the mounts they cover.
//
// The agent records where each function sits, as the node's /sys shows it
// through a hostPath, and checked each file there when it staged. The file
// must still be there when the container is created: a merged /sys over a
// hostPath /sys shows the node's, which the plugin sees at NodeSysfsPath,
// and a container on PCI discovery reads a /sys of its own, like the
// plugin's (ownSysfs). A file missing there, such as on a NIC removed since,
// or in a record an earlier install left, is skipped and logged: a bind with
// no mount point fails the container.
func functionOverrideMounts(cfg Config, dest string, ownSysfs bool) []Mount {
	sysfs := cfg.NodeSysfsPath
	if ownSysfs {
		sysfs = cfg.OwnSysfsPath
	}
	if sysfs == "" {
		zap.L().Debug("no node /sys to check PCI function overrides against; serving the kernel's files")
		return nil
	}
	dir := syslayer.FunctionOverridesDir(cfg.HostOverlayPath)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			zap.L().Warn("cannot list the PCI function overrides; serving the kernel's files", zap.Error(err))
		}
		return nil
	}
	var mounts []Mount
	for _, e := range entries {
		bdf := e.Name()
		rel, files, err := overrideRecord(filepath.Join(dir, bdf))
		if err != nil {
			zap.L().Warn("not overriding a PCI function's files", zap.String("function", bdf), zap.Error(err))
			continue
		}
		for _, name := range files {
			source := filepath.Join(dir, bdf, name)
			_, err := os.Stat(source)
			if err == nil {
				_, err = os.Stat(filepath.Join(sysfs, rel, name))
			}
			if err != nil {
				zap.L().Warn("not overriding a PCI function's file", zap.String("function", bdf), zap.String("file", name), zap.Error(err))
				continue
			}
			mounts = append(mounts, Mount{
				Source:      source,
				Destination: filepath.Join(dest, rel, name),
				Type:        "bind",
				Options:     []string{"bind", "rprivate", "ro", "nosuid", "nodev", "noexec"},
			})
		}
	}
	return mounts
}

// overrideRecord reads the record the agent wrote for one function override:
// the function's directory below /sys, checked to stay below /sys/devices,
// and the files to bind, each one of syslayer.OverrideFiles.
func overrideRecord(override string) (string, []string, error) {
	b, err := os.ReadFile(filepath.Join(override, syslayer.OverrideRecordName))
	if err != nil {
		return "", nil, err
	}
	lines := strings.Fields(string(b))
	if len(lines) == 0 {
		return "", nil, errors.New("empty record")
	}
	rel := lines[0]
	if filepath.Clean(rel) != rel || !strings.HasPrefix(rel, syslayer.DevicesRelPath+"/") {
		return "", nil, fmt.Errorf("function directory %q is not below /sys/devices", rel)
	}
	files := lines[1:]
	for _, name := range files {
		if !slices.Contains(syslayer.OverrideFiles, name) {
			return "", nil, fmt.Errorf("%q is not a file Mokka overrides", name)
		}
	}
	return rel, files, nil
}
