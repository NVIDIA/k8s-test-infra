// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/host"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/kernellog"
	"github.com/NVIDIA/k8s-test-infra/internal/health"
	"github.com/NVIDIA/k8s-test-infra/pkg/gpu/mockctl"
)

// h100SHA256 is the SHA-256 of the profile standaloneHost writes, from
// `printf 'profile: h100\n' | sha256sum`.
const h100SHA256 = "4bc786ee96f1f442c7943b8828d5adfbcac8e08391899d41fcad50718a72ef2e"

// standaloneHost returns a host booted as b1 and a profile file, the two
// things standalone mode keys its runtime state on.
func standaloneHost(t *testing.T) (*host.Host, string) {
	t.Helper()

	h := host.New(t.TempDir())
	bootAs(t, h, "b1")

	profile := filepath.Join(t.TempDir(), "profile.yaml")
	require.NoError(t, os.WriteFile(profile, []byte("profile: h100\n"), 0o600))

	return h, profile
}

// bootAs gives the host the boot ID the kernel reports, newline included.
func bootAs(t *testing.T, h *host.Host, bootID string) {
	t.Helper()

	path := h.ProcPath("sys/kernel/random/boot_id")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(bootID+"\n"), 0o600))
}

// injectFault writes what `nvml-mock-ctl fail --gpu 2 --mode fallen_off_bus
// --xid 79` writes.
func injectFault(t *testing.T, h *host.Host) {
	t.Helper()

	doc := &mockctl.Doc{}
	require.NoError(t, doc.Fail(mockctl.Target{Index: 2}, "fallen_off_bus", 0, 79))
	require.NoError(t, mockctl.WriteAtomic(h.RootPath("driver/config/overrides.yaml"), doc))
}

// faultXid reads the Xid GPU 2 raises under the runtime overrides.
func faultXid(t *testing.T, h *host.Host) uint64 {
	t.Helper()

	doc, err := mockctl.Load(h.RootPath("driver/config/overrides.yaml"))
	require.NoError(t, err)

	return doc.FailureXid(2)
}

// restart runs what a standalone start runs before it stages anything, and
// reports whether that reset the runtime state.
func restart(t *testing.T, h *host.Host, profile string) bool {
	t.Helper()

	reset, err := resetOnNewBoot(h, profile, zap.NewNop())
	require.NoError(t, err)

	return reset
}

// Within one boot, on one profile, an agent restart keeps an injected fault.
func TestResetOnNewBootKeepsFaultWithinBoot(t *testing.T) {
	t.Parallel()

	h, profile := standaloneHost(t)
	require.True(t, restart(t, h, profile), "the first start finds no key")
	injectFault(t, h)

	require.False(t, restart(t, h, profile))
	require.Equal(t, uint64(79), faultXid(t, h))
}

// A reboot clears the fault and the Xids announced for it: the GPU comes back
// healthy, and the kernel log those Xids went to belongs to the old boot.
func TestResetOnNewBootClearsAfterReboot(t *testing.T) {
	t.Parallel()

	h, profile := standaloneHost(t)
	require.True(t, restart(t, h, profile))
	injectFault(t, h)
	require.False(t, restart(t, h, profile))

	// What the kernel log simulator keeps once it announced the Xid.
	announced := h.RootPath(kernellog.StateRelPath)
	require.NoError(t, os.MkdirAll(filepath.Dir(announced), 0o755))
	require.NoError(t, os.WriteFile(announced, []byte(`{"2":79}`), 0o600))

	bootAs(t, h, "b2")
	require.True(t, restart(t, h, profile))
	require.Zero(t, faultXid(t, h))
	require.NoFileExists(t, announced)

	key, err := os.ReadFile(h.RootPath("standalone/boot"))
	require.NoError(t, err)
	require.Equal(t, "b2 "+h100SHA256+"\n", string(key))
}

// A profile switch, h100 to gb200, clears the fault: an override is keyed by
// GPU index, and index 2 of the new profile is another GPU.
func TestResetOnNewBootProfileChange(t *testing.T) {
	t.Parallel()

	h, profile := standaloneHost(t)
	require.True(t, restart(t, h, profile))
	injectFault(t, h)

	require.NoError(t, os.WriteFile(profile, []byte("profile: gb200\n"), 0o600))
	require.True(t, restart(t, h, profile))
	require.Zero(t, faultXid(t, h))
}

