// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package nri

import (
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/internal/rdmadev"
)

// With the agent's placeholder URL, the injection decision asks the agent
// for the names; without it, it asks no one.
func TestPluginAsksTheAgentForRDMAPlaceholders(t *testing.T) {
	t.Parallel()
	var got []string
	server := httptest.NewServer(rdmadev.PlaceholdersHandler(func(names []string) error {
		got = names
		return nil
	}))
	t.Cleanup(server.Close)

	cfg := DefaultConfig()
	require.Nil(t, NewPlugin(cfg).injectConfig(t.Context()).RDMAPlaceholders)
	cfg.AgentRDMAPlaceholdersURL = server.URL + rdmadev.PlaceholdersPath
	ask := NewPlugin(cfg).injectConfig(t.Context()).RDMAPlaceholders
	require.NotNil(t, ask)
	require.NoError(t, ask([]string{"umad0"}))
	require.Equal(t, []string{"umad0"}, got)
}
