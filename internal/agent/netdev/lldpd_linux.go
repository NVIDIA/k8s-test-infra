// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package netdev

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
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
	// lldpdStartTimeout is how long lldpd gets to answer on its socket.
	lldpdStartTimeout = 10 * time.Second
	// lldpdStopTimeout is how long lldpd gets to exit on SIGTERM; it
	// exits at once, and the agent's own shutdown waits on this.
	lldpdStopTimeout = 2 * time.Second
	// lldpcliTimeout bounds one lldpcli call.
	lldpcliTimeout = 5 * time.Second
)

// lldpdEnv is the whole environment of lldpd and lldpcli. The agent's own
// carries the LD_PRELOAD shims and MOCK_* settings of the simulated devices,
// which would rewrite what lldpd reads of /sys and /proc.
var lldpdEnv = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin"}

func newLLDPD(opts lldpdOptions) lldpdRunner {
	l := &execLLDPD{opts: opts, confDir: os.TempDir(), owner: 0, cli: lldpcliPath}
	l.command = func(conf string, ifaces []string) *exec.Cmd {
		cmd := exec.Command("nsenter", "--net="+opts.NodeNetNS, "--",
			lldpdPath, "-d", "-u", opts.Socket, "-O", conf, "-I", interfacePattern(ifaces))
		cmd.Env = lldpdEnv
		return cmd
	}
	l.answers = func(ctx context.Context) error {
		_, err := l.lldpcli(ctx, "show", "configuration")
		return err
	}
	return l
}

// execLLDPD runs lldpd in the node's network namespace through nsenter, in
// the agent's own mount namespace, so its socket lands on the agent's host
// mount of the socket's directory.
type execLLDPD struct {
	opts lldpdOptions
	// confDir holds lldpd's configuration: a directory of the agent's own,
	// so nothing but the socket lands on the host.
	confDir string
	// owner owns the socket and its lock file: root. Tests that don't run
	// as root use their own uid.
	owner int
	// command is lldpd's command line, and answers whether lldpd serves
	// its socket; tests replace both.
	command func(conf string, ifaces []string) *exec.Cmd
	answers func(ctx context.Context) error
	// cli is lldpcli's path; tests replace it.
	cli string
	cmd *exec.Cmd
	// exited is closed once the running lldpd has exited, whoever took its
	// exit status.
	exited chan struct{}
}

func (l *execLLDPD) Start(ctx context.Context, ifaces []string) (<-chan error, error) {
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
		// Wait closes the pipe: read lldpd's last lines, such as why it
		// exited, first.
		logLines(out)
		done <- cmd.Wait()
		close(exited)
	}()
	if err := <-started; err != nil {
		return nil, fmt.Errorf("start lldpd: %w", err)
	}
	l.cmd, l.exited = cmd, exited
	if err := l.awaitSocket(ctx, done); err != nil {
		l.Stop()
		return nil, err
	}
	zap.L().Info("lldpd started", zap.Int("pid", cmd.Process.Pid), zap.Strings("interfaces", ifaces),
		zap.String("socket", l.opts.Socket))
	return done, nil
}

// prepare makes the socket's directory and closes it to everyone but root,
// removes what a killed lldpd left, and writes lldpd's configuration into
// confDir, whose path it returns. It refuses a socket another lldpd still
// serves, and leaves that socket's directory as it is.
func (l *execLLDPD) prepare() (string, error) {
	dir := filepath.Dir(l.opts.Socket)
	if err := os.MkdirAll(dir, socketDirClosed); err != nil {
		return "", fmt.Errorf("lldpd socket directory: %w", err)
	}
	// Before the directory closes: closing it would lock the other lldpd's
	// socket-group clients out on every retry.
	if socketInUse(l.opts.Socket) {
		return "", fmt.Errorf("another lldpd serves %s", l.opts.Socket)
	}
	// lldpd binds its socket for its unprivileged user before awaitSocket
	// can give it to root; the closed directory keeps that user's uid on
	// the host from connecting in between.
	if err := l.socketDir(socketDirClosed); err != nil {
		return "", err
	}
	// A new lldpd refuses to start over the socket a killed one left.
	if err := removeSocket(l.opts.Socket); err != nil {
		return "", err
	}
	var config string
	if l.opts.SystemName != "" {
		config = "configure system hostname " + l.opts.SystemName + "\n"
	}
	conf := filepath.Join(l.confDir, "lldpd.conf")
	if err := os.WriteFile(conf, []byte(config), 0o644); err != nil {
		return "", fmt.Errorf("lldpd configuration: %w", err)
	}
	return conf, nil
}

// socketInUse is whether a process accepts connections on socket.
func socketInUse(socket string) bool {
	c, err := net.DialTimeout("unix", socket, time.Second)
	if err != nil {
		return false
	}
	_ = c.Close() // only the connect mattered
	return true
}

func removeSocket(socket string) error {
	for _, f := range []string{socket, socket + ".lock"} {
		if err := os.Remove(f); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove %s: %w", f, err)
		}
	}
	return nil
}

