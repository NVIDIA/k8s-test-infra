// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Package faultapi serves the node agent's fault API. It lists the GPUs of the
// profile the agent staged and changes their simulated state by writing the
// override document nvml-mock-ctl writes, under the same lock, so the two can
// write at once. It serves on a Unix socket, and over TLS with a bearer token
// when configured.
//
// The paths, JSON field names and status codes are a contract with the
// callers, StratumSim among them: a change to them needs a new version prefix.
package faultapi

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"golang.org/x/sync/errgroup"
)

// DefaultSocket is where a standalone agent serves the fault API.
const DefaultSocket = "/run/mokka/api.sock"

// defaultIdleTimeout is how long a connection may idle between requests
// before the server closes it.
const defaultIdleTimeout = time.Minute

// Config configures the fault API.
type Config struct {
	// Socket is the Unix socket to serve on without authentication: a host
	// path, used as given. Empty serves none.
	Socket string
	// Addr is the TCP address to serve on over TLS, where every request needs
	// the bearer token. Empty serves none.
	Addr string
	// TLSCert and TLSKey are the PEM files of the certificate Addr presents.
	TLSCert, TLSKey string
	// TokenFile holds the bearer token Addr requires.
	TokenFile string
	// ConfigPath is the profile the agent stages, which names the GPUs.
	ConfigPath string
	// OverridesPath is the override document the API writes: the one
	// nvml-mock-ctl writes.
	OverridesPath string
	// ShutdownTimeout bounds how long requests in flight may run once Serve's
	// context ends.
	ShutdownTimeout time.Duration
}

// Server is the fault API. New checks its configuration, Listen binds its
// listeners and Serve answers on them.
type Server struct {
	cfg   Config
	token string
	cert  tls.Certificate
	unix  net.Listener
	tcp   net.Listener
	// idleTimeout closes a connection that idles this long between
	// requests, so a peer that took its 401 does not hold it until the
	// agent stops.
	idleTimeout time.Duration
}

// New checks cfg and loads what Addr needs: the certificate pair, and the
// bearer token, the token file's content without surrounding whitespace. Addr
// is refused without all three of TLSCert, TLSKey and TokenFile.
func New(cfg Config) (*Server, error) {
	s := &Server{cfg: cfg, idleTimeout: defaultIdleTimeout}
	if cfg.Addr == "" {
		return s, nil
	}

	var missing []string
	for _, f := range []struct{ value, flag string }{
		{cfg.TLSCert, "--api-tls-cert"},
		{cfg.TLSKey, "--api-tls-key"},
		{cfg.TokenFile, "--api-token-file"},
	} {
		if f.value == "" {
			missing = append(missing, f.flag)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("--api-addr needs %s", joinAnd(missing))
	}

	token, err := readToken(cfg.TokenFile)
	if err != nil {
		return nil, err
	}
	cert, err := tls.LoadX509KeyPair(cfg.TLSCert, cfg.TLSKey)
	if err != nil {
		return nil, fmt.Errorf("--api-tls-cert and --api-tls-key: %w", err)
	}
	s.token, s.cert = token, cert
	return s, nil
}

// readToken reads the bearer token from path. A file written with echo or
// base64 ends in a newline, so surrounding whitespace is no part of it.
func readToken(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("--api-token-file: %w", err)
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", fmt.Errorf("--api-token-file %s is empty", path)
	}
	return token, nil
}

// joinAnd joins items as "a", "a and b" or "a, b and c".
func joinAnd(items []string) string {
	if len(items) == 1 {
		return items[0]
	}
	return strings.Join(items[:len(items)-1], ", ") + " and " + items[len(items)-1]
}

// Handler returns the routes without authentication, as the Unix socket
// serves them: the socket's mode is what guards it.
func (s *Server) Handler() http.Handler { return s.routes("unix") }

// Listen binds the Unix socket and the TLS address, each when configured. A
// failure leaves nothing bound.
func (s *Server) Listen() error {
	if s.cfg.Socket != "" {
		ln, err := listenUnix(s.cfg.Socket)
		if err != nil {
			return err
		}
		s.unix = ln
	}

	if s.cfg.Addr != "" {
		ln, err := tls.Listen("tcp", s.cfg.Addr, &tls.Config{
			Certificates: []tls.Certificate{s.cert},
			MinVersion:   tls.VersionTLS12,
		})
		if err != nil {
			if s.unix != nil {
				_ = s.unix.Close() // and with it the socket file
				s.unix = nil
			}
			return fmt.Errorf("--api-addr %s: %w", s.cfg.Addr, err)
		}
		s.tcp = ln
	}
	return nil
}

