// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package netdev

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// testLLDPD runs a stand-in for lldpd that creates the socket file and runs
// until it is signalled.
func testLLDPD(t *testing.T) *execLLDPD {
	t.Helper()
	socket := filepath.Join(t.TempDir(), "lldpd", "lldpd.socket")
	l := newLLDPD(lldpdOptions{Socket: socket, SocketGroup: os.Getgid(), SystemName: "node-a"}).(*execLLDPD)
	l.confDir = t.TempDir()
	l.command = func(string, []string) *exec.Cmd {
		return exec.Command("sh", "-c", `: > "$0"; exec sleep 60`, socket)
	}
	l.answers = func(context.Context) error { return nil }
	return l
}

// An lldpd that exited by itself, whose exit its caller took, is started
// again without waiting for it.
func TestExecLLDPDStartsAgainAfterItExits(t *testing.T) {
	t.Parallel()
	l := testLLDPD(t)
	done, err := l.Start(t.Context(), []string{"enp3s0f0np0"})
	require.NoError(t, err)
	info, err := os.Stat(l.opts.Socket)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o660), info.Mode().Perm())

	require.NoFileExists(t, filepath.Join(filepath.Dir(l.opts.Socket), "lldpd.conf"),
		"the configuration stays out of the host's directory")

	require.NoError(t, l.cmd.Process.Signal(syscall.SIGKILL))
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(5 * time.Second):
		require.FailNow(t, "no exit")
	}

	started := make(chan error, 1)
	go func() {
		_, err := l.Start(t.Context(), []string{"enp3s0f0np0"})
		started <- err
	}()
	select {
	case err := <-started:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		require.FailNow(t, "Start waited for an exit already taken")
	}
	l.Stop()
	require.NoFileExists(t, l.opts.Socket, "a clean stop removes the socket")
}

// The socket gets the configured group, which only root can give it.
func TestExecLLDPDGivesTheSocketItsGroup(t *testing.T) {
	t.Parallel()
	if os.Geteuid() != 0 {
		t.Skip("needs root to give a file another group; run make test-privileged")
	}
	l := testLLDPD(t)
	l.opts.SocketGroup = 4242
	_, err := l.Start(t.Context(), []string{"enp3s0f0np0"})
	require.NoError(t, err)
	t.Cleanup(l.Stop)

	info, err := os.Stat(l.opts.Socket)
	require.NoError(t, err)
	require.Equal(t, uint32(4242), info.Sys().(*syscall.Stat_t).Gid)
}

// Stop leaves a socket that another lldpd took over while this one ran.
func TestExecLLDPDStopLeavesASocketInUse(t *testing.T) {
	t.Parallel()
	l := testLLDPD(t)
	_, err := l.Start(t.Context(), []string{"enp3s0f0np0"})
	require.NoError(t, err)
	require.NoError(t, os.Remove(l.opts.Socket))
	ln, err := net.Listen("unix", l.opts.Socket)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, ln.Close()) })

	l.Stop()
	require.FileExists(t, l.opts.Socket)
}

// A socket another lldpd still serves is left as it is, and Start fails.
func TestExecLLDPDLeavesASocketInUse(t *testing.T) {
	t.Parallel()
	l := testLLDPD(t)
	require.NoError(t, os.MkdirAll(filepath.Dir(l.opts.Socket), 0o755))
	ln, err := net.Listen("unix", l.opts.Socket)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, ln.Close()) })

	_, err = l.Start(t.Context(), []string{"enp3s0f0np0"})
	require.ErrorContains(t, err, "another lldpd serves")
	require.FileExists(t, l.opts.Socket)
}
