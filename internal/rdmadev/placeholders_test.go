// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package rdmadev

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// A placeholder's name is one file name, as the kernel names RDMA device
// files: nothing that leaves the directory, and nothing a file name can't be.
func TestValidPlaceholderName(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"umad0", "issm63", "uverbs12", "rdma_cm", "a.b-c_d"} {
		require.NoError(t, ValidPlaceholderName(name), name)
	}
	for _, name := range []string{"", ".", "..", "by-path/x", "../umad0", "/umad0", "umad 0", "umad\x00", strings.Repeat("a", 65)} {
		require.Error(t, ValidPlaceholderName(name), "%q", name)
	}
}

// The handler takes a POST from loopback with 1 to MaxPlaceholdersPerRequest
// valid names, and passes them on; anything else never reaches make.
func TestPlaceholdersHandler(t *testing.T) {
	t.Parallel()
	var got [][]string
	var refuse error
	h := PlaceholdersHandler(func(names []string) error {
		got = append(got, names)
		return refuse
	})
	do := func(method, path, remote, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.RemoteAddr = remote
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	const local = "127.0.0.1:40000"

	require.Equal(t, http.StatusOK, do(http.MethodPost, PlaceholdersPath, local, `{"names":["umad0","issm0"]}`).Code)
	require.Equal(t, http.StatusOK, do(http.MethodPost, PlaceholdersPath, "[::1]:40000", `{"names":["umad1"]}`).Code)
	require.Equal(t, [][]string{{"umad0", "issm0"}, {"umad1"}}, got)

	names := func(n int) string { return `{"names":["u` + strings.Repeat(`","u`, n-1) + `"]}` }
	require.Equal(t, http.StatusOK, do(http.MethodPost, PlaceholdersPath, local, names(64)).Code, "64 names, the documented most")
	tooMany := names(65)
	for name, rec := range map[string]*httptest.ResponseRecorder{
		"another peer":    do(http.MethodPost, PlaceholdersPath, "10.244.0.7:40000", `{"names":["umad0"]}`),
		"a GET":           do(http.MethodGet, PlaceholdersPath, local, ""),
		"another path":    do(http.MethodPost, "/other", local, `{"names":["umad0"]}`),
		"no JSON":         do(http.MethodPost, PlaceholdersPath, local, "umad0"),
		"no names":        do(http.MethodPost, PlaceholdersPath, local, `{"names":[]}`),
		"too many names":  do(http.MethodPost, PlaceholdersPath, local, tooMany),
		"a path":          do(http.MethodPost, PlaceholdersPath, local, `{"names":["umad0","../x"]}`),
		"an unknown peer": do(http.MethodPost, PlaceholdersPath, "nonsense", `{"names":["umad0"]}`),
	} {
		require.NotEqual(t, http.StatusOK, rec.Code, name)
	}
	require.Equal(t, http.StatusForbidden, do(http.MethodPost, PlaceholdersPath, "10.244.0.7:40000", `{"names":["umad0"]}`).Code)
	require.Len(t, got, 3, "a refused request makes nothing")

	refuse = errors.New("this node stages no RDMA device files")
	rec := do(http.MethodPost, PlaceholdersPath, local, `{"names":["umad0"]}`)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	require.Contains(t, rec.Body.String(), "this node stages no RDMA device files")
}

// The client gets nil only when the agent made them all, and the agent's
// reason otherwise.
func TestRequestPlaceholders(t *testing.T) {
	t.Parallel()
	var refuse error
	var got []string
	server := httptest.NewServer(PlaceholdersHandler(func(names []string) error {
		got = names
		return refuse
	}))
	t.Cleanup(server.Close)
	url := server.URL + PlaceholdersPath

	require.NoError(t, RequestPlaceholders(context.Background(), server.Client(), url, []string{"umad0", "issm0"}))
	require.Equal(t, []string{"umad0", "issm0"}, got)

	// More names than one request takes go in several.
	var batches [][]string
	batched := httptest.NewServer(PlaceholdersHandler(func(names []string) error {
		batches = append(batches, names)
		return nil
	}))
	t.Cleanup(batched.Close)
	many := make([]string, MaxPlaceholdersPerRequest+1)
	for i := range many {
		many[i] = fmt.Sprintf("umad%d", i)
	}
	require.NoError(t, RequestPlaceholders(context.Background(), batched.Client(), batched.URL+PlaceholdersPath, many))
	require.Len(t, batches, 2)
	require.Equal(t, many, append(batches[0], batches[1]...))

	refuse = errors.New("the kernel has a character driver on major 120")
	err := RequestPlaceholders(context.Background(), server.Client(), url, []string{"umad0"})
	require.ErrorContains(t, err, "the kernel has a character driver on major 120")
	require.ErrorContains(t, RequestPlaceholders(context.Background(), server.Client(), url, []string{"../umad0"}), "invalid placeholder name")
	require.ErrorContains(t, RequestPlaceholders(context.Background(), server.Client(), "http://127.0.0.1:1"+PlaceholdersPath, []string{"umad0"}), "unreachable")
}

// The listener binds loopback only; an empty address serves nothing.
func TestServePlaceholdersBindsLoopbackOnly(t *testing.T) {
	t.Parallel()
	noop := func([]string) error { return nil }
	for _, addr := range []string{":9094", "0.0.0.0:9094", "10.0.0.1:9094", "localhost:9094", "127.0.0.1"} {
		require.Error(t, ServePlaceholders(context.Background(), addr, noop), addr)
	}
	require.NoError(t, ServePlaceholders(context.Background(), "", noop))

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- ServePlaceholders(ctx, "127.0.0.1:0", noop) }()
	cancel()
	require.NoError(t, <-done)
}