// listenUnix binds a socket at path with mode 0660, creating its parent. A
// socket left behind by an agent that is gone is removed first.
func listenUnix(path string) (net.Listener, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("--api-socket: %w", err)
	}
	if err := removeStaleSocket(path); err != nil {
		return nil, err
	}

	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("--api-socket: %w", err)
	}
	// No authentication runs on the socket: its owner and group may use it.
	if err := os.Chmod(path, 0o660); err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("--api-socket: %w", err)
	}
	return ln, nil
}

// removeStaleSocket clears path for a new socket. A socket that refuses a
// connection was left by an agent that crashed or was killed, and is removed.
// One that accepts a connection belongs to an agent that is running, and
// anything that is not a socket belongs to someone else: both fail, and are
// left as they are. So does a socket whose state a dial cannot tell.
func removeStaleSocket(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("--api-socket: %w", err)
	}
	if info.Mode().Type() != fs.ModeSocket {
		return fmt.Errorf("%s exists and is not a socket", path)
	}

	conn, err := net.DialTimeout("unix", path, time.Second)
	switch {
	case err == nil:
		_ = conn.Close()
		return fmt.Errorf("another agent serves %s", path)
	case errors.Is(err, syscall.ENOENT):
		return nil
	case !errors.Is(err, syscall.ECONNREFUSED):
		return fmt.Errorf("--api-socket: cannot tell whether another agent serves %s: %w", path, err)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("--api-socket: removing the stale socket: %w", err)
	}
	return nil
}

// TCPAddr is the address the TLS listener is bound to, or nil without one.
func (s *Server) TCPAddr() net.Addr {
	if s.tcp == nil {
		return nil
	}
	return s.tcp.Addr()
}

// Serve answers on the listeners Listen bound until ctx ends, one http.Server
// per listener: the socket's routes as they are, the TCP routes behind the
// bearer token. Once ctx ends, requests in flight get ShutdownTimeout to
// finish, and closing the socket's listener removes the socket file. With no
// listener it logs that the API is disabled and returns nil.
func (s *Server) Serve(ctx context.Context) error {
	type listener struct {
		ln      net.Listener
		handler http.Handler
	}
	var listeners []listener
	if s.unix != nil {
		listeners = append(listeners, listener{ln: s.unix, handler: s.Handler()})
	}
	if s.tcp != nil {
		listeners = append(listeners, listener{ln: s.tcp, handler: requireToken(s.token, s.routes("tcp"))})
	}
	if len(listeners) == 0 {
		zap.L().Info("fault API disabled")
		return nil
	}

	// The servers' own errors, such as a client's failed TLS handshake or a
	// handler's panic, go to the agent's log, not to stderr in another format.
	errorLog, err := zap.NewStdLogAt(zap.L(), zapcore.WarnLevel)
	if err != nil {
		return fmt.Errorf("fault API error log: %w", err)
	}

	g, gctx := errgroup.WithContext(ctx)
	for _, l := range listeners {
		srv := &http.Server{
			Handler:           l.handler,
			ReadHeaderTimeout: 5 * time.Second,
			IdleTimeout:       s.idleTimeout,
			ErrorLog:          errorLog,
		}
		g.Go(func() error {
			zap.L().Info("serving the fault API",
				zap.String("network", l.ln.Addr().Network()), zap.String("addr", l.ln.Addr().String()))
			if err := srv.Serve(l.ln); !errors.Is(err, http.ErrServerClosed) {
				return fmt.Errorf("fault API on %s: %w", l.ln.Addr(), err)
			}
			return nil
		})
		g.Go(func() error {
			<-gctx.Done()
			// WithoutCancel keeps ctx's values but not the cancellation that
			// just fired, so the drain gets its whole timeout.
			drain, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.cfg.ShutdownTimeout)
			defer cancel()
			if err := srv.Shutdown(drain); err != nil {
				_ = srv.Close() // cut off what did not finish in time
			}
			return nil
		})
	}
	return g.Wait()
}
