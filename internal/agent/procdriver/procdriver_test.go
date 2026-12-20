// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package procdriver

import (
	"crypto/sha256"
	"fmt"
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
	return &agent.State{NetworkSurfaces: true, NICs: nicstate.NICs{Instances: []nicstate.Instance{{}}}}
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
	return must(New(f.host, Options{
		Enabled: enabled, HookSource: f.hookSource, ProcDriver: f.procDriver,
		PluginLockPath: f.pluginLock, Events: f.events, Board: health.NewBoard(),
		Poll: time.Millisecond,
	}))
}

func must(sim *Simulator, err error) *Simulator {
	if err != nil {
		panic(err)
	}
	return sim
}

// A simulator without a Board would leave /readyz without its component,
// and every test would still pass, so construction fails instead.
func TestABoardIsRequired(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	_, err := New(f.host, Options{HookSource: f.hookSource, ProcDriver: f.procDriver})
	require.ErrorContains(t, err, "Board is required")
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
	serving, err := procfshook.ReadServing(procfshook.ServingPath(f.host.Root))
	require.NoError(t, err)
	require.Equal(t, procfshook.Serving{Size: int64(len("hook v1")), SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte("hook v1")))}, serving,
		"the marker records the installed binary")

	// The node drops an entry; the next pass drops it too and keeps the GPUs.
	require.NoError(t, os.Remove(filepath.Join(f.procDriver, "rtc")))
	require.NoError(t, sim.Stage(t.Context(), nicNode()))
	require.NoFileExists(t, f.staged("rtc"))
	require.FileExists(t, f.staged("nvidia/gpus/0008:06:00.0/information"))

	// A profile edit that drops the NIC slots withdraws the hook.
	require.NoError(t, sim.Stage(t.Context(), &agent.State{}))
	require.NoFileExists(t, procfshook.ServingPath(f.host.Root))
	require.FileExists(t, procfshook.BinaryPath(f.host.Root), "the binary stays for hooks already handed to the runtime")
	require.NoFileExists(t, f.staged("snd/cards"))
	require.FileExists(t, f.staged("nvidia/gpus/0008:06:00.0/information"))
	require.FileExists(t, f.staged("nvidia-caps/mig-minors"), "the other simulators' entries stay")
}

// Without a named hook source, an unpacked release's hook under its payload
// root is the one installed.
func TestInstallsTheHookFromPayloadRoot(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.host.Payload = t.TempDir()
	write(t, filepath.Join(f.host.Payload, "usr/local/bin", procfshook.BinaryName), "payload hook")
	sim := must(New(f.host, Options{
		Enabled: true, ProcDriver: f.procDriver,
		PluginLockPath: f.pluginLock, Events: f.events, Board: health.NewBoard(),
		Poll: time.Millisecond,
	}))

	require.NoError(t, sim.Stage(t.Context(), nicNode()))

	require.Equal(t, health.OK(), component(sim))
	require.Equal(t, "payload hook", read(t, procfshook.BinaryPath(f.host.Root)))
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
	require.NoError(t, sim.Stage(t.Context(), nicNode()))
	require.FileExists(t, procfshook.ServingPath(f.host.Root))
	require.NoError(t, os.Remove(f.hookSource))

	require.NoError(t, sim.Stage(t.Context(), nicNode()), "a missing hook never fails staging")
	report := component(sim)
	require.False(t, report.OK, "degraded")
	require.Contains(t, report.Reason, "hook not installed")
	require.NoFileExists(t, procfshook.ServingPath(f.host.Root), "an earlier install is no longer injected, as the report says")
	require.NoError(t, sim.Stage(t.Context(), nicNode()))

	write(t, f.hookSource, "hook v1")
	require.NoError(t, sim.Stage(t.Context(), nicNode()))
	require.Equal(t, health.OK(), component(sim))
	require.FileExists(t, procfshook.ServingPath(f.host.Root))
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

	// Once the plugin stops, the marker goes, so a plugin that starts later
	// injects nothing. The binary stays: a container the plugin adjusted just
	// before it stopped may not have run its hook yet.
	require.NoError(t, plugin.Close())
	require.NoError(t, sim.Discard(t.Context()))
	require.NoFileExists(t, procfshook.ServingPath(f.host.Root))
	require.FileExists(t, procfshook.BinaryPath(f.host.Root))
}