// Without a boot ID a restart cannot be told from a reboot, so every start
// resets, as on a new boot, and warns: the first after a key was stored, and
// the next after a start that had no boot ID either.
func TestResetOnNewBootWithoutBootIDResets(t *testing.T) {
	t.Parallel()

	h, profile := standaloneHost(t)
	require.True(t, restart(t, h, profile))
	require.NoError(t, os.Remove(h.ProcPath("sys/kernel/random/boot_id")))
	core, logs := observer.New(zapcore.WarnLevel)

	for range 2 {
		injectFault(t, h)

		reset, err := resetOnNewBoot(h, profile, zap.New(core))
		require.NoError(t, err)
		require.True(t, reset)
		require.Zero(t, faultXid(t, h))
	}

	require.Equal(t, 2, logs.FilterLevelExact(zapcore.WarnLevel).Len(), "one warning per start")
}

// The profile is half the key, so an unreadable one fails the start before
// anything is reset.
func TestResetOnNewBootUnreadableConfig(t *testing.T) {
	t.Parallel()

	h, _ := standaloneHost(t)
	injectFault(t, h)

	_, err := resetOnNewBoot(h, filepath.Join(t.TempDir(), "missing.yaml"), zap.NewNop())
	require.ErrorIs(t, err, fs.ErrNotExist)
	require.Equal(t, uint64(79), faultXid(t, h), "a start that fails resets nothing")
}

// Node mode resets on every start, as before: a pod restart is the documented
// way back to the pristine profile.
func TestResetForModeNodeAlwaysResets(t *testing.T) {
	t.Parallel()

	h, profile := standaloneHost(t)
	require.NoError(t, resetForMode(h, modeStandalone, profile, zap.NewNop()))
	injectFault(t, h)

	require.NoError(t, resetForMode(h, modeNode, profile, zap.NewNop()))
	require.Zero(t, faultXid(t, h))
}

// Standalone mode keeps the fault across a restart within one boot.
func TestResetForModeStandaloneKeepsFaultWithinBoot(t *testing.T) {
	t.Parallel()

	h, profile := standaloneHost(t)
	require.NoError(t, resetForMode(h, modeStandalone, profile, zap.NewNop()))
	injectFault(t, h)

	require.NoError(t, resetForMode(h, modeStandalone, profile, zap.NewNop()))
	require.Equal(t, uint64(79), faultXid(t, h))
}

// Standalone keeps the announced Xids on disk, so an agent that restarts with
// a fault standing prints no second kernel line for it. Node mode keeps them
// in memory only; its restarts reset the fault before the next agent polls.
func TestBuildSimulatorsWiresKernelLogStateFile(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		mode  agentMode
		lines int
	}{
		{mode: modeStandalone, lines: 1},
		{mode: modeNode, lines: 2},
	} {
		t.Run(string(tc.mode), func(t *testing.T) {
			t.Parallel()

			kmsg := filepath.Join(t.TempDir(), "kmsg")
			require.NoError(t, os.WriteFile(kmsg, nil, 0o600))
			cmd, _ := startMode(t, "--mode="+string(tc.mode), "--kernel-log="+kmsg)
			h := host.New(t.TempDir())
			injectFault(t, h)
			state := &agent.State{Devices: []agent.DeviceSpec{{Index: 2, PCIBusID: "0000:3C:00.0"}}}

			// Two agent lifetimes, with the fault standing through both.
			for range 2 {
				sims, err := buildSimulators(cmd, h, health.NewBoard(), simulatorDeps{mode: tc.mode})
				require.NoError(t, err)

				var klog *kernellog.Simulator
				for _, sim := range sims {
					if k, ok := sim.(*kernellog.Simulator); ok {
						klog = k
					}
				}
				require.NotNil(t, klog, "the agent builds a kernellog simulator")

				require.NoError(t, klog.Stage(t.Context(), state))
				klog.Poll(t.Context())
				require.NoError(t, klog.Discard(t.Context()))
			}

			got, err := os.ReadFile(kmsg)
			require.NoError(t, err)
			require.Equal(t, strings.Repeat("kernel: NVRM: Xid (PCI:0000:3c:00): 79\n", tc.lines), string(got))
		})
	}
}
