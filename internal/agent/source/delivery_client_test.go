// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package source

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/delivery"
)

var deliveryTestNode = delivery.NodeIdentity{NodeName: "worker-01", NodeUID: "node-instance-a"}

func deliveryFixture(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile("../../sgpu/delivery/testdata/" + name + ".json")
	require.NoError(t, err)
	return string(data)
}

func TestDeliveryClientFetch(t *testing.T) {
	t.Parallel()
	const uid = "node+id?x=1&value/%雪"
	snapshot := strings.Replace(deliveryFixture(t, "unassigned"), deliveryTestNode.NodeUID, uid, 1)
	snapshot = `{"futureInformation":true,` + strings.TrimPrefix(snapshot, "{")

	type request struct {
		method, path, accept, authorization string
		query                               url.Values
	}
	requests := make(chan request, 2)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- request{r.Method, r.URL.EscapedPath(), r.Header.Get("Accept"), r.Header.Get("Authorization"), r.URL.Query()}
		w.Header().Set("Content-Type", `Application/JSON; charset="utf-8"`)
		_, _ = io.WriteString(w, snapshot)
	}))
	defer srv.Close()

	token := "before-rotation"
	client, err := NewDeliveryClient(srv.URL+"/", srv.Client(), func(context.Context) (string, error) {
		return token, nil
	})
	require.NoError(t, err)

	node := delivery.NodeIdentity{NodeName: "worker-01", NodeUID: uid}
	cursor := delivery.Cursor{AssignmentRevision: 9, RackDeliveryGeneration: 0}
	for _, lastApplied := range []*delivery.Cursor{nil, &cursor} {
		got, err := client.Fetch(t.Context(), delivery.Request{Node: node, LastApplied: lastApplied})
		require.NoError(t, err)
		require.Equal(t, node, got.Node)
		require.Equal(t, cursor, got.Cursor)
		require.Equal(t, delivery.Unassigned, got.State)
		query := url.Values{"nodeUID": {uid}}
		if lastApplied != nil {
			query.Set("lastAppliedAssignmentRevision", "9")
			query.Set("lastAppliedRackDeliveryGeneration", "0")
		}
		require.Equal(t, request{http.MethodGet, "/v1alpha1/nodes/worker-01/state", "application/json", "Bearer " + token, query}, <-requests)
		token = "after-rotation"
	}
}

func TestPollRejectsReservedShimSuffixBeforeStaging(t *testing.T) {
	t.Parallel()
	snapshot := testAssignedSnapshot(t)
	snapshot.Configuration.NVML.System.DriverVersion = "1"
	payload, err := json.Marshal(snapshot)
	require.NoError(t, err)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(payload)
	}))
	defer srv.Close()
	client, err := NewDeliveryClient(srv.URL, srv.Client(), nil)
	require.NoError(t, err)

	store := &memoryCheckpoint{}
	s := ControlPlaneSource{
		name: snapshot.Node.NodeName, store: store, client: client,
		lookup: func(context.Context, string) (string, error) { return snapshot.Node.NodeUID, nil },
	}
	var p deliveryProgress
	err = s.poll(t.Context(), &p, func(context.Context, *agent.State, func() error) error {
		t.Fatal("an aliasing driver version must not reach host reconciliation")
		return nil
	})
	require.ErrorContains(t, err, "invalid delivery snapshot")
	require.Nil(t, p.pending)
	require.Empty(t, store.owner)
	require.Empty(t, store.stored)
}

func TestDeliveryClientRejectsBadConfiguration(t *testing.T) {
	t.Parallel()
	for _, base := range []string{
		"", "//example.org", "https:example.org", "https://:443", "http://example.org", "https://example.org/api",
		"https://example.org/%2F", "https://user:secret@example.org", "https://example.org?", "https://example.org?token=secret",
		"https://example.org#", "https://example.org#secret", "https://%zz-secret",
	} {
		_, err := NewDeliveryClient(base, &http.Client{}, nil)
		require.Error(t, err, "%q", base)
		require.NotContains(t, err.Error(), "secret")
	}
	_, err := NewDeliveryClient("https://example.org", nil, nil)
	require.Error(t, err)
}

