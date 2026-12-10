// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/urfave/cli/v3"

	"github.com/NVIDIA/k8s-test-infra/internal/agent/host"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/source"
	"github.com/NVIDIA/k8s-test-infra/internal/cri/containerd"
	"github.com/NVIDIA/k8s-test-infra/internal/fabricmanager"
	"github.com/NVIDIA/k8s-test-infra/internal/nfd"
)

// checkDeliveryHostAssets is the first-use check for the stock simulators in
// runStart. Reserve the entire staging tree (including the IB artifacts), and
// check publication paths outside it individually; unrelated CDI and NFD
// entries may share their parent directories. The node stays exclusive to
// this deployment after the check, including while it has no assignment.
func checkDeliveryHostAssets(h *host.Host, cmd *cli.Command) error {
	if !filepath.IsAbs(h.Prefix) {
		return errors.New("control-plane mode requires an absolute --host-root")
	}
	if info, err := os.Stat(h.Prefix); err != nil {
		return fmt.Errorf("inspect delivery host root: %w", err)
	} else if !info.IsDir() {
		return errors.New("delivery host root is not a directory")
	}
	if err := requireVacantAsset(h.Root, true); err != nil {
		return err
	}
	paths := []string{
		h.RunPath("cdi/nvidia.yaml"),
		h.RunPath("cdi/nvidia-none.yaml"),
		h.RunPath("cdi/nvml-mock-nri.yaml"),
		h.RunPath("nvidia/driver"),
		h.EtcPath(nfd.FeaturesDir, "nvml-mock.features"),
	}
	if dir := source.LocalFabricStateDir(); dir != "" {
		paths = append(paths, fabricmanager.MarkerPath(h.HostPath(dir)))
	}
	if cmd.String("container-runtime") != "" {
		dir := cmd.String("container-runtime-config-dir")
		if dir == "" {
			dir = containerd.DefaultConfigDir
		}
		// containerd uses the host config directory mounted at its own path.
		paths = append(paths, filepath.Join(dir, "50-mokka.toml"), h.HostPath("/usr/local/nvml-mock/toolkit"))
	}
	for _, path := range paths {
		if err := requireVacantAsset(path, false); err != nil {
			return err
		}
	}
	return nil
}

func requireVacantAsset(path string, allowEmptyDirectory bool) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect delivery asset %s: %w", path, err)
	}
	if allowEmptyDirectory && info.IsDir() {
		entries, err := os.ReadDir(path)
		if err != nil {
			return fmt.Errorf("inspect delivery staging directory %s: %w", path, err)
		}
		if len(entries) == 0 {
			return nil
		}
	}
	return fmt.Errorf("delivery host asset %s is occupied; resolve it offline before starting delivery", path)
}
