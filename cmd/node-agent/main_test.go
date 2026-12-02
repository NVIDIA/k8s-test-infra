// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"
	"go.uber.org/zap"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/host"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/pcidomain"
	"github.com/NVIDIA/k8s-test-infra/internal/cri"
	"github.com/NVIDIA/k8s-test-infra/internal/cri/containerd"
	"github.com/NVIDIA/k8s-test-infra/internal/health"
)

// parseStart parses args through the real start command and returns the
// runtime options they produce, without starting the agent.
func parseStart(t *testing.T, args ...string) (string, cri.RuntimeOptions, error) {
	t.Helper()

	var (
		name string
		opts cri.RuntimeOptions
	)

	command := newCLI()
	command.Commands[0].Action = func(_ context.Context, cmd *cli.Command) error {
		var err error
		name, opts, err = runtimeOptions(cmd)

		return err
	}

	err := command.Run(t.Context(), append([]string{"node-agent", "start"}, args...))

	return name, opts, err
}

func TestContainerRuntimeIsLeftAloneByDefault(t *testing.T) {
	name, _, err := parseStart(t)

	require.NoError(t, err)
	require.Empty(t, name, "the chart turns the setup on; the binary alone leaves the runtime alone")
}

func TestContainerRuntimeFlags(t *testing.T) {
	name, opts, err := parseStart(t,
		"--container-runtime=containerd",
		"--container-runtime-restart=none",
		"--container-runtime-config=/etc/containerd/config.toml",
		"--container-runtime-config-dir=/etc/containerd/config.d",
		"--container-runtime-systemd-unit=containerd.service",
		"--container-runtime-nri-socket=/var/run/nri/nri.sock",
		"--host-fs=/hostfs",
	)

	require.NoError(t, err)
	require.Equal(t, "containerd", name)
	require.Equal(t, cri.RestartNone, opts.RestartMode)
	require.Equal(t, "/etc/containerd/config.toml", opts.ConfigPath)
	require.Equal(t, "/etc/containerd/config.d", opts.ConfigDir)
	require.Equal(t, "containerd.service", opts.Unit)
	require.Equal(t, "/var/run/nri/nri.sock", opts.NRISocket)
	require.Equal(t, "/hostfs", opts.Chroot.Root)
	require.Equal(t, filepath.Join(cri.DefaultToolkitSource, "nvidia-ctk"), opts.NvidiaCTK, "the image's own nvidia-ctk")
}

func TestContainerRuntimeEnvironment(t *testing.T) {
	t.Setenv("MOKKA_AGENT_CONTAINER_RUNTIME", "containerd")
	t.Setenv("MOKKA_AGENT_CONTAINER_RUNTIME_CONFIG", "/etc/containerd/custom.toml")

	name, opts, err := parseStart(t)

	require.NoError(t, err)
	require.Equal(t, "containerd", name)
	require.Equal(t, "/etc/containerd/custom.toml", opts.ConfigPath)
	require.Equal(t, cri.RestartSystemd, opts.RestartMode)
}

func TestContainerRuntimeRejects(t *testing.T) {
	for name, args := range map[string][]string{
		"unknown restart mode": {"--container-runtime=containerd", "--container-runtime-restart=kill"},
		"relative path":        {"--container-runtime=containerd", "--container-runtime-config=etc/containerd/config.toml"},
		"relative NRI socket":  {"--container-runtime=containerd", "--container-runtime-nri-socket=nri.sock"},
		"relative host root":   {"--container-runtime=containerd", "--host-fs=hostfs"},
		"no host root":         {"--container-runtime=containerd", "--host-fs="},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := parseStart(t, args...)

			require.Error(t, err)
		})
	}
}

