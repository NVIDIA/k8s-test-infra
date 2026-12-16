// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"

	"go.uber.org/zap"

	"github.com/NVIDIA/k8s-test-infra/internal/agent/host"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/kernellog"
	"github.com/NVIDIA/k8s-test-infra/internal/fsutil"
	"github.com/NVIDIA/k8s-test-infra/internal/syslayer"
	"github.com/NVIDIA/k8s-test-infra/pkg/gpu/mockctl"
)

// bootKeyRelPath is the file below the host's Root that records the boot and
// the profile standalone mode last reset the runtime state in.
const bootKeyRelPath = "standalone/boot"

// resetForMode clears the runtime state faults leave behind, as often as mode
// m calls for: on every start in node mode, where a pod restart is the
// documented way back to the pristine profile, and in standalone mode only
// after a host reboot or a profile change, so a fault outlives an agent
// restart.
func resetForMode(h *host.Host, m agentMode, configPath string, log *zap.Logger) error {
	if m == modeStandalone {
		_, err := resetOnNewBoot(h, configPath, log)

		return err
	}

	return resetRuntimeOverrides(h, log)
}

// resetOnNewBoot resets the runtime overrides and the Xids the kernel log
// simulator announced unless the host's boot and the --config profile are the
// ones it recorded at its last reset, and reports whether it reset. The
// profile is part of the key because an override is keyed by GPU index, and
// another profile puts another GPU at that index. A boot ID that cannot be
// read counts as a new boot. A profile that cannot be read fails the start
// before anything is reset.
func resetOnNewBoot(h *host.Host, configPath string, log *zap.Logger) (bool, error) {
	profile, err := os.ReadFile(configPath)
	if err != nil {
		return false, fmt.Errorf("--config: %w", err)
	}
	sum := sha256.Sum256(profile)

	boot, bootErr := syslayer.ReadBootID(h.ProcPath(syslayer.BootIDRelPath))
	if bootErr != nil {
		log.Warn("cannot read the boot ID; resetting runtime overrides as on a new boot", zap.Error(bootErr))
	}
	key := []byte(boot + " " + hex.EncodeToString(sum[:]) + "\n")

	keyPath := h.RootPath(bootKeyRelPath)
	if stored, err := os.ReadFile(keyPath); bootErr == nil && err == nil && bytes.Equal(stored, key) {
		log.Info("keeping runtime overrides: same boot and profile")

		return false, nil
	}

	if err := resetRuntimeOverrides(h, log); err != nil {
		return false, err
	}
	if err := fsutil.Remove(h.RootPath(kernellog.StateRelPath)); err != nil {
		return false, fmt.Errorf("forget the announced Xids: %w", err)
	}
	// Last, so a reset that failed part way runs again on the next start.
	if err := fsutil.Write(keyPath, key, 0o644); err != nil {
		return false, fmt.Errorf("record the boot and profile: %w", err)
	}

	return true, nil
}

// resetRuntimeOverrides clears the runtime override documents nvml-mock-ctl and
// the allocation watcher publish, which returns simulated GPU state to the
// pristine profile. Node mode calls it on every start, so a pod restart is the
// documented way back there; standalone mode calls it only on a new boot or a
// profile change (resetOnNewBoot), so an agent restart keeps the faults. Both
// locations the mock NVML engine resolves are cleared; the paths
// are derived here rather than via engine.ConfigOverridePathFor because that
// helper short-circuits on MOCK_NVML_OVERRIDES and would mask the other one.
func resetRuntimeOverrides(h *host.Host, log *zap.Logger) error {
	paths := []string{
		h.RootPath("config/overrides.yaml"),
		h.RootPath("driver/config/overrides.yaml"),
	}
	for _, p := range paths {
		if err := mockctl.ResetOverrides(p); err != nil {
			return err
		}
	}
	log.Info("reset runtime overrides from a previous agent run", zap.Strings("paths", paths))
	return nil
}
