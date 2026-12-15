// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"
	"k8s.io/component-base/featuregate"

	"github.com/NVIDIA/k8s-test-infra/internal/features"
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
// there.
func TestModeStandaloneDefaults(t *testing.T) {
	t.Parallel()

	cmd, disabled := startMode(t, "--mode=standalone")

	require.Equal(t, "/", cmd.String("host-root"))
	require.Equal(t, "/", cmd.String("host-fs"))
	require.False(t, cmd.Bool("nfd-features"))
	require.Equal(t, []featuregate.Feature{features.NodeNetworkSurfaces}, disabled)
}

// The mode changes defaults only: a flag the operator sets wins.
func TestModeKeepsExplicitFlags(t *testing.T) {
	t.Parallel()

	cmd, _ := startMode(t, "--mode=standalone", "--host-root=/srv", "--nfd-features")

	require.Equal(t, "/srv", cmd.String("host-root"))
	require.True(t, cmd.Bool("nfd-features"))
}

// A flag's environment variable sets it as the flag does, so the mode keeps
// what a systemd unit's EnvironmentFile passes.
func TestModeKeepsEnv(t *testing.T) {
	t.Setenv("MOKKA_AGENT_HOST_ROOT", "/x")

	cmd, _ := startMode(t, "--mode=standalone")

	require.Equal(t, "/x", cmd.String("host-root"))
}

// Node mode, the default, keeps every current default and every gate.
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

func TestParseModeRejectsUnknown(t *testing.T) {
	t.Parallel()

	_, err := parseMode("vm-guest")

	require.EqualError(t, err, `unknown --mode "vm-guest" (node or standalone)`)
}
