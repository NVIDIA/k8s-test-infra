// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package netdev

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// testLLDPD runs a stand-in for lldpd that creates the lock file, then the
// socket, and runs until it is signalled. Its answers returns at once, so the
// socket comes last: real lldpd answers only once both files exist.
func testLLDPD(t *testing.T) *execLLDPD {
	t.Helper()
	socket := filepath.Join(t.TempDir(), "lldpd", "lldpd.socket")
	l := newLLDPD(lldpdOptions{Socket: socket, SocketGroup: os.Getgid(), SystemName: "node-a"}).(*execLLDPD)
	l.confDir = t.TempDir()
	if os.Geteuid() != 0 {
		// Only root gives a file away; as root, the owner stays newLLDPD's.
		l.owner = os.Getuid()
	}
	l.command = func(string, []string) *exec.Cmd {
		return exec.Command("sh", "-c", `: > "$0.lock"; : > "$0"; exec sleep 60`, socket)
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
	info, err = os.Stat(l.opts.Socket + ".lock")
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o660), info.Mode().Perm(), "the lock file too")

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

// The socket's directory stays closed to everyone but its owner until the
// socket is secured, so no one connects while lldpd still owns it.
func TestExecLLDPDOpensTheSocketDirectoryOnlyOnceSecured(t *testing.T) {
	t.Parallel()
	l := testLLDPD(t)
	dir := filepath.Dir(l.opts.Socket)
	require.NoError(t, os.MkdirAll(dir, 0o777))
	require.NoError(t, os.Chmod(dir, 0o777))
	var whileStarting os.FileMode
	l.answers = func(context.Context) error {
		info, err := os.Stat(dir)
		if err != nil {
			return err
		}
		whileStarting = info.Mode().Perm()
		return nil
	}
	_, err := l.Start(t.Context(), []string{"enp3s0f0np0"})
	require.NoError(t, err)
	defer l.Stop()
	require.Equal(t, os.FileMode(0o700), whileStarting, "closed until the socket is secured")
	info, err := os.Stat(dir)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o755), info.Mode().Perm(), "open once it is")
}

// The socket and its lock file belong to root and the configured group, with
// mode 0660, whoever lldpd left them to; only root can give them away.
func TestExecLLDPDGivesTheSocketToRootAndItsGroup(t *testing.T) {
	t.Parallel()
	if os.Geteuid() != 0 {
		t.Skip("needs root to give a file another owner; run make test-privileged")
	}
	l := testLLDPD(t)
	l.opts.SocketGroup = 4242
	socket := l.opts.Socket
	// As lldpd does: its unprivileged user takes both files once bound. The
	// socket appears last, standing in for answers, so the agent finds both
	// as lldpd left them.
	l.command = func(string, []string) *exec.Cmd {
		return exec.Command("sh", "-c", `: > "$0.lock"; : > "$0.new"; chown 999:999 "$0.lock" "$0.new"; `+
			`chmod 0770 "$0.lock" "$0.new"; mv "$0.new" "$0"; exec sleep 60`, socket)
	}
	_, err := l.Start(t.Context(), []string{"enp3s0f0np0"})
	require.NoError(t, err)
	t.Cleanup(l.Stop)

	for _, f := range []string{socket, socket + ".lock"} {
		info, err := os.Stat(f)
		require.NoError(t, err)
		st := info.Sys().(*syscall.Stat_t)
		require.Equal(t, uint32(0), st.Uid, f)
		require.Equal(t, uint32(4242), st.Gid, f)
		require.Equal(t, os.FileMode(0o660), info.Mode().Perm(), f)
	}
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

// A socket another lldpd still serves is left as it is, with its directory
// open to that lldpd's clients, and Start fails.
func TestExecLLDPDLeavesASocketInUse(t *testing.T) {
	t.Parallel()
	l := testLLDPD(t)
	dir := filepath.Dir(l.opts.Socket)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.Chmod(dir, socketDirOpen))
	ln, err := net.Listen("unix", l.opts.Socket)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, ln.Close()) })

	_, err = l.Start(t.Context(), []string{"enp3s0f0np0"})
	require.ErrorContains(t, err, "another lldpd serves")
	require.FileExists(t, l.opts.Socket)
	info, err := os.Stat(dir)
	require.NoError(t, err)
	require.Equal(t, socketDirOpen, info.Mode().Perm(), "the other lldpd's clients keep their way in")
}