func TestDeliveryClientVerifiesTLS(t *testing.T) {
	t.Parallel()
	var requests atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests.Add(1) }))
	defer srv.Close()

	client, err := NewDeliveryClient(srv.URL, &http.Client{}, nil)
	require.NoError(t, err)
	_, err = client.Fetch(t.Context(), delivery.Request{Node: deliveryTestNode})
	require.Error(t, err, "test certificate must not be trusted by the default transport")
	require.Zero(t, requests.Load())

	transport := srv.Client().Transport.(*http.Transport).Clone()
	transport.TLSClientConfig.ServerName = "wrong.example.org"
	_, err = NewDeliveryClient(srv.URL, &http.Client{Transport: transport}, nil)
	require.Error(t, err)
	transport.TLSClientConfig.ServerName = ""
	transport.TLSClientConfig.InsecureSkipVerify = true
	_, err = NewDeliveryClient(srv.URL, &http.Client{Transport: transport}, nil)
	require.Error(t, err)
}

func TestDeliveryClientRejectsInvalidRequestBeforeAuth(t *testing.T) {
	t.Parallel()
	client, err := NewDeliveryClient("https://example.org", &http.Client{}, func(context.Context) (string, error) {
		t.Fatal("token callback invoked for invalid request")
		return "", nil
	})
	require.NoError(t, err)
	for _, request := range []delivery.Request{
		{Node: delivery.NodeIdentity{NodeName: "../worker-01", NodeUID: "node-instance-a"}},
		{Node: delivery.NodeIdentity{NodeName: "worker-01"}},
		{Node: deliveryTestNode, LastApplied: &delivery.Cursor{}},
		{Node: deliveryTestNode, LastApplied: &delivery.Cursor{AssignmentRevision: 7, RackDeliveryGeneration: -1}},
	} {
		_, err := client.Fetch(t.Context(), request)
		require.Error(t, err)
	}
}

func TestDeliveryClientDoesNotFollowRedirectsOrMutateClient(t *testing.T) {
	t.Parallel()
	var targetHits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/target" {
			targetHits.Add(1)
			return
		}
		w.Header().Set("Location", "/target")
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	defer srv.Close()

	var redirectCalls atomic.Int32
	underlying := *srv.Client()
	underlying.CheckRedirect = func(*http.Request, []*http.Request) error {
		redirectCalls.Add(1)
		return http.ErrUseLastResponse
	}
	client, err := NewDeliveryClient(srv.URL, &underlying, func(context.Context) (string, error) { return "secret", nil })
	require.NoError(t, err)
	_, err = client.Fetch(t.Context(), delivery.Request{Node: deliveryTestNode})
	var status *DeliveryHTTPError
	require.ErrorAs(t, err, &status)
	require.Equal(t, http.StatusTemporaryRedirect, status.StatusCode)
	require.Zero(t, targetHits.Load())
	require.Zero(t, redirectCalls.Load())
	require.ErrorIs(t, underlying.CheckRedirect(nil, nil), http.ErrUseLastResponse)
	require.EqualValues(t, 1, redirectCalls.Load())
}