func TestStartContainerRuntimeRestartMode(t *testing.T) {
	// Verify the combination is checked even before initializing the source.
	t.Setenv("NODE_NAME", "")
	const missingNodeName = "control-plane mode requires NODE_NAME"

	for _, tc := range []struct {
		name    string
		args    []string
		wantErr string
	}{
		{
			name:    "control-plane rejects containerd without a managed restart",
			args:    []string{"--config-source=control-plane", "--container-runtime=containerd", "--container-runtime-restart=none"},
			wantErr: "--container-runtime-restart=none is not supported with --config-source=control-plane and --container-runtime=containerd",
		},
		{
			name:    "control-plane accepts containerd with a managed restart",
			args:    []string{"--config-source=control-plane", "--container-runtime=containerd", "--container-runtime-restart=systemd"},
			wantErr: missingNodeName,
		},
		{
			name:    "control-plane accepts no runtime setup",
			args:    []string{"--config-source=control-plane", "--container-runtime=", "--container-runtime-restart=none"},
			wantErr: missingNodeName,
		},
		{
			name:    "file accepts containerd without a managed restart",
			args:    []string{"--config-source=file", "--container-runtime=containerd", "--container-runtime-restart=none", "--config="},
			wantErr: "--config is required in file mode",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			overrides := filepath.Join(root, "config", "overrides.yaml")
			require.NoError(t, os.Mkdir(filepath.Dir(overrides), 0o700))
			require.NoError(t, os.WriteFile(overrides, []byte("previous overrides"), 0o600))

			args := append([]string{"node-agent", "start", "--host-root=" + root}, tc.args...)
			require.ErrorContains(t, newCLI().Run(t.Context(), args), tc.wantErr)
			require.FileExists(t, overrides, "startup must fail before resetting runtime overrides")
		})
	}
}

func TestStartNUMASimulationMode(t *testing.T) {
	t.Setenv("NODE_NAME", "")
	for _, tc := range []struct {
		name    string
		mode    string
		env     string
		flags   []string
		wantErr string
	}{
		{
			name: "control-plane rejects NUMA flag",
			mode: "control-plane", env: "false", flags: []string{"--numa-simulation"},
			wantErr: "--numa-simulation is not supported with --config-source=control-plane",
		},
		{
			name: "control-plane rejects NUMA environment",
			mode: "control-plane", env: "true",
			wantErr: "--numa-simulation is not supported with --config-source=control-plane",
		},
		{
			name: "control-plane accepts NUMA disabled",
			mode: "control-plane", env: "false",
			wantErr: "control-plane mode requires NODE_NAME",
		},
		{
			name: "file accepts NUMA enabled",
			mode: "file", env: "true", flags: []string{"--config="},
			wantErr: "--config is required in file mode",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("MOKKA_NUMA_SIMULATION", tc.env)
			root := t.TempDir()
			overrides := filepath.Join(root, "config", "overrides.yaml")
			require.NoError(t, os.Mkdir(filepath.Dir(overrides), 0o700))
			require.NoError(t, os.WriteFile(overrides, []byte("previous overrides"), 0o600))

			args := append([]string{"node-agent", "start", "--host-root=" + root, "--config-source=" + tc.mode}, tc.flags...)
			require.ErrorContains(t, newCLI().Run(t.Context(), args), tc.wantErr)
			require.FileExists(t, overrides, "startup must fail before resetting runtime overrides")
		})
	}
}

func TestFileModeNUMA(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		mode     string
		enabled  string
		wantSims int
	}{
		{mode: "file", enabled: "true", wantSims: 1},
		// File mode needs the simulator even when disabled to restore prior setup.
		{mode: "file", enabled: "false", wantSims: 1},
		// Delivery must not run file-mode NUMA reconcile or teardown.
		{mode: "control-plane", enabled: "false"},
	} {
		t.Run(tc.mode+"/enabled="+tc.enabled, func(t *testing.T) {
			t.Parallel()
			h := host.New(t.TempDir())
			command := newCLI()
			command.Commands[0].Action = func(_ context.Context, cmd *cli.Command) error {
				simulators, err := fileModeNUMA(cmd, h)
				require.NoError(t, err)
				require.Len(t, simulators, tc.wantSims)
				return nil
			}
			require.NoError(t, command.Run(t.Context(), []string{"node-agent", "start", "--config-source=" + tc.mode, "--numa-simulation=" + tc.enabled}))
		})
	}
}

