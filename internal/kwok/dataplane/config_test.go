// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package dataplane

import (
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestConfigValidate(t *testing.T) {
	t.Parallel()

	valid := DefaultConfig()
	valid.Shard = "replica-0"
	require.NoError(t, valid.validate())

	for name, mutate := range map[string]func(*Config){
		"no endpoint":        func(c *Config) { c.ControlPlaneURL = "" },
		"invalid endpoint":   func(c *Config) { c.ControlPlaneURL = "file:///rack" },
		"empty batch":        func(c *Config) { c.Batch.Size = 0 },
		"oversized batch":    func(c *Config) { c.Batch.Size = 101 },
		"empty batch window": func(c *Config) { c.Batch.Window = 0 },
		"no workers":         func(c *Config) { c.Batch.MaxInFlight = 0 },
		"empty shard":        func(c *Config) { c.Shard = "" },
		"invalid shard":      func(c *Config) { c.Shard = "bad/name" },
		"zero QPS":           func(c *Config) { c.Kubernetes.QPS = 0 },
		"NaN QPS":            func(c *Config) { c.Kubernetes.QPS = math.NaN() },
		"zero burst":         func(c *Config) { c.Kubernetes.Burst = 0 },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cfg := valid
			mutate(&cfg)
			require.Error(t, cfg.validate())
		})
	}
}

func TestRESTConfigUsesExplicitKubeconfig(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "kubeconfig")
	const contents = `apiVersion: v1
kind: Config
clusters:
- name: test
  cluster:
    server: https://test.invalid:6443
contexts:
- name: test
  context:
    cluster: test
current-context: test
`
	require.NoError(t, os.WriteFile(path, []byte(contents), 0o600))

	cfg, err := (KubernetesConfig{Kubeconfig: path, QPS: 12.5, Burst: 23}).restConfig()
	require.NoError(t, err)
	require.Equal(t, "https://test.invalid:6443", cfg.Host)
	require.InDelta(t, 12.5, cfg.QPS, 0.001)
	require.Equal(t, 23, cfg.Burst)
	require.Equal(t, FieldManager, cfg.UserAgent)
}
