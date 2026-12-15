// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package download

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const body = "pinned file"

// sum is the SHA-256 of body, written out so the test doesn't read its
// expected value from Checksum.
const sum = "e2bc50576b943df030bb1773afab8cad941b441909ed343596ccd501c3e5acfb"

var fast = Retry{Attempts: 3, Backoff: time.Millisecond}

// server answers each request with the next status in statuses, then 200 with
// body, and counts the requests.
func server(t *testing.T, statuses ...int) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if i := int(n.Add(1)) - 1; i < len(statuses) {
			w.WriteHeader(statuses[i])
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv, &n
}

func TestChecksum(t *testing.T) {
	t.Parallel()
	require.Equal(t, sum, Checksum([]byte(body)))
}

func TestGetRetriesA5xx(t *testing.T) {
	t.Parallel()
	srv, n := server(t, http.StatusServiceUnavailable, http.StatusBadGateway)
	got, err := File{Name: "f", URL: srv.URL, SHA256: sum}.Get(t.Context(), fast)
	require.NoError(t, err)
	require.Equal(t, body, string(got))
	require.EqualValues(t, 3, n.Load())
}

func TestGetGivesUpAfterTheAttempts(t *testing.T) {
	t.Parallel()
	srv, n := server(t, 503, 503, 503, 503)
	_, err := File{Name: "f", URL: srv.URL, SHA256: sum}.Get(t.Context(), fast)
	require.ErrorContains(t, err, "download f after 3 attempts")
	require.EqualValues(t, 3, n.Load())
}

func TestGetDoesNotRetryA4xx(t *testing.T) {
	t.Parallel()
	srv, n := server(t, http.StatusNotFound)
	_, err := File{Name: "f", URL: srv.URL, SHA256: sum}.Get(t.Context(), fast)
	require.ErrorContains(t, err, "404")
	require.EqualValues(t, 1, n.Load())
}

func TestGetRefusesAnotherChecksum(t *testing.T) {
	t.Parallel()
	srv, n := server(t)
	want := strings.Repeat("0", 64)
	_, err := File{Name: "f", URL: srv.URL, SHA256: want}.Get(t.Context(), fast)
	require.ErrorContains(t, err, "f from "+srv.URL+" has sha256 "+sum+", the lock pins "+want)
	require.EqualValues(t, 1, n.Load(), "the same bytes would come back")
}
