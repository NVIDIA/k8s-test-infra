// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package rdmadev

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.uber.org/zap"
)

// The NRI plugin asks the node agent for placeholders over HTTP on the
// pod's loopback: a POST to PlaceholdersPath with a PlaceholdersRequest. The
// agent answers 200 once every name is in its directory of device files,
// and with the reason otherwise.

// PlaceholdersPath is the node agent's placeholder endpoint.
const PlaceholdersPath = "/rdma-placeholders"

// PlaceholdersRequest names the placeholders to make, each a file name in
// the directory of device files.
type PlaceholdersRequest struct {
	Names []string `json:"names"`
}

// MaxPlaceholdersPerRequest bounds one request: a node has a few RDMA
// device files per port.
const MaxPlaceholdersPerRequest = 64

// placeholderName is what a placeholder may be called: one file name, as
// the kernel names RDMA device files.
var placeholderName = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

// ValidPlaceholderName says why name can't be a placeholder's, or nothing.
// It must be a single file name: a path, or one the directory can't hold,
// is refused.
func ValidPlaceholderName(name string) error {
	if !placeholderName.MatchString(name) || name == "." || name == ".." {
		return fmt.Errorf("invalid placeholder name %q", name)
	}
	return nil
}

// maxRequestBytes bounds a request body: MaxPlaceholdersPerRequest names of
// 64 bytes, quoted, with room to spare.
const maxRequestBytes = 16 << 10

// PlaceholdersHandler serves PlaceholdersPath: it checks the request and
// calls makePlaceholders with its names. Only a peer on loopback is served,
// so a pod that reaches the listener's address some other way gets 403.
func PlaceholdersHandler(makePlaceholders func(names []string) error) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != PlaceholdersPath {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !fromLoopback(r.RemoteAddr) {
			http.Error(w, "placeholders are served on loopback only", http.StatusForbidden)
			return
		}
		var req PlaceholdersRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, maxRequestBytes)).Decode(&req); err != nil {
			http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
			return
		}
		if n := len(req.Names); n == 0 || n > MaxPlaceholdersPerRequest {
			http.Error(w, fmt.Sprintf("bad request: %d names, want 1 to %d", n, MaxPlaceholdersPerRequest), http.StatusBadRequest)
			return
		}
		for _, name := range req.Names {
			if err := ValidPlaceholderName(name); err != nil {
				http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
				return
			}
		}
		if err := makePlaceholders(req.Names); err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
}

// fromLoopback reports whether remoteAddr, a request's peer, is on loopback.
func fromLoopback(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// ServePlaceholders serves PlaceholdersHandler on addr until ctx is
// cancelled. addr must be a loopback address and port: the endpoint makes
// files, and on loopback only the containers of the node agent's pod reach
// it. An empty addr serves nothing.
func ServePlaceholders(ctx context.Context, addr string, makePlaceholders func(names []string) error) error {
	if addr == "" {
		return nil
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("RDMA placeholders address %q: %w", addr, err)
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("RDMA placeholders address %q: must be a loopback IP and port", addr)
	}
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", addr, err)
	}
	srv := &http.Server{
		Handler:           PlaceholdersHandler(makePlaceholders),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		<-ctx.Done()
		_ = srv.Close()
	}()
	zap.L().Info("serving RDMA placeholders", zap.String("addr", listener.Addr().String()))
	if err := srv.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("RDMA placeholders server: %w", err)
	}
	return nil
}

// RequestPlaceholders asks the node agent at url for placeholders named
// names, in requests of at most MaxPlaceholdersPerRequest. It returns nil
// once the agent has them all, and the agent's reason otherwise.
func RequestPlaceholders(ctx context.Context, client *http.Client, url string, names []string) error {
	for batch := range slices.Chunk(names, MaxPlaceholdersPerRequest) {
		if err := requestPlaceholders(ctx, client, url, batch); err != nil {
			return err
		}
	}
	return nil
}

func requestPlaceholders(ctx context.Context, client *http.Client, url string, names []string) error {
	body, err := json.Marshal(PlaceholdersRequest{Names: names})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("node agent unreachable: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusOK {
		return nil
	}
	reason, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<10))
	return fmt.Errorf("node agent made no placeholders (%s): %s", resp.Status, strings.TrimSpace(string(reason)))
}