// awaitSocket waits until lldpd answers on its socket, then gives the socket
// and its lock file to root and the configured group, with mode 0660, and
// only then opens their directory. lldpd hands both to its unprivileged user
// once it has bound the socket, so changing them any earlier could be undone;
// left so, any host account with that uid could reconfigure lldpd.
func (l *execLLDPD) awaitSocket(ctx context.Context, done <-chan error) error {
	ctx, cancel := context.WithTimeout(ctx, lldpdStartTimeout)
	defer cancel()
	for {
		if _, err := os.Stat(l.opts.Socket); err == nil && l.answers(ctx) == nil {
			break
		}
		select {
		case err := <-done:
			return fmt.Errorf("lldpd exited before it listened: %w", exitError(err))
		case <-ctx.Done():
			return fmt.Errorf("lldpd didn't answer on its socket: %w", context.Cause(ctx))
		case <-time.After(50 * time.Millisecond):
		}
	}
	if err := l.secure(l.opts.Socket); err != nil {
		return err
	}
	if err := l.secure(l.opts.Socket + ".lock"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return l.socketDir(socketDirOpen)
}

// The socket directory's modes: closed while lldpd starts, open once the
// socket is root's and its group's.
const (
	socketDirClosed os.FileMode = 0o700
	socketDirOpen   os.FileMode = 0o755
)

// socketDir gives the socket's directory to the socket's owner, with mode.
func (l *execLLDPD) socketDir(mode os.FileMode) error {
	dir := filepath.Dir(l.opts.Socket)
	if err := os.Chown(dir, l.owner, -1); err != nil {
		return fmt.Errorf("owner of %s: %w", dir, err)
	}
	if err := os.Chmod(dir, mode); err != nil {
		return fmt.Errorf("mode of %s: %w", dir, err)
	}
	return nil
}

// secure gives f to the socket's owner and group, with mode 0660.
func (l *execLLDPD) secure(f string) error {
	if err := os.Chown(f, l.owner, l.opts.SocketGroup); err != nil {
		return fmt.Errorf("owner of %s: %w", f, err)
	}
	if err := os.Chmod(f, 0o660); err != nil {
		return fmt.Errorf("mode of %s: %w", f, err)
	}
	return nil
}

func (l *execLLDPD) Stop() {
	if l.cmd == nil {
		return
	}
	cmd, exited := l.cmd, l.exited
	l.cmd, l.exited = nil, nil
	// An lldpd that already exited can't be signalled; exited says when it
	// has, either way.
	_ = cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-exited:
	case <-time.After(lldpdStopTimeout):
		zap.L().Warn("lldpd ignored SIGTERM; killing it")
		_ = cmd.Process.Kill() // as above
		<-exited
	}
	// The socket is this lldpd's unless another one took the path since.
	if !socketInUse(l.opts.Socket) {
		if err := removeSocket(l.opts.Socket); err != nil {
			zap.L().Warn("lldpd socket not removed", zap.Error(err))
		}
	}
	zap.L().Info("lldpd stopped")
}

// interfacePattern is the interfaces lldpd listens on, each written out: a
// wildcard would send LLDP to a real node's switches and take in their frames.
func interfacePattern(ifaces []string) string { return strings.Join(ifaces, ",") }

// SetInterfaces sets the running lldpd's interface pattern to the same
// written-out list -I gives at start.
func (l *execLLDPD) SetInterfaces(ctx context.Context, ifaces []string) error {
	if l.cmd == nil {
		return errors.New("lldpd isn't running")
	}
	if _, err := l.lldpcli(ctx, "configure", "system", "interface", "pattern", interfacePattern(ifaces)); err != nil {
		return err
	}
	zap.L().Info("lldpd interface pattern set", zap.Strings("interfaces", ifaces))
	return nil
}

func (l *execLLDPD) Neighbors(ctx context.Context) (map[string][]neighbor, error) {
	out, err := l.lldpcli(ctx, "-f", "json0", "show", "neighbors")
	if err != nil {
		return nil, err
	}
	return parseNeighbors(out)
}

func (l *execLLDPD) lldpcli(ctx context.Context, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, lldpcliTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, l.cli, append([]string{"-u", l.opts.Socket}, args...)...)
	cmd.Env = lldpdEnv
	out, err := cmd.Output()
	if exit := (*exec.ExitError)(nil); errors.As(err, &exit) && len(bytes.TrimSpace(exit.Stderr)) > 0 {
		return nil, fmt.Errorf("lldpcli: %w: %s", err, bytes.TrimSpace(exit.Stderr))
	}
	if err != nil {
		return nil, fmt.Errorf("lldpcli: %w", err)
	}
	return out, nil
}

func logLines(r io.Reader) {
	s := bufio.NewScanner(r)
	for s.Scan() {
		zap.L().Info("lldpd", zap.String("line", s.Text()))
	}
}
