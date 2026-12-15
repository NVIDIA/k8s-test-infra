// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"

	"github.com/NVIDIA/k8s-test-infra/internal/agent/host"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/source"
	"github.com/NVIDIA/k8s-test-infra/internal/fabricmanager"
)

func TestDeliveryFirstReservationRejectsOccupiedHostAssets(t *testing.T) {
	t.Setenv(fabricmanager.EnvStateDir, "/run/fabric-state")
	for _, rel := range []string{
		"run/cdi/nvidia.yaml",
		"run/cdi/nvidia-none.yaml",
		"run/cdi/nvml-mock-nri.yaml",
		"run/nvidia/driver",
		"run/fabric-state/" + fabricmanager.ReadyMarker,
		"etc/kubernetes/node-feature-discovery/features.d/nvml-mock.features",
		"var/lib/nvml-mock/driver/config/overrides.yaml",
	} {
		t.Run(rel, func(t *testing.T) {
			h := host.New(t.TempDir())
			path := h.HostPath(rel)
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
			const foreign = "pre-existing asset"
			require.NoError(t, os.WriteFile(path, []byte(foreign), 0o600))
			checkpointDir := t.TempDir()
			require.NoError(t, os.Chmod(checkpointDir, 0o700))
			command := startCommand()
			command.Action = func(_ context.Context, cmd *cli.Command) error {
				reservation, err := source.ReserveDeliveryHostAssets(checkpointDir, func() error {
					return checkDeliveryHostAssets(h, cmd)
				})
				if err != nil {
					return err
				}
				return reservation.Close()
			}

			// With no reservation, even repeated starts cannot grant the first
			// delivery claim authority to erase these assets on cold withdrawal.
			for range 2 {
				require.ErrorContains(t, command.Run(t.Context(), []string{"start"}), "is occupied")
			}
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, foreign, string(data))
			entries, err := os.ReadDir(checkpointDir)
			require.NoError(t, err)
			require.Empty(t, entries)
		})
	}
}

func TestDeliveryVacancyCheckDoesNotFollowDanglingSpec(t *testing.T) {
	t.Parallel()
	h := host.New(t.TempDir())
	path := h.RunPath("cdi/nvidia.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.Symlink("missing", path))
	require.ErrorContains(t, checkDeliveryHostAssets(h, startCommand()), "is occupied")
}