func TestNewRuntime(t *testing.T) {
	rt, err := newRuntime("containerd", cri.RuntimeOptions{})
	require.NoError(t, err)
	require.IsType(t, &containerd.Runtime{}, rt)

	_, err = newRuntime("cri-o", cri.RuntimeOptions{})
	require.ErrorContains(t, err, "containerd", "the error lists what is supported")
}

// After the first reconcile, /readyz lists the components the agent's own
// enrichers report, gate on or off: pci-domains, off with the reason where the
// move doesn't apply, and rdma-source, which is never off and names the path.
// A component that drops out of the wiring fails here.
func TestReadyzListsTheComponentsAfterTheFirstReconcile(t *testing.T) {
	for _, tc := range []struct {
		name             string
		gate, declared   bool
		domains, rdmaSrc string
	}{
		{"gate off", false, true, "off: " + pcidomain.OffGate, agent.RDMASourceLegacy},
		{"GPU-only", true, false, "off: " + pcidomain.OffNoSlots, agent.RDMASourceLegacy},
		{"NIC slots", true, true, "every declared PCI domain renders as declared", agent.RDMASourceNICSlots},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := host.New(t.TempDir())
			a := agent.New(agent.Config{
				Enrichers: nodeEnrichers(h, pcidomain.Options{NetworkSurfaces: tc.gate}, true, false),
				Source:    &oneState{state: &agent.State{NICsDeclared: tc.declared}},
				Log:       zap.NewNop(),
			})
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() { done <- a.Run(ctx) }()
			require.Eventually(t, func() bool { return a.Started().OK }, 5*time.Second, time.Millisecond, "the first reconcile")
			require.Equal(t, map[string]health.Probe{
				agent.PCIDomainsComponent: {OK: true, Reason: tc.domains},
				agent.RDMASourceComponent: {OK: true, Reason: tc.rdmaSrc},
			}, a.Readiness().Components)
			cancel()
			require.NoError(t, <-done)
		})
	}
}

// oneState is a StateSource that sends one State and then nothing.
type oneState struct{ state *agent.State }

func (s *oneState) Watch(context.Context) <-chan agent.Update {
	ch := make(chan agent.Update, 1)
	ch <- agent.Update{State: s.state, At: time.Now()}
	return ch
}

func (s *oneState) Close() error { return nil }

// The procfs hook and the sys overlay, the fail-open surfaces failOpenSurfaces
// builds, list their components on the Board after the first reconcile, with
// the gate on or off. A surface left without the Board would drop out of
// /readyz unnoticed.
func TestProcfsHookAndSysOverlayAreOnTheBoard(t *testing.T) {
	for _, on := range []bool{true, false} {
		board := health.NewBoard()
		h := host.New(t.TempDir())
		surfaces, err := failOpenSurfaces(h, board, surfaceOptions{Enabled: on})
		require.NoError(t, err)
		state := &agent.State{}
		for _, sim := range surfaces {
			require.NoError(t, sim.Stage(t.Context(), state))
			if app, ok := sim.(agent.Applier); ok {
				require.NoError(t, app.Apply(t.Context(), state))
			}
		}
		var probe health.Probe
		board.Merge(&probe)
		listed := make([]string, 0, len(probe.Components))
		for name, c := range probe.Components {
			require.True(t, c.OK, "%s with the gate %v: %s", name, on, c.Reason)
			listed = append(listed, name)
		}
		require.ElementsMatch(t, []string{"procfs-hook", "sys-overlay"}, listed, "gate on: %v", on)
	}
}

// A placeholder listener that can't start fails open: it is reported on the
// board, and the agent keeps running.
func TestServePlaceholdersFailsOpen(t *testing.T) {
	board := health.NewBoard()
	servePlaceholders(t.Context(), "0.0.0.0:1", func([]string) error { return nil }, board)
	var p health.Probe
	board.Merge(&p)
	require.Contains(t, p.Components, rdmaPlaceholdersComponent)
	require.False(t, p.Components[rdmaPlaceholdersComponent].OK)
}
