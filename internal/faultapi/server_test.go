// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package faultapi

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// socketDir returns a fresh directory for a Unix socket. Socket paths stay
// under 108 bytes, so it is not t.TempDir(), whose path grows with the test
// name.
func socketDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "fa")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// selfSigned writes a certificate for 127.0.0.1 and its key into dir, and
// returns their paths and a pool that trusts the certificate.
func selfSigned(t *testing.T, dir string) (certFile, keyFile string, roots *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "faultapi test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)

	certFile = filepath.Join(dir, "tls.crt")
	keyFile = filepath.Join(dir, "tls.key")
	require.NoError(t, os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	require.NoError(t, os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600))

	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	roots = x509.NewCertPool()
	roots.AddCert(cert)
	return certFile, keyFile, roots
}

// writeFile writes content to a new file in dir and returns its path.
func writeFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path
}

// serve runs srv.Serve until the test ends, and then requires that it
// returned nil. The returned function stops it early and returns its error.
func serve(t *testing.T, srv *Server) (stop func() error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx) }()

	var err error
	stopped := false
	stop = func() error {
		if !stopped {
			stopped = true
			cancel()
			select {
			case err = <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("Serve did not return within 10s of its context ending")
			}
		}
		return err
	}
	t.Cleanup(func() { require.NoError(t, stop()) })
	return stop
}

// unixClient is an HTTP client that reaches any host through the socket at
// path.
func unixClient(path string) *http.Client {
	return &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", path)
			},
		},
	}
}

// get sends GET url through client with an optional bearer token and returns
// the status and the body.
func get(t *testing.T, client *http.Client, url, token string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, http.NoBody)
	require.NoError(t, err)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, string(body)
}

// TCP serves the routes off the host, so it is refused without TLS and a
// token, and the error names each flag that is missing.
func TestNewRefusesTCPWithoutTLSOrToken(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cert, key, _ := selfSigned(t, dir)
	token := writeFile(t, dir, "token", "s3cret\n")
	blank := writeFile(t, dir, "blank", " \n\t\n")

	for _, tc := range []struct {
		name string
		cfg  Config
		want string
	}{
		{
			name: "no cert",
			cfg:  Config{Addr: "127.0.0.1:0", TLSKey: key, TokenFile: token},
			want: "--api-addr needs --api-tls-cert",
		},
		{
			name: "no token",
			cfg:  Config{Addr: "127.0.0.1:0", TLSCert: cert, TLSKey: key},
			want: "--api-addr needs --api-token-file",
		},
		{
			name: "nothing",
			cfg:  Config{Addr: "127.0.0.1:0"},
			want: "--api-addr needs --api-tls-cert, --api-tls-key and --api-token-file",
		},
		{
			name: "empty token file",
			cfg:  Config{Addr: "127.0.0.1:0", TLSCert: cert, TLSKey: key, TokenFile: blank},
			want: "--api-token-file " + blank + " is empty",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := New(tc.cfg)
			require.EqualError(t, err, tc.want)
		})
	}
}

// A token file written with echo or base64 ends in a newline. The token is
// the file's content without surrounding whitespace, and TCP requests carry
// it as a bearer token.
func TestTokenFileIsTrimmed(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cert, key, _ := selfSigned(t, dir)
	cfg := staged(t, "h100")
	cfg.Addr = "127.0.0.1:0"
	cfg.TLSCert, cfg.TLSKey = cert, key
	cfg.TokenFile = writeFile(t, dir, "token", "s3cret\n")
	srv, err := New(cfg)
	require.NoError(t, err)
	h := requireToken(srv.token, srv.Handler())

	for _, tc := range []struct {
		name          string
		authorization string
		want          int
	}{
		{name: "no header", want: http.StatusUnauthorized},
		{name: "wrong token", authorization: "Bearer wrong", want: http.StatusUnauthorized},
		{name: "another scheme", authorization: "Basic s3cret", want: http.StatusUnauthorized},
		{name: "the token", authorization: "Bearer s3cret", want: http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := httptest.NewRequest(http.MethodGet, "/v1/gpus", http.NoBody)
			if tc.authorization != "" {
				req.Header.Set("Authorization", tc.authorization)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			require.Equal(t, tc.want, rec.Code, rec.Body.String())
			if tc.want == http.StatusUnauthorized {
				require.Equal(t, "Bearer", rec.Header().Get("WWW-Authenticate"))
				errorOf(t, rec)
			}
		})
	}
}

