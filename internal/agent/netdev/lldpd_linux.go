// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package netdev

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"go.uber.org/zap"
)

// The binaries the agent image ships: lldpd 1.0.18, which docs/components/
// node-daemon.md states as the version contract.
const (
	lldpdPath   = "/usr/sbin/lldpd"
	lldpcliPath = "/usr/sbin/lldpcli"
)

const (
	// lldpdStartTimeout is how long lldpd gets to create its socket.
	lldpdStartTimeout = 10 * time.Second
	// lldpdStopTimeout is how long lldpd gets to exit on SIGTERM.
	lldpdStopTimeout = 5 * time.Second
	// lldpcliTimeout bounds one lldpcli call.
	lldpcliTimeout = 5 * time.Second
)

func newLLDPD(opts lldpdOptions) lldpdRunner {
	return &execLLDPD{opts: opts, command: func(conf string, ifaces []string) *exec.Cmd {
		return exec.Command("nsenter", "--net="+opts.NodeNetNS, "--",
			lldpdPath, "-d", "-u", opts.Socket, "-O", conf, "-I", strings.Join(ifaces, ","))
	}}
}

// execLLDPD runs lldpd in the node's network namespace through nsenter, in
// the agent's own mount namespace, so its socket lands on the agent's host
// mount of the socket's directory.
type execLLDPD struct {
	opts lldpdOptions
	// command is lldpd's command line; tests replace it.
	command func(conf string, ifaces []string) *exec.Cmd
	cmd     *exec.Cmd
	// exited is closed once the running lldpd has exited, whoever took its
	// exit status.
	exited chan struct{}
}

func (l *execLLDPD) Start(ifaces []string) (<-chan error, error) {
	l.Stop()
	conf, err := l.prepare()
	if err != nil {
		return nil, err
	}
	cmd := l.command(conf, ifaces)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	cmd.Stderr = cmd.Stdout
	// lldpd must not outlive the agent: a SIGKILLed agent takes it along.
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	started := make(chan error, 1)
	done := make(chan error, 1)
	exited := make(chan struct{})
	go func() {
		// The kernel sends Pdeathsig when the thread that started lldpd
		// exits, not the process: this goroutine keeps that thread until
		// lldpd is gone.
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		if err := cmd.Start(); err != nil {
			started <- err
			return
		}
		started <- nil
		go logLines(out)
		done <- cmd.Wait()
		close(exited)
	}()
	if err := <-started; err != nil {
		return nil, fmt.Errorf("start lldpd: %w", err)
	}
	l.cmd, l.exited = cmd, exited
	if err := l.awaitSocket(done); err != nil {
		l.Stop()
		return nil, err
	}
	zap.L().Info("lldpd started", zap.Int("pid", cmd.Process.Pid), zap.Strings("interfaces", ifaces),
		zap.String("socket", l.opts.Socket))
	return done, nil
}

// prepare makes the socket's directory, removes what a killed lldpd left,
// and writes lldpd's configuration, whose path it returns.
func (l *execLLDPD) prepare() (string, error) {
	dir := filepath.Dir(l.opts.Socket)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("lldpd socket directory: %w", err)
	}
	// A new lldpd refuses to start over the socket a killed one left.
	if err := removeSocket(l.opts.Socket); err != nil {
		return "", err
	}
	conf := filepath.Join(dir, "lldpd.conf")
	if err := os.WriteFile(conf, []byte("configure system hostname "+l.opts.SystemName+"\n"), 0o644); err != nil {
		return "", fmt.Errorf("lldpd configuration: %w", err)
	}
	return conf, nil
}

func removeSocket(socket string) error {
	for _, f := range []string{socket, socket + ".lock"} {
		if err := os.Remove(f); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove %s: %w", f, err)
		}
	}
	return nil
}

// awaitSocket waits for lldpd's socket and gives it the configured group.
func (l *execLLDPD) awaitSocket(done <-chan error) error {
	deadline := time.After(lldpdStartTimeout)
	for {
		if _, err := os.Stat(l.opts.Socket); err == nil {
			break
		}
		select {
		case err := <-done:
			return fmt.Errorf("lldpd exited before it listened: %w", err)
		case <-deadline:
			return fmt.Errorf("lldpd didn't create its socket within %s", lldpdStartTimeout)
		case <-time.After(20 * time.Millisecond):
		}
	}
	if err := os.Chown(l.opts.Socket, -1, l.opts.SocketGroup); err != nil {
		return fmt.Errorf("socket group: %w", err)
	}
	if err := os.Chmod(l.opts.Socket, 0o660); err != nil {
		return fmt.Errorf("socket mode: %w", err)
	}
	return nil
}

func (l *execLLDPD) Stop() {
	if l.cmd == nil {
		return
	}
	cmd, exited := l.cmd, l.exited
	l.cmd, l.exited = nil, nil
	_ = cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-exited:
	case <-time.After(lldpdStopTimeout):
		zap.L().Warn("lldpd ignored SIGTERM; killing it")
		_ = cmd.Process.Kill()
		<-exited
	}
	if err := removeSocket(l.opts.Socket); err != nil {
		zap.L().Warn("lldpd socket not removed", zap.Error(err))
	}
	zap.L().Info("lldpd stopped")
}

func (l *execLLDPD) Neighbors(ctx context.Context) (map[string][]neighbor, error) {
	ctx, cancel := context.WithTimeout(ctx, lldpcliTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, lldpcliPath, "-u", l.opts.Socket, "-f", "json0", "show", "neighbors").Output()
	if err != nil {
		return nil, fmt.Errorf("lldpcli: %w", err)
	}
	return parseNeighbors(out)
}

func logLines(r io.Reader) {
	s := bufio.NewScanner(r)
	for s.Scan() {
		zap.L().Info("lldpd", zap.String("line", s.Text()))
	}
}
