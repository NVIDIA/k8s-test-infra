// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"

	"go.uber.org/zap"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/host"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/kernellog"
	"github.com/NVIDIA/k8s-test-infra/internal/fsutil"
	"github.com/NVIDIA/k8s-test-infra/internal/syslayer"
	"github.com/NVIDIA/k8s-test-infra/pkg/gpu/mockctl"
)

// bootKeyRelPath is the file below the host's Root that records the boot and
// the profile standalone mode last reset the runtime state in.
const bootKeyRelPath = "standalone/boot"

// bootKey is what bootKeyRelPath records. The profile is part of it because an
// override is keyed by GPU index, and another profile puts another GPU at that
// index.
type bootKey struct {
	// boot is empty when the boot ID cannot be read.
	boot    string
	profile [sha256.Size]byte
}

func (k bootKey) record() []byte {
	return []byte(k.boot + " " + hex.EncodeToString(k.profile[:]) + "\n")
}

// resetForMode clears the runtime state faults leave behind, as often as mode
// m calls for: on every start in node mode, where a pod restart is the
// documented way back to the pristine profile, and in standalone mode only
// after a host reboot or a profile change, so a fault outlives an agent
// restart. For standalone mode it also returns the preparer that applies the
// same rule to a profile the agent picks up while it runs.
func resetForMode(h *host.Host, m agentMode, configPath string, log *zap.Logger) ([]agent.StagePreparer, error) {
	if m != modeStandalone {
		return nil, resetRuntimeOverrides(h, log)
	}

	key, _, err := resetOnNewBoot(h, configPath, log)
	if err != nil {
		return nil, err
	}

	return []agent.StagePreparer{&profileReset{host: h, log: log, key: key}}, nil
}

// resetOnNewBoot resets the runtime overrides and the Xids the kernel log
// simulator announced unless the host's boot and the --config profile are the
// ones it recorded at its last reset. It returns the key it recorded or kept,
// and whether it reset. A boot ID that cannot be read counts as a new boot. A
// profile that cannot be read fails the start before anything is reset.
func resetOnNewBoot(h *host.Host, configPath string, log *zap.Logger) (bootKey, bool, error) {
	profile, err := os.ReadFile(configPath)
	if err != nil {
		return bootKey{}, false, fmt.Errorf("--config: %w", err)
	}

	boot, bootErr := syslayer.ReadBootID(h.ProcPath(syslayer.BootIDRelPath))
	if bootErr != nil {
		log.Warn("cannot read the boot ID; resetting runtime overrides as on a new boot", zap.Error(bootErr))
	}
	key := bootKey{boot: boot, profile: sha256.Sum256(profile)}

	if stored, err := os.ReadFile(h.RootPath(bootKeyRelPath)); bootErr == nil && err == nil && bytes.Equal(stored, key.record()) {
		log.Info("keeping runtime overrides: same boot and profile")

		return key, false, nil
	}

	if err := resetAndRecord(h, key, log); err != nil {
		return bootKey{}, false, err
	}

	return key, true, nil
}

// profileReset applies resetOnNewBoot's rule to a profile a standalone agent
// picks up while it runs: the faults keyed to the old profile's GPU indices
// go, and the new profile is recorded, so the next restart keeps the faults
// injected under it. The boot cannot change while the agent runs, so only the
// profile is compared.
type profileReset struct {
	host *host.Host
	log  *zap.Logger
	key  bootKey
}

func (p *profileReset) PrepareStage(_ context.Context, state *agent.State) error {
	if state.ConfigSum == p.key.profile {
		return nil
	}

	key := bootKey{boot: p.key.boot, profile: state.ConfigSum}
	if err := resetAndRecord(p.host, key, p.log); err != nil {
		return err
	}
	// Only now: the guide has users inject a fault after this line, and one
	// injected before the reset is cleared with the rest.
	p.log.Info("the profile changed; reset runtime overrides",
		zap.String("previous", hex.EncodeToString(p.key.profile[:])),
		zap.String("staged", hex.EncodeToString(state.ConfigSum[:])))
	p.key = key

	return nil
}

// resetAndRecord resets the runtime overrides and the Xids the kernel log
// simulator announced, then records key. Recording comes last, so a reset that
// failed part way runs again.
func resetAndRecord(h *host.Host, key bootKey, log *zap.Logger) error {
	if err := resetRuntimeOverrides(h, log); err != nil {
		return err
	}
	if err := fsutil.Remove(h.RootPath(kernellog.StateRelPath)); err != nil {
		return fmt.Errorf("forget the announced Xids: %w", err)
	}
	if err := fsutil.Write(h.RootPath(bootKeyRelPath), key.record(), 0o644); err != nil {
		return fmt.Errorf("record the boot and profile: %w", err)
	}

	return nil
}

// resetRuntimeOverrides clears the runtime override documents nvml-mock-ctl and
// the allocation watcher publish, which returns simulated GPU state to the
// pristine profile. Node mode calls it on every start, so a pod restart is the
// documented way back there; standalone mode calls it only on a new boot or a
// profile change (resetAndRecord), so an agent restart keeps the faults. Both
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
	log.Info("reset runtime overrides", zap.Strings("paths", paths))
	return nil
}
