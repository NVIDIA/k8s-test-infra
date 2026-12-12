//go:build e2e

// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package helm

import (
	"context"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/runner"
)

func TestBaseUsesDefaultKubeconfigWhenUnset(t *testing.T) {
	args := New("kind-nvml-mock-e2e").base()
	require.NotContains(t, args, "--kubeconfig",
		"did not expect --kubeconfig when Helm should use the default kubeconfig")
}

func TestBaseTargetsKubeContext(t *testing.T) {
	args := New("kind-nvml-mock-e2e").base()
	require.Equal(t, []string{"--kube-context", "kind-nvml-mock-e2e"}, args,
		"expected Helm kube context args")
}

func TestRunPinsChartVersionOnlyWhenSet(t *testing.T) {
	for _, tc := range []struct {
		name        string
		version     string
		wantVersion bool
	}{
		{name: "pinned chart", version: "0.19.0", wantVersion: true},
		{name: "unpinned chart", version: "", wantVersion: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oldRunCommand := runCommand
			t.Cleanup(func() { runCommand = oldRunCommand })

			var args []string
			runCommand = func(_ context.Context, _ string, a ...string) (runner.Result, error) {
				args = a
				return runner.Result{}, nil
			}

			err := New("kind-nvml-mock-e2e").Install(t.Context(), Release{
				Name:    "nfd",
				Chart:   "nfd/node-feature-discovery",
				Version: tc.version,
			})
			require.NoError(t, err, "expected helm install to succeed")

			flag := -1
			for i, arg := range args {
				if arg == "--version" {
					flag = i
					break
				}
			}

			if !tc.wantVersion {
				require.Equal(t, -1, flag,
					"expected no --version for a release without a pinned version, got %#v", args)
				return
			}
			require.NotEqual(t, -1, flag, "expected --version in the helm argv, got %#v", args)
			require.Less(t, flag+1, len(args), "--version has no value, got %#v", args)
			require.Equal(t, tc.version, args[flag+1],
				"expected --version to be followed by %q, got %#v", tc.version, args)
		})
	}
}

func TestRunHidesReleaseOutputWhenRequested(t *testing.T) {
	oldRunCommand := runCommand
	oldRunQuietCommand := runQuietCommand
	t.Cleanup(func() {
		runCommand = oldRunCommand
		runQuietCommand = oldRunQuietCommand
	})

	var loudRuns, quietRuns int
	runCommand = func(context.Context, string, ...string) (runner.Result, error) {
		loudRuns++
		return runner.Result{}, nil
	}
	runQuietCommand = func(context.Context, string, ...string) (runner.Result, error) {
		quietRuns++
		return runner.Result{}, nil
	}

	err := New("kind-nvml-mock-e2e").UpgradeInstall(t.Context(), Release{
		Name:       "nvml-mock",
		Chart:      "chart",
		HideOutput: true,
	})
	require.NoError(t, err, "expected quiet helm release to succeed")
	require.Zero(t, loudRuns, "expected quiet release not to use loud runner")
	require.Equal(t, 1, quietRuns, "expected quiet release to use quiet runner once")
}

func TestUserValuesReadsTheReleaseValuesAsYAML(t *testing.T) {
	oldRunQuietCommand := runQuietCommand
	t.Cleanup(func() { runQuietCommand = oldRunQuietCommand })

	var args []string
	runQuietCommand = func(_ context.Context, _ string, a ...string) (runner.Result, error) {
		args = a
		return runner.Result{Stdout: "gpu:\n  profile: gb300\n"}, nil
	}

	values, err := New("kind-nvml-mock-e2e").UserValues(t.Context(), "nvml-mock", "mokka")
	require.NoError(t, err)
	require.Equal(t, "gpu:\n  profile: gb300\n", string(values))
	require.Equal(t, []string{
		"--kube-context", "kind-nvml-mock-e2e",
		"get", "values", "nvml-mock", "--output", "yaml", "--namespace", "mokka",
	}, args)

	_, err = New("").UserValues(t.Context(), "nvml-mock", "")
	require.NoError(t, err)
	require.Equal(t, []string{"get", "values", "nvml-mock", "--output", "yaml"}, args,
		"no namespace flag without a namespace")
}

func TestRunResetsValuesOnlyWhenRequested(t *testing.T) {
	for _, reset := range []bool{true, false} {
		oldRunCommand := runCommand
		var args []string
		runCommand = func(_ context.Context, _ string, a ...string) (runner.Result, error) {
			args = a
			return runner.Result{}, nil
		}
		err := New("kind-nvml-mock-e2e").UpgradeInstall(t.Context(), Release{
			Name: "nvml-mock", Chart: "./chart", ResetValues: reset, ValuesFiles: []string{"v.json"},
		})
		runCommand = oldRunCommand
		require.NoError(t, err)
		require.Equal(t, reset, slices.Contains(args, "--reset-values"), "ResetValues %v: %#v", reset, args)
		require.NotContains(t, args, "--reuse-values")
	}
}
