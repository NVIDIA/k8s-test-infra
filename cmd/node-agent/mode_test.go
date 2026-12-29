// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"
	"k8s.io/component-base/featuregate"

	"github.com/NVIDIA/k8s-test-infra/internal/agent/host"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/pcibus"
	"github.com/NVIDIA/k8s-test-infra/internal/features"
	"github.com/NVIDIA/k8s-test-infra/internal/health"
)

// startMode parses args through the real start command and applies the mode's
// defaults, recording the gates the mode turns off instead of changing the
// process's gates. It returns the command and those gates, without starting
// the agent.
func startMode(t *testing.T, args ...string) (*cli.Command, []featuregate.Feature) {
	t.Helper()

	var (
		got      *cli.Command
		disabled []featuregate.Feature
	)

	err := startWith(t, func(_ context.Context, cmd *cli.Command) error {
		m, err := parseMode(cmd.String("mode"))
		if err != nil {
			return err
		}
		got = cmd

		return applyModeDefaults(cmd, m, func(f featuregate.Feature) error {
			disabled = append(disabled, f)

			return nil
		})
	}, append([]string{"--config=p.yaml"}, args...)...)
	require.NoError(t, err)

	return got, disabled
}

// A host without Kubernetes is its own root, and no NFD reads the feature file
// there. The fault API serves on the host's Unix socket.
func TestModeStandaloneDefaults(t *testing.T) {
	t.Parallel()

	cmd, disabled := startMode(t, "--mode=standalone")

	require.Equal(t, "/", cmd.String("host-root"))
	require.Equal(t, "/", cmd.String("host-fs"))
	require.False(t, cmd.Bool("nfd-features"))
	require.Equal(t, "/run/mokka/api.sock", cmd.String("api-socket"))
	require.Equal(t, []featuregate.Feature{features.NodeNetworkSurfaces}, disabled)
}

// The mode changes defaults only: a flag the operator sets wins, even set
// empty, which is how a standalone host turns the fault API's socket off.
func TestModeKeepsExplicitFlags(t *testing.T) {
	t.Parallel()

	cmd, _ := startMode(t, "--mode=standalone", "--host-root=/srv", "--nfd-features", "--api-socket=")

	require.Equal(t, "/srv", cmd.String("host-root"))
	require.True(t, cmd.Bool("nfd-features"))
	require.Empty(t, cmd.String("api-socket"))
}

// A flag's environment variable sets it as the flag does, so the mode keeps
// what a systemd unit's EnvironmentFile passes.
func TestModeKeepsEnv(t *testing.T) {
	t.Setenv("MOKKA_AGENT_HOST_ROOT", "/x")

	cmd, _ := startMode(t, "--mode=standalone")

	require.Equal(t, "/x", cmd.String("host-root"))
}

// A blank MOKKA_AGENT_API_SOCKET= in the unit's EnvironmentFile turns the
// fault API's socket off, as --api-socket="" does: the empty value counts as
// set, so the mode keeps it. Not parallel: it sets the environment.
func TestModeKeepsEmptyAPISocketEnv(t *testing.T) {
	t.Setenv("MOKKA_AGENT_API_SOCKET", "")

	cmd, _ := startMode(t, "--mode=standalone")

	require.Empty(t, cmd.String("api-socket"))
}

// Node mode, the default, keeps every current default and every gate, and
// opens no fault API listener in the pod.
func TestModeNodeUnchanged(t *testing.T) {
	t.Parallel()

	for name, args := range map[string][]string{
		"explicit": {"--mode=node"},
		"default":  nil,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cmd, disabled := startMode(t, args...)

			require.Equal(t, "/host", cmd.String("host-root"))
			require.Equal(t, "/host", cmd.String("host-fs"))
			require.True(t, cmd.Bool("nfd-features"))
			require.Empty(t, cmd.String("api-socket"))
			require.Empty(t, disabled)
		})
	}
}

// The mode and the NFD feature file are set through the environment too, the
// way a systemd unit's EnvironmentFile passes them.
func TestModeFromEnv(t *testing.T) {
	t.Setenv("MOKKA_AGENT_MODE", "standalone")
	t.Setenv("MOKKA_AGENT_NFD_FEATURES", "true")

	cmd, disabled := startMode(t)

	require.Equal(t, "/", cmd.String("host-root"))
	require.True(t, cmd.Bool("nfd-features"))
	require.Equal(t, []featuregate.Feature{features.NodeNetworkSurfaces}, disabled)
}

// --nfd-features reaches the pcibus simulator the agent builds: standalone
// writes no NFD feature file unless the flag is set, and node mode writes it.
func TestBuildSimulatorsWiresNFDFeatures(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		args  []string
		write bool
	}{
		{name: "standalone", args: []string{"--mode=standalone"}, write: false},
		{name: "standalone with --nfd-features", args: []string{"--mode=standalone", "--nfd-features"}, write: true},
		{name: "node", args: []string{"--mode=node"}, write: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cmd, _ := startMode(t, tc.args...)
			h := host.New(t.TempDir())
			sims, err := buildSimulators(cmd, h, health.NewBoard(), simulatorDeps{})
			require.NoError(t, err)

			var pci *pcibus.Simulator
			for _, sim := range sims {
				if p, ok := sim.(*pcibus.Simulator); ok {
					pci = p
				}
			}
			require.NotNil(t, pci, "the agent builds a pcibus simulator")
			require.NoError(t, pci.Apply(t.Context(), nil))

			file := h.EtcPath("kubernetes/node-feature-discovery/features.d/nvml-mock.features")
			if tc.write {
				require.FileExists(t, file)
			} else {
				require.NoFileExists(t, file)
			}
		})
	}
}

func TestParseModeRejectsUnknown(t *testing.T) {
	t.Parallel()

	_, err := parseMode("vm-guest")

	require.EqualError(t, err, `unknown --mode "vm-guest" (node or standalone)`)
}
