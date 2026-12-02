// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package ib

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/fabricmanager"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/host"
	"github.com/NVIDIA/k8s-test-infra/internal/ib/protocol"
)

type deliveryRequest struct {
	state  *agent.State
	result chan error
}

type testDelivery chan deliveryRequest

func (d testDelivery) Run(ctx context.Context, _ <-chan struct{}, apply agent.DeliveryReconcile) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case req := <-d:
			req.result <- apply(ctx, req.state, func() error { return nil })
		}
	}
}

func startTestDelivery(t *testing.T, sims ...agent.Simulator) func(*agent.State) error {
	t.Helper()
	source := make(testDelivery)
	a := agent.New(agent.Config{Simulators: sims, Delivery: source, Log: zap.NewNop()})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Error("agent did not stop")
		}
	})
	return func(state *agent.State) error {
		t.Helper()
		result := make(chan error, 1)
		source <- deliveryRequest{state: state, result: result}
		select {
		case err := <-result:
			return err
		case <-time.After(10 * time.Second):
			t.Fatal("delivery did not return after bounded listener failure")
			return nil
		}
	}
}

func TestDeliveryWaitsForCurrentIBListener(t *testing.T) {
	for _, reload := range []bool{false, true} {
		name := "initial bind"
		if reload {
			name = "shape change"
		}
		t.Run(name, func(t *testing.T) {
			isolateSources(t)
			socket := socketPathFor(t)
			s := New(newTestHost(t), Options{Mode: ModeFull, SocketPath: socket})
			apply := startTestDelivery(t, s)
			shape := testNetwork()
			if reload {
				require.NoError(t, apply(testState(shape)))
				requireDialable(t, socket)
				// The old listener is still serving, but cannot satisfy the new shape.
				require.NoError(t, os.Rename(socket, socket+".old"))
			}
			// A non-empty directory cannot be removed by Listen or the old listener's Close.
			require.NoError(t, os.Mkdir(socket, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(socket, "occupant"), []byte("x"), 0o644))
			shape.HCACount = 4
			state := testState(shape)
			require.ErrorIs(t, apply(state), context.DeadlineExceeded, "delivery must not complete with the offered listener blocked")
			require.False(t, s.Ready())

			require.NoError(t, os.RemoveAll(socket))
			require.NoError(t, apply(state), "the same offer must complete once the listener can start")
			requireIBPort(t, socket, "mlx5_3")
		})
	}
}

func TestDeliveryDoesNotWaitForOptionalIBOrFabricManager(t *testing.T) {
	for _, tc := range []struct {
		mode  Mode
		shape agent.NetworkShape
	}{
		{ModeOff, testNetwork()},
		{ModeSysfs, testNetwork()},
		{ModeFull, agent.NetworkShape{}},
	} {
		t.Run(string(tc.mode), func(t *testing.T) {
			isolateSources(t)
			h := newTestHost(t)
			socket := socketPathFor(t)
			s := New(h, Options{Mode: tc.mode, SocketPath: socket})
			fm := fabricmanager.New(h, fabricmanager.Options{InitDelay: time.Minute})
			state := testState(tc.shape)
			state.Fabric.ManagerStateDir = "/fabricmanager"
			require.NoError(t, startTestDelivery(t, s, fm)(state))
			require.False(t, fm.Ready(), "delivery must not wait for intentional fabricmanager initialization")
			require.NoFileExists(t, socket)
		})
	}
}

func TestDeliveryWithdrawsPersistedIBOnColdStart(t *testing.T) {
	isolateSources(t)
	seedImageSources(t)
	// Use a short host prefix so the stock socket path fits in sockaddr_un.
	dir, err := os.MkdirTemp("", "ib")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	h := host.New(dir)
	opts := Options{Mode: ModeSysfs}
	require.NoError(t, New(h, opts).Stage(t.Context(), testState(testNetwork())))

	// Model a previous full-tier daemon that exited without unlinking its socket.
	socket := h.RootPath("run", "mock-ib.sock")
	require.NoError(t, os.MkdirAll(filepath.Dir(socket), 0o755))
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	require.NoError(t, err)
	ln.SetUnlinkOnClose(false)
	require.NoError(t, ln.Close())
	runtimeFile := h.RootPath("run", "other-publication")
	require.NoError(t, os.WriteFile(runtimeFile, []byte("runtime state"), 0o644))

	hca := h.RootPath("ib/sys/class/infiniband/mlx5_0")
	files := []string{
		h.RootPath("driver/usr/bin/ibstat"),
		h.RootPath("driver/usr/lib64/libibmad.so.5"),
		h.RootPath("driver/usr/local/lib/libibmockumad.so.1"),
		h.RootPath("driver/etc/libibverbs.d/mlx5.driver"),
		h.RootPath("driver/usr/bin/check-fabric"),
	}
	require.DirExists(t, hca)
	for _, path := range files {
		require.FileExists(t, path)
	}
	sibling := h.RootPath("driver/usr/lib64/libnvidia-ml.so.1")
	require.NoError(t, os.WriteFile(sibling, []byte("gpudriver"), 0o644))

	cold := New(h, opts)
	require.False(t, cold.Ready())
	require.NoError(t, cold.Discard(t.Context()))
	require.DirExists(t, hca, "ordinary discard must still require local staging")
	info, err := os.Lstat(socket)
	require.NoError(t, err)
	require.NotZero(t, info.Mode()&os.ModeSocket)

	// The source requests an authorized withdrawal before this agent stages anything.
	apply := startTestDelivery(t, cold)
	require.NoError(t, apply(nil))
	_, err = os.Lstat(socket)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.NoDirExists(t, h.RootPath("ib"))
	require.NoDirExists(t, h.RootPath("driver/etc/libibverbs.d"))
	for _, path := range files {
		require.NoFileExists(t, path)
	}
	contents, err := os.ReadFile(sibling)
	require.NoError(t, err)
	require.Equal(t, "gpudriver", string(contents))
	contents, err = os.ReadFile(runtimeFile)
	require.NoError(t, err)
	require.Equal(t, "runtime state", string(contents))
	require.NoError(t, apply(nil), "retrying withdrawal must tolerate already removed files")

	require.NoError(t, os.WriteFile(socket, []byte("not a socket"), 0o644))
	require.NoError(t, apply(nil))
	contents, err = os.ReadFile(socket)
	require.NoError(t, err)
	require.Equal(t, "not a socket", string(contents))
}

func requireIBPort(t *testing.T, socket, caName string) {
	t.Helper()
	c, err := net.DialTimeout("unix", socket, time.Second)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	require.NoError(t, c.SetDeadline(time.Now().Add(time.Second)))
	require.NoError(t, protocol.WriteMessage(c, protocol.TypeOpen, protocol.OpenReq{CAName: caName, Port: 1}))
	var env protocol.Envelope
	require.NoError(t, protocol.ReadEnvelope(c, &env))
	var response protocol.OpenResp
	require.NoError(t, protocol.DecodeBody(env, &response))
	require.Empty(t, response.Error)
	require.NotZero(t, response.Handle)
}