func TestDeliveryClientValidatesSnapshot(t *testing.T) {
	t.Parallel()
	assigned := deliveryFixture(t, "assigned-a100")
	for _, tc := range []struct {
		name, mediaType, body string
		wantOK                bool
	}{
		{name: "assigned", mediaType: "application/json", body: assigned, wantOK: true},
		{name: "missing media type", body: assigned},
		{name: "wrong media type", mediaType: "text/plain", body: assigned},
		{name: "malformed media type", mediaType: "application/json; =", body: assigned},
		{name: "malformed body", mediaType: "application/json", body: "{"},
		{name: "trailing data", mediaType: "application/json", body: assigned + " {}"},
		{name: "UID mismatch", mediaType: "application/json", body: strings.Replace(assigned, deliveryTestNode.NodeUID, "replacement", 1)},
		{name: "name mismatch", mediaType: "application/json", body: strings.Replace(assigned, deliveryTestNode.NodeName, "worker-02", 1)},
		{name: "unknown API version", mediaType: "application/json", body: strings.Replace(assigned, delivery.APIVersion, "secret-version", 1)},
		{name: "cursor regression", mediaType: "application/json", body: strings.Replace(assigned, `"rackDeliveryGeneration": 12`, `"rackDeliveryGeneration": 11`, 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header()["Content-Type"] = []string{tc.mediaType} // suppress net/http sniffing
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			client, err := NewDeliveryClient(srv.URL, srv.Client(), nil)
			require.NoError(t, err)
			request := delivery.Request{Node: deliveryTestNode, LastApplied: &delivery.Cursor{AssignmentRevision: 7, RackDeliveryGeneration: 12}}
			got, err := client.Fetch(t.Context(), request)
			if tc.wantOK {
				require.NoError(t, err)
				require.Equal(t, delivery.Assigned, got.State)
				require.NotNil(t, got.Configuration)
			} else {
				require.Error(t, err)
				require.NotContains(t, err.Error(), "secret")
				require.Zero(t, got)
			}
		})
	}
}

func TestDeliveryClientStatusAndRetryAfter(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, mediaType, body, retryAfter string
		status                            int
		wantCode                          delivery.ErrorCode
		wantRetryAfter                    time.Duration
	}{
		{name: "invalid request", status: http.StatusBadRequest, mediaType: "application/json", body: `{"code":"InvalidRequest","message":"secret"}`, wantCode: delivery.InvalidRequest},
		{name: "identity mismatch", status: http.StatusConflict, mediaType: "application/json; charset=utf-8", body: `{"code":"NodeUIDMismatch","message":"secret"}`, retryAfter: "9", wantCode: delivery.NodeUIDMismatch},
		{name: "not ready", status: http.StatusServiceUnavailable, mediaType: "application/json", body: deliveryFixture(t, "not-ready"), retryAfter: "9", wantCode: delivery.ConfigurationNotReady, wantRetryAfter: 9 * time.Second},
		{name: "capped delay", status: http.StatusServiceUnavailable, retryAfter: "99999999999999999999999999", wantRetryAfter: 2 * time.Minute},
		{name: "capped HTTP-date", status: http.StatusServiceUnavailable, retryAfter: time.Now().Add(time.Hour).UTC().Format(http.TimeFormat), wantRetryAfter: 2 * time.Minute},
		{name: "past HTTP-date", status: http.StatusServiceUnavailable, retryAfter: time.Now().Add(-time.Hour).UTC().Format(http.TimeFormat)},
		{name: "invalid delay", status: http.StatusServiceUnavailable, retryAfter: "-5"},
		{name: "unexpected code", status: http.StatusConflict, mediaType: "application/json", body: `{"code":"secret"}`},
		{name: "wrong code for status", status: http.StatusConflict, mediaType: "application/json", body: `{"code":"ConfigurationNotReady"}`},
		{name: "bad JSON", status: http.StatusConflict, mediaType: "application/json", body: `{"code":"NodeUIDMismatch"} {"secret":`},
		{name: "wrong media type", status: http.StatusConflict, mediaType: "text/plain", body: `{"code":"NodeUIDMismatch"}`},
		{name: "not found is not withdrawal", status: http.StatusNotFound, mediaType: "application/json", body: deliveryFixture(t, "unassigned")},
		{name: "unauthorized", status: http.StatusUnauthorized},
		{name: "not modified", status: http.StatusNotModified},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", tc.mediaType)
				w.Header().Set("Retry-After", tc.retryAfter)
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			client, err := NewDeliveryClient(srv.URL, srv.Client(), nil)
			require.NoError(t, err)
			got, err := client.Fetch(t.Context(), delivery.Request{Node: deliveryTestNode})
			var status *DeliveryHTTPError
			require.ErrorAs(t, err, &status)
			require.Equal(t, tc.status, status.StatusCode)
			require.Equal(t, tc.wantCode, status.Code)
			require.Equal(t, tc.wantRetryAfter, status.RetryAfter)
			require.NotContains(t, err.Error(), "secret")
			require.Zero(t, got)
		})
	}
}