// A run that leaves its container with the node's own /proc/driver degrades
// the component, with one Event per run, until a later run mounts.
func TestReportsAHookThatTimedOutOrSkipped(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		outcome procfshook.Outcome
		verb    string
		event   string
		detail  string
	}{
		{procfshook.OutcomeTimedOut, "timed out on", ReasonTimedOut, "gave up after 2s"},
		{procfshook.OutcomeSkipped, "skipped", ReasonSkipped, "openat2 is unavailable on this kernel; not resolving unsafely"},
	} {
		t.Run(string(tc.outcome), func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			sim := f.simulator(true)
			require.NoError(t, sim.Stage(t.Context(), nicNode()))
			reports := procfshook.ReportsPath(f.host.Root)
			at := time.Now().UTC().Add(time.Hour).Truncate(time.Second)

			require.NoError(t, procfshook.WriteReport(reports, procfshook.Report{
				Time: at, Container: "c1", Outcome: tc.outcome, Detail: tc.detail,
			}))
			sim.readReports()
			sim.readReports()
			reason := tc.verb + " container c1 at " + at.Format(time.RFC3339) + ": " + tc.detail
			require.Equal(t, health.Probe{Reason: reason}, component(sim))
			require.Equal(t, []string{"Warning " + tc.event + ": the procfs hook " + reason}, f.events.list(), "one Event per run")

			require.NoError(t, procfshook.WriteReport(reports, procfshook.Report{
				Time: at.Add(time.Second), Container: "c2", Outcome: procfshook.OutcomeMounted,
			}))
			sim.readReports()
			require.Equal(t, health.OK(), component(sim), "a later run that mounts clears it")
		})
	}
}

// A run from before the agent started was reported by the agent before it,
// even one that stopped without removing the report.
func TestIgnoresARunFromBeforeTheAgentStarted(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	reports := procfshook.ReportsPath(f.host.Root)
	require.NoError(t, procfshook.WriteReport(reports, procfshook.Report{
		Time: time.Now().Add(-time.Minute), Container: "c1", Outcome: procfshook.OutcomeTimedOut, Detail: "gave up after 2s",
	}))
	sim := f.simulator(true)
	require.NoError(t, sim.Stage(t.Context(), nicNode()))
	sim.readReports()
	require.Equal(t, health.OK(), component(sim))
	require.NotContains(t, f.events.list(), "Warning "+ReasonTimedOut)
	stored, err := procfshook.ReadReports(reports)
	require.NoError(t, err)
	require.Empty(t, stored, "the stale report is removed too")
}

// Runs that finish between two reads each get their Event, and the component
// follows the newest. An unreadable report is dropped, not met again.
func TestReportsEveryRunBetweenTwoReads(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	sim := f.simulator(true)
	require.NoError(t, sim.Stage(t.Context(), nicNode()))
	reports := procfshook.ReportsPath(f.host.Root)
	at := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	for i, r := range []procfshook.Report{
		{Time: at, Container: "c1", Outcome: procfshook.OutcomeSkipped, Detail: "no rootfs"},
		{Time: at.Add(time.Second), Container: "c2", Outcome: procfshook.OutcomeTimedOut, Detail: "gave up after 2s"},
		{Time: at.Add(2 * time.Second), Container: "c3", Outcome: procfshook.OutcomeMounted},
	} {
		require.NoError(t, procfshook.WriteReport(reports, r), i)
	}
	require.NoError(t, os.WriteFile(filepath.Join(reports, "0-1.json"), []byte("{"), 0o644))

	sim.readReports()
	require.Equal(t, []string{
		"Warning " + ReasonSkipped + ": the procfs hook skipped container c1 at " + at.Format(time.RFC3339) + ": no rootfs",
		"Warning " + ReasonTimedOut + ": the procfs hook timed out on container c2 at " + at.Add(time.Second).Format(time.RFC3339) + ": gave up after 2s",
	}, f.events.list())
	require.Equal(t, health.OK(), component(sim), "the newest run mounted")
	stored, err := procfshook.ReadReports(reports)
	require.NoError(t, err)
	require.Empty(t, stored, "every report is removed once recorded")

	// An older run whose report lands only now gets its Event, but the
	// component keeps following the newest run.
	require.NoError(t, procfshook.WriteReport(reports, procfshook.Report{
		Time: at.Add(time.Second / 2), Container: "c4", Outcome: procfshook.OutcomeSkipped, Detail: "no rootfs",
	}))
	sim.readReports()
	require.Len(t, f.events.list(), 3)
	require.Equal(t, health.OK(), component(sim), "an older run does not override the newest")
}

// A node that never installed the hook, such as a GPU-only one, has nothing
// to remove and does not ask the plugin.
func TestNothingToRemoveWhereNothingWasInstalled(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	sim := must(New(f.host, Options{
		HookSource: f.hookSource, ProcDriver: f.procDriver, Events: f.events, Board: health.NewBoard(),
		// A lock that cannot be probed: asking would fail.
		PluginLockPath: filepath.Join(f.hookSource, "not-a-directory", "lock"),
	}))
	require.NoError(t, sim.Stage(t.Context(), &agent.State{}))
	require.NoError(t, sim.Discard(t.Context()))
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