// lldpd's command line keeps it on the simulated ports (-I), on Mokka's
// socket (-u) and off the node's /etc/lldpd.conf (-O), with none of the
// agent's environment. Each argument is written out: a wildcard in -I would
// send LLDP to a real node's switches and take in their frames.
func TestLLDPDCommandLine(t *testing.T) {
	t.Parallel()
	l := newLLDPD(lldpdOptions{NodeNetNS: DefaultNodeNetNS, Socket: DefaultLLDPSocket}).(*execLLDPD)
	cmd := l.command("conf", []string{"a", "b"})
	require.Equal(t, []string{"nsenter", "--net=/proc/1/ns/net", "--", "/usr/sbin/lldpd", "-d",
		"-u", "/run/nvml-mock/lldpd/lldpd.socket", "-O", "conf", "-I", "a,b"}, cmd.Args)
	require.Equal(t, []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin"}, cmd.Env)
}

// The running lldpd takes on new ports through lldpcli on its socket, with
// the same written-out list -I gives at start, never a wildcard.
func TestLLDPDInterfacePatternAtRuntime(t *testing.T) {
	t.Parallel()
	l := testLLDPD(t)
	_, err := l.Start(t.Context(), []string{"a"})
	require.NoError(t, err)
	defer l.Stop()
	args := filepath.Join(t.TempDir(), "args")
	l.cli = standInLLDPCLI(t, `printf '%s\n' "$@" > `+args)

	require.NoError(t, l.SetInterfaces(t.Context(), []string{"a", "b"}))
	got, err := os.ReadFile(args)
	require.NoError(t, err)
	require.Equal(t, []string{"-u", l.opts.Socket, "configure", "system", "interface", "pattern", "a,b"},
		strings.Fields(string(got)))
}

// lldpcli's own message comes with its failure, so a log line says why
// lldpd refused, not only lldpcli's exit status.
func TestLLDPCLIFailureNamesItsMessage(t *testing.T) {
	t.Parallel()
	l := testLLDPD(t)
	_, err := l.Start(t.Context(), []string{"a"})
	require.NoError(t, err)
	defer l.Stop()
	l.cli = standInLLDPCLI(t, `echo "unable to connect to socket" >&2; exit 1`)

	err = l.SetInterfaces(t.Context(), []string{"a", "b"})
	require.ErrorContains(t, err, "exit status 1")
	require.ErrorContains(t, err, "unable to connect to socket")
}

// standInLLDPCLI writes a script that runs body in place of lldpcli. A child
// process writes it: a parallel test that forks while this process holds the
// file open for writing would keep it open, and running it would fail with
// "text file busy".
func standInLLDPCLI(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "lldpcli")
	write := exec.Command("sh", "-c", `cat > "$0" && chmod 755 "$0"`, path)
	write.Stdin = strings.NewReader("#!/bin/sh\n" + body + "\n")
	out, err := write.CombinedOutput()
	require.NoError(t, err, "%s", out)
	return path
}

// An lldpd that isn't running has no pattern to change: the caller starts
// one instead.
func TestLLDPDNotRunningRefusesNewInterfaces(t *testing.T) {
	t.Parallel()
	l := testLLDPD(t)
	require.ErrorContains(t, l.SetInterfaces(t.Context(), []string{"a"}), "lldpd isn't running")
}

// lldpd dies with the agent, SIGKILL included: the agent, a child process
// here, starts a stand-in through the real start path and is killed.
func TestLLDPDDiesWithTheAgent(t *testing.T) {
	t.Parallel()
	agent := exec.Command(os.Args[0], "-test.run=^TestLLDPDAgentChild$")
	agent.Env = append(os.Environ(), "MOKKA_TEST_LLDPD_AGENT_DIR="+t.TempDir())
	out, err := agent.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, agent.Start())
	pid := 0
	for s := bufio.NewScanner(out); s.Scan(); {
		if _, err := fmt.Sscanf(s.Text(), "lldpd-pid=%d", &pid); err == nil {
			break
		}
	}
	require.NotZero(t, pid, "the agent started no lldpd")

	require.NoError(t, agent.Process.Signal(syscall.SIGKILL))
	_ = agent.Wait() // killed
	require.Eventually(t, func() bool { return exited(pid) }, time.Second, 10*time.Millisecond,
		"lldpd outlived the agent")
}

// TestLLDPDAgentChild is TestLLDPDDiesWithTheAgent's agent: it starts a
// stand-in lldpd, prints its pid and waits to be killed.
func TestLLDPDAgentChild(t *testing.T) {
	dir := os.Getenv("MOKKA_TEST_LLDPD_AGENT_DIR")
	if dir == "" {
		t.Skip("run by TestLLDPDDiesWithTheAgent")
	}
	socket := filepath.Join(dir, "lldpd.socket")
	l := newLLDPD(lldpdOptions{Socket: socket, SocketGroup: os.Getgid()}).(*execLLDPD)
	l.confDir, l.owner = dir, os.Getuid()
	l.command = func(string, []string) *exec.Cmd {
		return exec.Command("sh", "-c", `: > "$0"; exec sleep 60`, socket)
	}
	l.answers = func(context.Context) error { return nil }
	_, err := l.Start(t.Context(), []string{"enp3s0f0np0"})
	require.NoError(t, err)
	fmt.Printf("lldpd-pid=%d\n", l.cmd.Process.Pid)
	time.Sleep(time.Minute)
}

// exited is whether process pid is gone or a zombie that only waits for its
// parent.
func exited(pid int) bool {
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return true
	}
	// The state follows the command name, in parentheses.
	i := bytes.LastIndexByte(stat, ')')
	return i >= 0 && i+2 < len(stat) && stat[i+2] == 'Z'
}