func TestDeliveryClientBoundsPlainAndDecompressedBodies(t *testing.T) {
	t.Parallel()
	for _, zipped := range []bool{false, true} {
		name := "plain"
		if zipped {
			name = "gzip"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			snapshot := deliveryFixture(t, "unassigned")
			// With unlimited reads this is a valid snapshot. Exercise both sides of the limit.
			padded := snapshot + strings.Repeat(" ", maxDeliveryBodyBytes-len(snapshot))
			var oversized atomic.Bool
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				var body io.Writer = w
				if zipped {
					w.Header().Set("Content-Encoding", "gzip")
					gz := gzip.NewWriter(w)
					defer func() { _ = gz.Close() }() // The GET assertions catch a failed fixture write.
					body = gz
				}
				_, _ = io.WriteString(body, padded)
				if oversized.Load() {
					_, _ = io.WriteString(body, " ")
				}
			}))
			defer srv.Close()
			client, err := NewDeliveryClient(srv.URL, srv.Client(), nil)
			require.NoError(t, err)
			request := delivery.Request{Node: deliveryTestNode}
			_, err = client.Fetch(t.Context(), request)
			require.NoError(t, err)
			oversized.Store(true)
			got, err := client.Fetch(t.Context(), request)
			require.ErrorContains(t, err, "too large")
			require.Zero(t, got)
		})
	}
}

type stalledDeliveryResponse struct {
	ctx         context.Context
	readStarted bool
}

func (s *stalledDeliveryResponse) RoundTrip(req *http.Request) (*http.Response, error) {
	s.ctx = req.Context()
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(s),
	}, nil
}

func (s *stalledDeliveryResponse) Read([]byte) (int, error) {
	s.readStarted = true
	<-s.ctx.Done()
	return 0, s.ctx.Err()
}

func TestDeliveryClientTimeoutIncludesResponseBody(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const timeout = 200 * time.Millisecond
		client, err := NewDeliveryClient("https://example.org", &http.Client{Timeout: timeout}, nil)
		require.NoError(t, err)

		// Return headers before virtual time can advance and stall only in
		// Body.Read, without a handler that could race the timeout with EOF.
		stalled := &stalledDeliveryResponse{}
		client.http.Transport = stalled

		start := time.Now()
		got, err := client.Fetch(t.Context(), delivery.Request{Node: deliveryTestNode})
		require.True(t, stalled.readStarted, "Fetch must enter Body.Read")
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, timeout, time.Since(start), "the HTTP client timeout must win over the delivery request timeout")
		require.Zero(t, got)
	})
}

func TestDeliveryClientRedactsTokenCallbackError(t *testing.T) {
	t.Parallel()
	client, err := NewDeliveryClient("https://example.org", &http.Client{}, func(ctx context.Context) (string, error) {
		deadline, ok := ctx.Deadline()
		require.True(t, ok)
		require.LessOrEqual(t, time.Until(deadline), 5*time.Second)
		return "", errors.New("secret")
	})
	require.NoError(t, err)
	_, err = client.Fetch(t.Context(), delivery.Request{Node: deliveryTestNode})
	require.ErrorContains(t, err, "token")
	require.NotContains(t, err.Error(), "secret")
}