// An empty token admits no request, not even one whose bearer token is empty
// too. New refuses an empty token file; this guards the handler on its own.
func TestEmptyTokenAdmitsNothing(t *testing.T) {
	t.Parallel()
	h := requireToken("", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	req := httptest.NewRequest(http.MethodGet, "/v1/gpus", http.NoBody)
	req.Header.Set("Authorization", "Bearer ")
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	require.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
	require.Equal(t, "missing or wrong bearer token", errorOf(t, rec))
}

// A socket left behind by an agent that crashed is removed, and the new agent
// binds and serves in its place.
func TestListenRecoversStaleSocket(t *testing.T) {
	t.Parallel()
	path := filepath.Join(socketDir(t), "api.sock")
	stale, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	require.NoError(t, err)
	stale.SetUnlinkOnClose(false)
	require.NoError(t, stale.Close())
	require.FileExists(t, path, "the dead agent's socket stays behind")

	cfg := staged(t, "h100")
	cfg.Socket = path
	srv, err := New(cfg)
	require.NoError(t, err)
	require.NoError(t, srv.Listen())
	serve(t, srv)

	status, body := get(t, unixClient(path), "http://agent/v1/gpus", "")
	require.Equal(t, http.StatusOK, status, body)
	var reply struct {
		GPUs []json.RawMessage `json:"gpus"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &reply), body)
	require.Len(t, reply.GPUs, 8)
}

// A socket another agent still answers on is left alone.
func TestListenRefusesLiveSocket(t *testing.T) {
	t.Parallel()
	path := filepath.Join(socketDir(t), "api.sock")
	live, err := net.Listen("unix", path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = live.Close() })

	cfg := staged(t, "h100")
	cfg.Socket = path
	srv, err := New(cfg)
	require.NoError(t, err)

	require.EqualError(t, srv.Listen(), "another agent serves "+path)
	conn, err := net.Dial("unix", path)
	require.NoError(t, err, "the other agent's socket must still answer")
	require.NoError(t, conn.Close())
}

// A file that is not a socket is never removed to make room for one.
func TestListenKeepsNonSocket(t *testing.T) {
	t.Parallel()
	dir := socketDir(t)
	path := writeFile(t, dir, "api.sock", "not a socket")

	cfg := staged(t, "h100")
	cfg.Socket = path
	srv, err := New(cfg)
	require.NoError(t, err)

	require.EqualError(t, srv.Listen(), path+" exists and is not a socket")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "not a socket", string(data))
}

// The socket's parent is created, and the socket is open to its owner and
// group only: the socket carries no authentication.
func TestSocketMode(t *testing.T) {
	t.Parallel()
	path := filepath.Join(socketDir(t), "mokka", "api.sock")

	cfg := staged(t, "h100")
	cfg.Socket = path
	srv, err := New(cfg)
	require.NoError(t, err)
	require.NoError(t, srv.Listen())
	serve(t, srv)

	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.ModeSocket, info.Mode().Type())
	require.Equal(t, os.FileMode(0o660), info.Mode().Perm())
}

// Over TLS a request needs the token and the socket needs none. Stopping
// shuts both down: Serve returns nil and the socket file is gone.
func TestTLSEndToEnd(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cert, key, roots := selfSigned(t, dir)
	socket := filepath.Join(socketDir(t), "api.sock")

	cfg := staged(t, "h100")
	cfg.Socket = socket
	cfg.Addr = "127.0.0.1:0"
	cfg.TLSCert, cfg.TLSKey = cert, key
	cfg.TokenFile = writeFile(t, dir, "token", "s3cret\n")
	cfg.ShutdownTimeout = 5 * time.Second
	srv, err := New(cfg)
	require.NoError(t, err)
	require.NoError(t, srv.Listen())
	stop := serve(t, srv)

	client := &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
		},
	}
	url := "https://" + srv.TCPAddr().String() + "/v1/gpus"

	status, body := get(t, client, url, "wrong")
	require.Equal(t, http.StatusUnauthorized, status, body)
	status, body = get(t, client, url, "s3cret")
	require.Equal(t, http.StatusOK, status, body)
	status, body = get(t, unixClient(socket), "http://agent/v1/gpus", "")
	require.Equal(t, http.StatusOK, status, body)

	require.NoError(t, stop())
	require.NoFileExists(t, socket)
	_, err = net.DialTimeout("tcp", srv.TCPAddr().String(), time.Second)
	require.Error(t, err, "the TCP listener must be closed")
}

// A client that keeps its connection open after a reply, as a peer that took
// its 401 may, loses it once it idles past the idle timeout, on the socket and
// over TLS alike, instead of holding it until the agent stops.
func TestIdleConnectionsAreClosed(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cert, key, roots := selfSigned(t, dir)
	socket := filepath.Join(socketDir(t), "api.sock")

	cfg := staged(t, "h100")
	cfg.Socket = socket
	cfg.Addr = "127.0.0.1:0"
	cfg.TLSCert, cfg.TLSKey = cert, key
	cfg.TokenFile = writeFile(t, dir, "token", "s3cret\n")
	cfg.ShutdownTimeout = 5 * time.Second
	srv, err := New(cfg)
	require.NoError(t, err)
	srv.idleTimeout = 200 * time.Millisecond
	require.NoError(t, srv.Listen())
	serve(t, srv)

	tlsDialer := &tls.Dialer{
		NetDialer: &net.Dialer{Timeout: 5 * time.Second},
		Config:    &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
	}
	for _, tc := range []struct {
		name   string
		dial   func() (net.Conn, error)
		status int
	}{
		{
			name:   "unix",
			dial:   func() (net.Conn, error) { return net.DialTimeout("unix", socket, 5*time.Second) },
			status: http.StatusOK,
		},
		{
			name:   "tcp without the token",
			dial:   func() (net.Conn, error) { return tlsDialer.DialContext(t.Context(), "tcp", srv.TCPAddr().String()) },
			status: http.StatusUnauthorized,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn, err := tc.dial()
			require.NoError(t, err)
			defer func() { _ = conn.Close() }()
			require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))

			_, err = io.WriteString(conn, "GET /v1/gpus HTTP/1.1\r\nHost: agent\r\n\r\n")
			require.NoError(t, err)
			r := bufio.NewReader(conn)
			resp, err := http.ReadResponse(r, nil)
			require.NoError(t, err)
			_, err = io.Copy(io.Discard, resp.Body)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			require.Equal(t, tc.status, resp.StatusCode)
			require.False(t, resp.Close, "the reply keeps the connection open")

			// The server closes the idle connection: the next read ends
			// before the 5 s deadline.
			_, err = r.ReadByte()
			require.ErrorIs(t, err, io.EOF)
		})
	}
}

// tlsServer serves cfg's profile on the socket at socket, when not empty, and
// over TLS on a free loopback port with the token s3cret, and returns the
// server and a pool that trusts its certificate.
func tlsServer(t *testing.T, cfg Config, socket string) (*Server, *x509.CertPool) {
	t.Helper()
	dir := t.TempDir()
	cert, key, roots := selfSigned(t, dir)
	cfg.Socket = socket
	cfg.Addr = "127.0.0.1:0"
	cfg.TLSCert, cfg.TLSKey = cert, key
	cfg.TokenFile = writeFile(t, dir, "token", "s3cret\n")
	srv, err := New(cfg)
	require.NoError(t, err)
	require.NoError(t, srv.Listen())
	serve(t, srv)
	return srv, roots
}

// The TLS listener refuses a client that offers no version newer than TLS 1.1
// and accepts TLS 1.2.
func TestTLSRefusesVersionsBelow12(t *testing.T) {
	t.Parallel()
	srv, roots := tlsServer(t, staged(t, "h100"), "")
	dialer := &tls.Dialer{NetDialer: &net.Dialer{Timeout: 10 * time.Second}}

	dialer.Config = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS10, MaxVersion: tls.VersionTLS11}
	conn, err := dialer.DialContext(t.Context(), "tcp", srv.TCPAddr().String())
	if err == nil {
		_ = conn.Close()
	}
	require.EqualError(t, err, "remote error: tls: protocol version not supported")

	dialer.Config = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS12}
	conn, err = dialer.DialContext(t.Context(), "tcp", srv.TCPAddr().String())
	require.NoError(t, err)
	require.NoError(t, conn.Close())
}

// A TCP address that cannot be bound fails Listen, and the socket bound before
// it is closed and its file removed: a failure leaves nothing bound.
func TestListenFailureLeavesNothingBound(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cert, key, _ := selfSigned(t, dir)
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = taken.Close() })
	socket := filepath.Join(socketDir(t), "api.sock")

	cfg := staged(t, "h100")
	cfg.Socket = socket
	cfg.Addr = taken.Addr().String()
	cfg.TLSCert, cfg.TLSKey = cert, key
	cfg.TokenFile = writeFile(t, dir, "token", "s3cret\n")
	srv, err := New(cfg)
	require.NoError(t, err)

	err = srv.Listen()
	require.ErrorIs(t, err, syscall.EADDRINUSE)
	require.ErrorContains(t, err, "--api-addr "+cfg.Addr+": ")
	require.NoFileExists(t, socket)
	require.Nil(t, srv.TCPAddr())
}

// Without a socket or an address nothing binds, and Serve returns at once.
func TestServeWithoutListeners(t *testing.T) {
	t.Parallel()
	srv, err := New(staged(t, "h100"))
	require.NoError(t, err)
	require.NoError(t, srv.Listen())

	require.NoError(t, srv.Serve(t.Context()))
	require.Nil(t, srv.TCPAddr())
}

// The HTTP servers' own errors, such as a client's failed TLS handshake, go
// to the agent's log at warn, not to stderr in another format.
func TestServerErrorsAreLogged(t *testing.T) {
	// Not parallel: the test replaces the global logger.
	core, logs := observer.New(zapcore.WarnLevel)
	t.Cleanup(zap.ReplaceGlobals(zap.New(core)))
	srv, roots := tlsServer(t, staged(t, "h100"), "")
	dialer := &tls.Dialer{
		NetDialer: &net.Dialer{Timeout: 10 * time.Second},
		Config:    &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS10, MaxVersion: tls.VersionTLS11},
	}

	conn, err := dialer.DialContext(t.Context(), "tcp", srv.TCPAddr().String())
	if err == nil {
		_ = conn.Close()
	}
	require.Error(t, err)

	handshake := func() []observer.LoggedEntry {
		return logs.FilterMessageSnippet("http: TLS handshake error from 127.0.0.1:").AllUntimed()
	}
	require.Eventually(t, func() bool { return len(handshake()) > 0 }, 5*time.Second, 10*time.Millisecond)
	require.Len(t, handshake(), 1)
	require.Equal(t, zapcore.WarnLevel, handshake()[0].Level)
}
