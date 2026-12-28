// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"crypto/sha256"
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

// gb200SHA256 is the SHA-256 of the profile a test switches to, from
// `printf 'profile: gb200\n' | sha256sum`.
const gb200SHA256 = "b9ef4fe91de5f28a07dcf7edffe991c631cd44f14a5440f01e48254815df6a09"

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

// markAnnounced writes what the kernel log simulator keeps once it announced
// GPU 2's Xid 79, and returns its path.
func markAnnounced(t *testing.T, h *host.Host) string {
	t.Helper()

	announced := h.RootPath(kernellog.StateRelPath)
	require.NoError(t, os.MkdirAll(filepath.Dir(announced), 0o755))
	require.NoError(t, os.WriteFile(announced, []byte(`{"2":79}`), 0o600))

	return announced
}

// prepareStage runs the preparers a standalone start hands the agent, as the
// agent does before each Stage wave, on a State read from a profile holding
// data.
func prepareStage(t *testing.T, preparers []agent.StagePreparer, data string) {
	t.Helper()

	state := &agent.State{ConfigSum: sha256.Sum256([]byte(data))}
	for _, p := range preparers {
		require.NoError(t, p.PrepareStage(t.Context(), state))
	}
}

// restart runs what a standalone start runs before it stages anything, and
// reports whether that reset the runtime state.
func restart(t *testing.T, h *host.Host, profile string) bool {
	t.Helper()

	_, reset, err := resetOnNewBoot(h, profile, zap.NewNop())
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
	announced := markAnnounced(t, h)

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

		_, reset, err := resetOnNewBoot(h, profile, zap.New(core))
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

	_, _, err := resetOnNewBoot(h, filepath.Join(t.TempDir(), "missing.yaml"), zap.NewNop())
	require.ErrorIs(t, err, fs.ErrNotExist)
	require.Equal(t, uint64(79), faultXid(t, h), "a start that fails resets nothing")
}

// Node mode resets on every start, as before: a pod restart is the documented
// way back to the pristine profile.
func TestResetForModeNodeAlwaysResets(t *testing.T) {
	t.Parallel()

	h, profile := standaloneHost(t)
	_, err := resetForMode(h, modeStandalone, profile, zap.NewNop())
	require.NoError(t, err)
	injectFault(t, h)

	_, err = resetForMode(h, modeNode, profile, zap.NewNop())
	require.NoError(t, err)
	require.Zero(t, faultXid(t, h))
}

// Standalone mode keeps the fault across a restart within one boot.
func TestResetForModeStandaloneKeepsFaultWithinBoot(t *testing.T) {
	t.Parallel()

	h, profile := standaloneHost(t)
	_, err := resetForMode(h, modeStandalone, profile, zap.NewNop())
	require.NoError(t, err)
	injectFault(t, h)

	_, err = resetForMode(h, modeStandalone, profile, zap.NewNop())
	require.NoError(t, err)
	require.Equal(t, uint64(79), faultXid(t, h))
}

// The file source reloads the profile while a standalone agent runs. A restage
// of the same profile, as a topology edit causes, keeps the fault; another
// profile clears it and the Xids announced for it, as a start on that profile
// would, since index 2 of the new profile is another GPU. The file still holds
// the old profile, so only the State can tell the preparer which one it stages.
func TestStandalonePreparerFollowsTheStagedProfile(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name      string
		staged    string
		xid       uint64
		announced bool
		key       string
	}{
		{name: "same profile keeps the fault", staged: "profile: h100\n", xid: 79, announced: true, key: "b1 " + h100SHA256 + "\n"},
		{name: "another profile clears the fault", staged: "profile: gb200\n", key: "b1 " + gb200SHA256 + "\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			h, profile := standaloneHost(t)
			preparers, err := resetForMode(h, modeStandalone, profile, zap.NewNop())
			require.NoError(t, err)
			injectFault(t, h)
			announced := markAnnounced(t, h)

			prepareStage(t, preparers, tc.staged)

			require.Equal(t, tc.xid, faultXid(t, h))
			if tc.announced {
				require.FileExists(t, announced)
			} else {
				require.NoFileExists(t, announced)
			}
			key, err := os.ReadFile(h.RootPath("standalone/boot"))
			require.NoError(t, err)
			require.Equal(t, tc.key, string(key))
		})
	}
}

