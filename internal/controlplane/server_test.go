// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package controlplane_test

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/NVIDIA/k8s-test-infra/internal/controlplane"
	"github.com/NVIDIA/k8s-test-infra/internal/controlplane/controller"
	"github.com/NVIDIA/k8s-test-infra/internal/health"
	"github.com/stretchr/testify/require"
)

// testReplica answers as the functions it holds. A probe test leaves states
// nil: it never asks for rack states.
type testReplica struct {
	ready  func() bool
	states func(context.Context, []controller.RackStateRequest) ([]controller.RackStateResult, error)
}

func (r testReplica) Ready() bool { return r.ready() }

func (r testReplica) RackStates(
	ctx context.Context,
	requests []controller.RackStateRequest,
) ([]controller.RackStateResult, error) {
	return r.states(ctx, requests)
}

func TestHealthEndpoints(t *testing.T) {
	cfg := controlplane.DefaultConfig()

	ts := httptest.NewServer(controlplane.NewRouter(cfg.Server, testReplica{ready: func() bool { return true }}))
	t.Cleanup(ts.Close)

	for _, path := range []string{"/healthz", "/readyz"} {
		t.Run(path, func(t *testing.T) {
			resp, err := http.Get(ts.URL + path)
			require.NoError(t, err)
			t.Cleanup(func() { _ = resp.Body.Close() })

			require.Equal(t, http.StatusOK, resp.StatusCode)
			var probe health.Probe
			require.NoError(t, json.NewDecoder(resp.Body).Decode(&probe))
			require.True(t, probe.OK)
		})
	}
}

func TestReadinessWaitsForController(t *testing.T) {
	cfg := controlplane.DefaultConfig()
	ready := false
	router := controlplane.NewRouter(cfg.Server, testReplica{ready: func() bool { return ready }})

	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	require.Equal(t, http.StatusServiceUnavailable, response.Code)

	ready = true
	response = httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	require.Equal(t, http.StatusOK, response.Code)
}

// TestServerShutdownOnContextCancel exercises the full Run/Serve/Shutdown
// lifecycle: bind a real listener, cancel the context, and confirm the server
// drains within its ShutdownTimeout without returning an error.
func TestServerShutdownOnContextCancel(t *testing.T) {
	cfg := controlplane.DefaultConfig()
	cfg.Server.ShutdownTimeout = 500 * time.Millisecond

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	server := controlplane.NewServer(cfg.Server, http.NotFoundHandler())

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- server.RunListener(ctx, listener) }()

	cancel()

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("server did not shut down within 2s of context cancellation")
	}
}
