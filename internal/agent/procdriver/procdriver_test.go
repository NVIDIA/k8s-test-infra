// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package procdriver

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/host"
	"github.com/NVIDIA/k8s-test-infra/internal/health"
	nicstate "github.com/NVIDIA/k8s-test-infra/internal/nic/state"
	"github.com/NVIDIA/k8s-test-infra/internal/procfshook"
	"github.com/NVIDIA/k8s-test-infra/internal/staginggate"
)

// nicNode is the state of a node whose profile declares NIC slots.
func nicNode() *agent.State {
	return &agent.State{NICs: nicstate.NICs{Instances: []nicstate.Instance{{}}}}
}

type fixture struct {
	host       *host.Host
	procDriver string
	hookSource string
	pluginLock string
	events     *events
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	dir := t.TempDir()
	f := fixture{
		host:       host.New(filepath.Join(dir, "host")),
		procDriver: filepath.Join(dir, "proc-driver"),
		hookSource: filepath.Join(dir, "image", procfshook.BinaryName),
		pluginLock: staginggate.PluginLockPath(filepath.Join(dir, "gate", staginggate.FileName)),
		events:     &events{},
	}
	write(t, f.hookSource, "hook v1")
	write(t, filepath.Join(f.procDriver, "rtc"), "rtc_time\t: 12:00:00\n")
	write(t, filepath.Join(f.procDriver, "snd", "cards"), "0 [Dummy]\n")
	// A real driver on the node never shadows the simulated GPUs.
	write(t, filepath.Join(f.procDriver, "nvidia", "version"), "the node's own driver\n")
	write(t, filepath.Join(f.procDriver, "nvidia-caps", "mig-minors"), "the node's own MIG table\n")
	require.NoError(t, os.MkdirAll(filepath.Dir(f.pluginLock), 0o755))
	return f
}

func (f fixture) simulator(enabled bool) *Simulator {
	return New(f.host, Options{
		Enabled: enabled, HookSource: f.hookSource, ProcDriver: f.procDriver,
		PluginLockPath: f.pluginLock, Events: f.events, Poll: time.Millisecond,
	})
}

func (f fixture) staged(rel string) string {
	return filepath.Join(procfshook.SourcePath(f.host.Root), rel)
}

func TestOffWithoutNICSlotsOrWithTheGateOff(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		enabled bool
		state   *agent.State
		reason  string
	}{
		{"gate off", false, nicNode(), "off: the NodeNetworkSurfaces feature gate is off"},
		{"GPU-only profile", true, &agent.State{}, "off: the profile declares no NIC slots"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			sim := f.simulator(tc.enabled)

			require.NoError(t, sim.Stage(t.Context(), tc.state))
			require.NoFileExists(t, procfshook.BinaryPath(f.host.Root), "without the binary the plugin injects nothing")
			require.NoFileExists(t, f.staged("rtc"))
			require.Equal(t, health.Probe{OK: true, Reason: tc.reason}, component(sim))
		})
	}
}

func TestServesANodeWithNICSlots(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	sim := f.simulator(true)
	// gpudriver's GPUs and migcaps' MIG table, staged beside the mirror.
	write(t, f.staged("nvidia/gpus/0008:06:00.0/information"), "GPU UUID: GPU-00000000-0000-0000-0000-000000000001\n")
	write(t, f.staged("nvidia-caps/mig-minors"), "gpu0/gi1/access 22\n")

	require.NoError(t, sim.Stage(t.Context(), nicNode()))
	require.Equal(t, health.OK(), component(sim))
	require.Equal(t, "hook v1", read(t, procfshook.BinaryPath(f.host.Root)))
	info, err := os.Stat(procfshook.BinaryPath(f.host.Root))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o755), info.Mode().Perm())
	require.Equal(t, "rtc_time\t: 12:00:00\n", read(t, f.staged("rtc")))
	require.Equal(t, "0 [Dummy]\n", read(t, f.staged("snd/cards")))
	require.FileExists(t, f.staged("nvidia/gpus/0008:06:00.0/information"))
	require.NoFileExists(t, f.staged("nvidia/version"), "the node's own nvidia/ is never mirrored")
	require.Equal(t, "gpu0/gi1/access 22\n", read(t, f.staged("nvidia-caps/mig-minors")), "nor its nvidia-caps/")
	require.FileExists(t, procfshook.ServingPath(f.host.Root))

	// The node drops an entry; the next pass drops it too and keeps the GPUs.
	require.NoError(t, os.Remove(filepath.Join(f.procDriver, "rtc")))
	require.NoError(t, sim.Stage(t.Context(), nicNode()))
	require.NoFileExists(t, f.staged("rtc"))
	require.FileExists(t, f.staged("nvidia/gpus/0008:06:00.0/information"))

	// A profile edit that drops the NIC slots withdraws the hook.
	require.NoError(t, sim.Stage(t.Context(), &agent.State{}))
	require.NoFileExists(t, procfshook.ServingPath(f.host.Root))
	require.NoFileExists(t, procfshook.BinaryPath(f.host.Root))
	require.NoFileExists(t, f.staged("snd/cards"))
	require.FileExists(t, f.staged("nvidia/gpus/0008:06:00.0/information"))
	require.FileExists(t, f.staged("nvidia-caps/mig-minors"), "the other simulators' entries stay")
}