// A fault injected after the agent picked up a new profile survives a restage
// of that profile and an agent restart, as one injected under the profile the
// agent started on does.
func TestStandaloneKeepsFaultInjectedAfterAProfileChange(t *testing.T) {
	t.Parallel()

	h, profile := standaloneHost(t)
	preparers, err := resetForMode(h, modeStandalone, profile, zap.NewNop())
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(profile, []byte("profile: gb200\n"), 0o600))
	prepareStage(t, preparers, "profile: gb200\n")
	injectFault(t, h)

	prepareStage(t, preparers, "profile: gb200\n")
	require.Equal(t, uint64(79), faultXid(t, h), "a restage of the new profile")

	require.False(t, restart(t, h, profile), "the start finds the profile the agent recorded")
	require.Equal(t, uint64(79), faultXid(t, h))
}

// The same fault injected again right after a live profile change, before the
// agent's next poll, is a new kernel line, and the next agent prints no third
// one for it. Both profiles keep GPU 2 at one address, so only the reset tells
// the two faults apart.
func TestStandaloneAnnouncesAFaultReinjectedAfterAProfileChangeOnce(t *testing.T) {
	t.Parallel()

	h, profile := standaloneHost(t)
	preparers, err := resetForMode(h, modeStandalone, profile, zap.NewNop())
	require.NoError(t, err)
	kmsg := filepath.Join(t.TempDir(), "kmsg")
	require.NoError(t, os.WriteFile(kmsg, nil, 0o600))
	opts := kernellog.Options{Path: kmsg, StateFile: h.RootPath(kernellog.StateRelPath)}
	devices := []agent.DeviceSpec{{Index: 2, PCIBusID: "0000:3C:00.0"}}
	h100 := &agent.State{Devices: devices, ConfigSum: sha256.Sum256([]byte("profile: h100\n"))}
	gb200 := &agent.State{Devices: devices, ConfigSum: sha256.Sum256([]byte("profile: gb200\n"))}

	klog := kernellog.New(h, opts)
	require.NoError(t, klog.Stage(t.Context(), h100))
	injectFault(t, h)
	klog.Poll(t.Context())

	require.NoError(t, os.WriteFile(profile, []byte("profile: gb200\n"), 0o600))
	for _, p := range preparers {
		require.NoError(t, p.PrepareStage(t.Context(), gb200))
	}
	require.NoError(t, klog.Stage(t.Context(), gb200))
	injectFault(t, h)
	klog.Poll(t.Context())
	require.NoError(t, klog.Discard(t.Context()))

	require.False(t, restart(t, h, profile), "the start finds the profile the agent recorded")
	next := kernellog.New(h, opts)
	require.NoError(t, next.Stage(t.Context(), gb200))
	next.Poll(t.Context())

	got, err := os.ReadFile(kmsg)
	require.NoError(t, err)
	require.Equal(t, strings.Repeat("kernel: NVRM: Xid (PCI:0000:3c:00): 79\n", 2), string(got),
		"one line per injection, none from the restart")
}

