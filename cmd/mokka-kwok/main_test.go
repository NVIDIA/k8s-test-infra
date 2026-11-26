// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package main

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"

	"github.com/NVIDIA/k8s-test-infra/internal/kwok/dataplane"
)

// TestConfigFromFlags pins the flag-to-Config wiring. The Action is swapped
// so the test only resolves flags and does not contact a cluster.
func TestConfigFromFlags(t *testing.T) {
	t.Parallel()

	defaults := dataplane.DefaultConfig()
	defaults.Shard = "replica-0"
	for _, tc := range []struct {
		name string
		args []string
		want dataplane.Config
	}{
		{
			name: "defaults align with the data plane defaults",
			args: []string{"data-plane", "--shard-name=replica-0"},
			want: defaults,
		},
		{
			name: "all config flags overridden",
			args: []string{
				"data-plane",
				"--shard-name=replica-0",
				"--kubeconfig=/tmp/kwok.kubeconfig",
				"--kube-api-qps=12.5",
				"--kube-api-burst=23",
				"--control-plane-url=http://cp:8080/",
				"--batch-size=4",
				"--batch-window=3s",
				"--max-in-flight=5",
			},
			want: dataplane.Config{
				DriverNamespace: defaults.DriverNamespace,
				Features:        defaults.Features,
				Shard:           "replica-0",
				ControlPlaneURL: "http://cp:8080/",
				Batch:           dataplane.BatchConfig{Size: 4, Window: 3 * time.Second, MaxInFlight: 5},
				Kubernetes: dataplane.KubernetesConfig{
					Kubeconfig: "/tmp/kwok.kubeconfig",
					QPS:        12.5,
					Burst:      23,
				},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var got dataplane.Config
			app := newCLI()
			app.Commands[0].Action = func(_ context.Context, cmd *cli.Command) error {
				got = configFrom(cmd)
				return nil
			}

			require.NoError(t, app.Run(t.Context(), append([]string{"mokka-kwok"}, tc.args...)))
			require.Equal(t, tc.want, got)
		})
	}
}

func TestCommandRejectsBadInput(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{
		nil,
		{"data-plane", "--shard-name=replica-0", "extra"},
		{"data-plane", "--shard-name=replica-0", "--listen-addr=bad"},
		{"data-plane", "--shard-name=replica-0", "--log-level=noisy"},
		{"data-plane", "--shard-name=replica-0", "--log-format=text"},
	} {
		require.Error(t, newCLI().Run(t.Context(), append([]string{"mokka-kwok"}, args...)), "args %v", args)
	}
}

func TestLoggingFlagsReadEnvironment(t *testing.T) {
	t.Setenv("MOKKA_LOG_LEVEL", "invalid-level")
	args := []string{"mokka-kwok", "data-plane", "--shard-name=replica-0", "--log-level=warn"}
	require.ErrorContains(t, newCLI().Run(t.Context(), args[:3]), "unknown log level")

	t.Setenv("MOKKA_LOG_FORMAT", "invalid-format")
	require.ErrorContains(t, newCLI().Run(t.Context(), args), "unknown log format")
}