// A node that stops serving while the NRI plugin runs withdraws the marker
// at once, so no new container gets the hook, and keeps the binary for the
// hooks already handed to the runtime.
func TestWithdrawingWhileThePluginRunsStopsNewHooks(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	sim := f.simulator(true)
	require.NoError(t, sim.Stage(t.Context(), nicNode()))
	require.NoError(t, staginggate.CreatePluginLock(f.pluginLock))
	plugin, err := staginggate.HoldPlugin(f.pluginLock)
	require.NoError(t, err)
	t.Cleanup(func() { _ = plugin.Close() })

	require.NoError(t, sim.Stage(t.Context(), &agent.State{}))
	require.NoFileExists(t, procfshook.ServingPath(f.host.Root))
	require.FileExists(t, procfshook.BinaryPath(f.host.Root))
}

func TestReportsAHookItCannotInstall(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	sim := f.simulator(true)
	require.NoError(t, os.Remove(f.hookSource))

	require.NoError(t, sim.Stage(t.Context(), nicNode()), "a missing hook never fails staging")
	report := component(sim)
	require.False(t, report.OK, "degraded")
	require.Contains(t, report.Reason, "hook not installed")
	require.NoError(t, sim.Stage(t.Context(), nicNode()))

	write(t, f.hookSource, "hook v1")
	require.NoError(t, sim.Stage(t.Context(), nicNode()))
	require.Equal(t, health.OK(), component(sim))
	require.Len(t, f.events.list(), 2, "one Event per change")
	require.Contains(t, f.events.list()[0], "Warning "+ReasonUnavailable)
	require.Equal(t, "Normal "+ReasonAvailable+": the procfs hook is installed", f.events.list()[1])
}

// The binary stays while an NRI plugin runs beside the agent: the plugin may
// have just injected it, and a hook the runtime cannot run fails the
// container.
func TestDiscardKeepsTheHookWhileThePluginRuns(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	sim := f.simulator(true)
	require.NoError(t, sim.Stage(t.Context(), nicNode()))
	require.NoError(t, staginggate.CreatePluginLock(f.pluginLock))
	plugin, err := staginggate.HoldPlugin(f.pluginLock)
	require.NoError(t, err)

	require.NoError(t, sim.Discard(t.Context()))
	require.FileExists(t, procfshook.BinaryPath(f.host.Root))
	require.FileExists(t, procfshook.ServingPath(f.host.Root), "the node keeps serving across an agent restart")
	require.NoFileExists(t, f.staged("rtc"))
	require.DirExists(t, procfshook.SourcePath(f.host.Root), "running containers have the directory bound")

	require.NoError(t, plugin.Close())
	require.NoError(t, sim.Discard(t.Context()))
	require.NoFileExists(t, procfshook.BinaryPath(f.host.Root))
	require.NoFileExists(t, procfshook.ServingPath(f.host.Root))
}

func TestReportsAHookThatTimedOut(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	sim := f.simulator(true)
	require.NoError(t, sim.Stage(t.Context(), nicNode()))
	reportPath := procfshook.ReportPath(f.host.Root)
	at := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	require.NoError(t, procfshook.WriteReport(reportPath, procfshook.Report{
		Time: at, Container: "c1", Outcome: procfshook.OutcomeTimedOut, Detail: "gave up after 2s",
	}))
	sim.readReport()
	sim.readReport()
	require.Equal(t, health.Probe{Reason: "timed out on container c1 at 2026-12-02T10:00:00Z: gave up after 2s"}, component(sim))
	require.Equal(t, []string{
		"Warning " + ReasonTimedOut + ": the procfs hook timed out on container c1 at 2026-12-02T10:00:00Z: gave up after 2s",
	}, f.events.list(), "one Event per run")

	require.NoError(t, procfshook.WriteReport(reportPath, procfshook.Report{
		Time: at.Add(time.Second), Container: "c2", Outcome: procfshook.OutcomeMounted,
	}))
	sim.readReport()
	require.Equal(t, health.OK(), component(sim), "a later run that mounts clears it")
}

// component is the procfs-hook entry the simulator put on its Board.
func component(sim *Simulator) health.Probe {
	var probe health.Probe
	sim.opts.Board.Merge(&probe)
	return probe.Components[name]
}

func write(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
}

func read(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(data)
}

type events struct {
	mu   sync.Mutex
	recs []string
}

func (e *events) Warning(reason, message string) { e.add("Warning", reason, message) }
func (e *events) Normal(reason, message string)  { e.add("Normal", reason, message) }

func (e *events) add(kind, reason, message string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.recs = append(e.recs, kind+" "+reason+": "+message)
}

func (e *events) list() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.recs...)
}