// The live reset removes the announced Xids with the overrides, before it
// records the new profile. That matters when the same Xid comes back before the
// kernel log simulator stages the new profile: the running simulator takes it
// for the one it announced, as it takes a clear and re-arm between two polls,
// and an agent can stop before the simulator stages at all. Unless a later
// change has the running simulator write the file again first, the next agent
// announces it, since a line printed late costs less than one never printed.
func TestStandaloneAnnouncesAFaultRearmedBeforeTheSimulatorStages(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		stages bool
	}{
		{name: "rearmed while the agent runs", stages: true},
		{name: "rearmed after the agent stopped", stages: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			h, profile := standaloneHost(t)
			preparers, err := resetForMode(h, modeStandalone, profile, zap.NewNop())
			require.NoError(t, err)
			kmsg := filepath.Join(t.TempDir(), "kmsg")
			require.NoError(t, os.WriteFile(kmsg, nil, 0o600))
			opts := kernellog.Options{Path: kmsg, StateFile: h.RootPath(kernellog.StateRelPath)}
			devices := []agent.DeviceSpec{{Index: 2, PCIBusID: "0000:3C:00.0"}}
			h100 := &agent.State{Devices: devices, ConfigSum: sha256.Sum256([]byte("profile: h100\n"))}
			gb200 := &agent.State{Devices: devices, ConfigSum: sha256.Sum256([]byte("profile: gb200\n"))}

			klog := kernellog.New(h, opts)
			require.NoError(t, klog.Stage(t.Context(), h100))
			injectFault(t, h)
			klog.Poll(t.Context())

			require.NoError(t, os.WriteFile(profile, []byte("profile: gb200\n"), 0o600))
			for _, p := range preparers {
				require.NoError(t, p.PrepareStage(t.Context(), gb200))
			}
			injectFault(t, h)
			if tc.stages {
				require.NoError(t, klog.Stage(t.Context(), gb200))
				klog.Poll(t.Context())
				require.NoError(t, klog.Discard(t.Context()))
			}

			require.False(t, restart(t, h, profile), "the start finds the profile the agent recorded")
			next := kernellog.New(h, opts)
			require.NoError(t, next.Stage(t.Context(), gb200))
			next.Poll(t.Context())

			got, err := os.ReadFile(kmsg)
			require.NoError(t, err)
			require.Equal(t, strings.Repeat("kernel: NVRM: Xid (PCI:0000:3c:00): 79\n", 2), string(got),
				"the fault from before the change, then the one after it")
		})
	}
}

// The guide has users inject a fault after the agent logs the profile change,
// so the line comes once the overrides are cleared and the new profile is
// recorded: a fault injected right after it stays.
func TestStandalonePreparerLogsTheProfileChangeOnceReset(t *testing.T) {
	t.Parallel()

	h, profile := standaloneHost(t)
	var (
		message string
		xid     uint64
		key     []byte
	)
	core, _ := observer.New(zapcore.InfoLevel)
	log := zap.New(core, zap.Hooks(func(e zapcore.Entry) error {
		if strings.HasPrefix(e.Message, "the profile changed") {
			message, xid = e.Message, faultXid(t, h)
			key, _ = os.ReadFile(h.RootPath("standalone/boot"))
		}
		return nil
	}))
	preparers, err := resetForMode(h, modeStandalone, profile, log)
	require.NoError(t, err)
	injectFault(t, h)

	prepareStage(t, preparers, "profile: gb200\n")

	require.NotEmpty(t, message, "the preparer logs the profile change")
	require.Zero(t, xid, "the overrides are cleared before the line")
	require.Equal(t, "b1 "+gb200SHA256+"\n", string(key), "the new profile is recorded before the line")
	require.Equal(t, "the profile changed; reset runtime overrides", message, "the line the guide names")
}

// A live reset that cannot record the new profile fails the stage and keeps
// the old key, so the next restage of that profile resets and records again
// instead of taking the profile as recorded.
func TestStandalonePreparerRetriesAFailedReset(t *testing.T) {
	t.Parallel()

	h, profile := standaloneHost(t)
	preparers, err := resetForMode(h, modeStandalone, profile, zap.NewNop())
	require.NoError(t, err)
	require.Len(t, preparers, 1)

	// A directory where the record goes fails the write, for root too.
	record := h.RootPath("standalone/boot")
	require.NoError(t, os.Remove(record))
	require.NoError(t, os.MkdirAll(filepath.Join(record, "in-the-way"), 0o755))
	state := &agent.State{ConfigSum: sha256.Sum256([]byte("profile: gb200\n"))}
	require.ErrorContains(t, preparers[0].PrepareStage(t.Context(), state), "record the boot and profile")

	require.NoError(t, os.RemoveAll(record))
	injectFault(t, h)
	require.NoError(t, preparers[0].PrepareStage(t.Context(), state))

	require.Zero(t, faultXid(t, h), "the retry resets again")
	key, err := os.ReadFile(record)
	require.NoError(t, err)
	require.Equal(t, "b1 "+gb200SHA256+"\n", string(key))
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
