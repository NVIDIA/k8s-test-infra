// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package netdev

import (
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
	l.command = func(string, []string) *exec.Cmd {
		return exec.Command("sh", "-c", `: > "$0"; exec sleep 60`, socket)
	}
	return l
}

// An lldpd that exited by itself, whose exit its caller took, is started
// again without waiting for it.
func TestExecLLDPDStartsAgainAfterItExits(t *testing.T) {
	l := testLLDPD(t)
	done, err := l.Start([]string{"enp3s0f0np0"})
	require.NoError(t, err)
	info, err := os.Stat(l.opts.Socket)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o660), info.Mode().Perm())

	require.NoError(t, l.cmd.Process.Signal(syscall.SIGKILL))
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("no exit")
	}

	started := make(chan error, 1)
	go func() {
		_, err := l.Start([]string{"enp3s0f0np0"})
		started <- err
	}()
	select {
	case err := <-started:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("Start waited for an exit already taken")
	}
	l.Stop()
	require.NoFileExists(t, l.opts.Socket, "a clean stop removes the socket")
}
