// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"

	"github.com/urfave/cli/v3"
	"go.uber.org/zap"
	"k8s.io/component-base/featuregate"

	"github.com/NVIDIA/k8s-test-infra/internal/faultapi"
	"github.com/NVIDIA/k8s-test-infra/internal/features"
)

// agentMode is where the node agent runs. A mode changes defaults only, so
// every surface stays reachable through its own flag or feature gate.
type agentMode string

const (
	// modeNode runs the agent in a pod on a Kubernetes node, with the host's
	// filesystem mounted at /host.
	modeNode agentMode = "node"
	// modeStandalone runs the agent as a service on a host without
	// Kubernetes, in the host's own mount namespace.
	modeStandalone agentMode = "standalone"
)

// parseMode parses --mode.
func parseMode(s string) (agentMode, error) {
	switch m := agentMode(s); m {
	case modeNode, modeStandalone:
		return m, nil
	default:
		return "", fmt.Errorf("unknown --mode %q (node or standalone)", s)
	}
}

// configureGatesAndMode applies --feature-gates and then --mode, whose
// defaults may turn off a gate --feature-gates left alone, and returns the
// mode. It runs before anything reads a flag a mode defaults.
func configureGatesAndMode(cmd *cli.Command, log *zap.Logger) (agentMode, error) {
	if err := features.ConfigureFromCLI(cmd, log); err != nil {
		return "", err
	}

	m, err := parseMode(cmd.String("mode"))
	if err != nil {
		return "", err
	}

	if err := applyModeDefaults(cmd, m, features.DisableUnlessSet); err != nil {
		return "", err
	}

	return m, nil
}

// applyModeDefaults sets mode m's default on each flag the operator set
// neither on the command line nor through its environment variable, and turns
// off the gates m does without through disableGate, which leaves a gate set in
// --feature-gates alone. Node mode changes nothing.
func applyModeDefaults(cmd *cli.Command, m agentMode, disableGate func(featuregate.Feature) error) error {
	if m != modeStandalone {
		return nil
	}

	// The host is the agent's own root, no NFD reads the feature file, and
	// tests on the host change its GPUs through the fault API's socket.
	for _, d := range []struct{ flag, value string }{
		{"host-root", "/"},
		{"host-fs", "/"},
		{"nfd-features", "false"},
		{"api-socket", faultapi.DefaultSocket},
	} {
		if cmd.IsSet(d.flag) {
			continue
		}
		if err := cmd.Set(d.flag, d.value); err != nil {
			return fmt.Errorf("--mode=%s: default --%s to %q: %w", m, d.flag, d.value, err)
		}
	}

	if err := disableGate(features.NodeNetworkSurfaces); err != nil {
		return fmt.Errorf("--mode=%s: %w", m, err)
	}

	return nil
}
