// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package controlplane_test

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/NVIDIA/k8s-test-infra/internal/controlplane"
	"github.com/NVIDIA/k8s-test-infra/internal/controlplane/apierror"
	"github.com/NVIDIA/k8s-test-infra/internal/controlplane/controller"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/rackstate"
)

const rackStateBatchPath = "/v1alpha1/racks/state:batchGet"

func TestRackStateBatchAnswersEachRackInRequestOrder(t *testing.T) {
	t.Parallel()
	var asked []controller.RackStateRequest
	router := rackStateRouter(t, 8, func() bool { return true },
		func(_ context.Context, requests []controller.RackStateRequest) ([]controller.RackStateResult, error) {
			asked = requests
			return []controller.RackStateResult{
				{Err: fmt.Errorf("%w: lagging", controller.ErrRackNotReady)},
				{State: servedState("rack-b")},
				{Err: fmt.Errorf("%w: recreated", controller.ErrRackNotFound)},
			}, nil
		})

	response := postRackStates(t, router, batchBody(t,
		rackstate.RackRequest{Name: "rack-a", UID: "rack-a-uid", MinPublishedGeneration: 13},
		rackstate.RackRequest{Name: "rack-b", UID: "rack-b-uid"},
		rackstate.RackRequest{Name: "rack-c", UID: "rack-c-uid", MinPublishedGeneration: 4},
	))

	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Equal(t, "application/json", response.Header().Get("Content-Type"))
	require.Equal(t, []controller.RackStateRequest{
		{Name: "rack-a", UID: "rack-a-uid", MinPublishedGeneration: 13},
		{Name: "rack-b", UID: "rack-b-uid"},
		{Name: "rack-c", UID: "rack-c-uid", MinPublishedGeneration: 4},
	}, asked)
	b := servedState("rack-b")
	want, err := json.Marshal(rackstate.BatchGetResponse{APIVersion: rackstate.APIVersion, Racks: []rackstate.BatchEntry{
		{Rack: rackstate.RackKey{Name: "rack-a", UID: "rack-a-uid"}, Status: rackstate.StatusNotReady},
		{State: &b},
		{Rack: rackstate.RackKey{Name: "rack-c", UID: "rack-c-uid"}, Status: rackstate.StatusNotFound},
	}})
	require.NoError(t, err)
	require.JSONEq(t, string(want), response.Body.String())
}

func TestRackStateBatchServesUpToItsLimitOfRacks(t *testing.T) {
	t.Parallel()
	router := rackStateRouterWith(t, func(server *controlplane.ServerConfig) { server.RackAPI.MaxRacksPerBatch = 3 },
		func() bool { return true }, serveEveryRack)
	racks := make([]rackstate.RackRequest, 0, 4)
	for i := range 4 {
		racks = append(racks, rackstate.RackRequest{Name: fmt.Sprintf("rack-%d", i), UID: "uid"})
	}

	require.Equal(t, http.StatusOK, postRackStates(t, router, batchBody(t, racks[:3]...)).Code)
	apiErr := requireError(t, postRackStates(t, router, batchBody(t, racks...)), apierror.TooManyRacks)
	require.Equal(t, "a request names at most 3 racks, not 4", apiErr.Message)
}

func TestRackStateBatchCapsItsBodyAtOneKiBPerRackItMayName(t *testing.T) {
	t.Parallel()
	router := rackStateRouterWith(t, func(server *controlplane.ServerConfig) { server.RackAPI.MaxRacksPerBatch = 2 },
		func() bool { return true }, serveEveryRack)
	longest := strings.Repeat("r", 253)
	entries := `{"racks": [{"name": "` + longest + `", "uid": "rack-0-uid", "minPublishedGeneration": 9223372036854775807}, ` +
		`{"name": "` + longest + `", "uid": "rack-1-uid", "minPublishedGeneration": 9223372036854775807}]`

	require.Equal(t, http.StatusOK, postRackStates(t, router, entries+"}").Code,
		"two racks with the longest names fit the 2 KiB that a limit of two racks allows")
	requireError(t, postRackStates(t, router, entries+strings.Repeat(" ", 2<<10)+"}"), apierror.RequestTooLarge)
}

func TestRackStateBatchRejectsARequestItCannotReadOrThatIsInvalid(t *testing.T) {
	t.Parallel()
	rack := `{"name": "rack", "uid": "rack-uid"}`
	tests := []struct {
		name   string
		body   string
		reason apierror.Reason
		// field is the invalid field an invalid request names.
		field string
	}{
		{name: "not JSON", body: `{"racks": [`, reason: apierror.UnreadableRequest},
		{
			name: "an unknown field", reason: apierror.UnreadableRequest,
			body: `{"racks": [` + rack + `], "limit": 3}`,
		},
		{
			name: "the annotation's name for the minimum", reason: apierror.UnreadableRequest,
			body: `{"racks": [{"name": "rack", "uid": "rack-uid", "minRackPublishedGeneration": 4}]}`,
		},
		{
			name: "data after the object", reason: apierror.UnreadableRequest,
			body: `{"racks": [` + rack + `]} {}`,
		},
		{
			name: "no racks", reason: apierror.InvalidRequest,
			body: `{"racks": []}`, field: "racks",
		},
		{
			name: "a rack without a name", reason: apierror.InvalidRequest,
			body: `{"racks": [` + rack + `, {"uid": "rack-uid"}]}`, field: "racks[1].name",
		},
		{
			name: "a rack without a UID", reason: apierror.InvalidRequest,
			body: `{"racks": [{"name": "rack"}]}`, field: "racks[0].uid",
		},
		{
			name: "a negative minimum", reason: apierror.InvalidRequest,
			body:  `{"racks": [{"name": "rack", "uid": "rack-uid", "minPublishedGeneration": -1}]}`,
			field: "racks[0].minPublishedGeneration",
		},
		{
			name: "a body over its cap", reason: apierror.RequestTooLarge,
			body: `{"racks": [{"name": "` + strings.Repeat("r", 1<<20) + `", "uid": "rack-uid"}]}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var compiled atomic.Bool
			router := rackStateRouter(t, 8, func() bool { return true },
				func(context.Context, []controller.RackStateRequest) ([]controller.RackStateResult, error) {
					compiled.Store(true)
					return nil, errors.New("no rack is compiled for a request that can't be read")
				})

			apiErr := requireError(t, postRackStates(t, router, tt.body), tt.reason)

			require.False(t, compiled.Load())
			require.Nil(t, apiErr.Details)
			if tt.field != "" {
				require.Contains(t, apiErr.Message, tt.field)
			}
		})
	}
}

func TestRouterAnswersAnUnknownPathOrMethodWithAnAPIError(t *testing.T) {
	t.Parallel()
	router := rackStateRouter(t, 8, func() bool { return true }, serveEveryRack)

	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, rackStateBatchPath, nil))
	requireError(t, response, apierror.MethodNotAllowed)
	require.Equal(t, []string{http.MethodPost}, response.Header().Values("Allow"))

	response = httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1alpha1/racks", nil))
	requireError(t, response, apierror.UnknownPath)
}

func TestRackStateBatchAnswers503UntilTheReplicaIsReady(t *testing.T) {
	t.Parallel()
	body := batchBody(t, rackstate.RackRequest{Name: "rack", UID: "rack-uid"})

	var compiled atomic.Bool
	notReady := rackStateRouter(t, 8, func() bool { return false },
		func(context.Context, []controller.RackStateRequest) ([]controller.RackStateResult, error) {
			compiled.Store(true)
			return nil, errors.New("a replica that isn't ready compiles no rack")
		})
	requireError(t, postRackStates(t, notReady, body), apierror.NotReady)
	require.False(t, compiled.Load())

	unsynced := rackStateRouter(t, 8, func() bool { return true },
		func(context.Context, []controller.RackStateRequest) ([]controller.RackStateResult, error) {
			return nil, fmt.Errorf("%w: %w", controller.ErrRackNotReady, controller.ErrCacheNotReady)
		})
	requireError(t, postRackStates(t, unsynced, body), apierror.NotReady)
}

func TestRackStateBatchAnswers429BeyondItsLimitOfConcurrentBatches(t *testing.T) {
	t.Parallel()
	entered, release := make(chan struct{}), make(chan struct{})
	var blocking atomic.Bool
	blocking.Store(true)
	router := rackStateRouter(t, 1, func() bool { return true },
		func(ctx context.Context, requests []controller.RackStateRequest) ([]controller.RackStateResult, error) {
			if blocking.CompareAndSwap(true, false) {
				close(entered)
				<-release
			}
			return serveEveryRack(ctx, requests)
		})
	body := batchBody(t, rackstate.RackRequest{Name: "rack", UID: "rack-uid"})
	first := make(chan *httptest.ResponseRecorder)
	go func() { first <- postRackStates(t, router, body) }()
	<-entered

	busy := postRackStates(t, router, body)

	apiErr := requireError(t, busy, apierror.TooManyBatches)
	delay, asked := apiErr.RetryAfter()
	require.True(t, asked)
	require.Equal(t, time.Second, delay)
	require.Equal(t, "1", busy.Header().Get("Retry-After"), "the header repeats the delay for any HTTP client")
	close(release)
	require.Equal(t, http.StatusOK, (<-first).Code)
	require.Equal(t, http.StatusOK, postRackStates(t, router, body).Code, "a finished batch frees its slot")
}

func TestRackStateBatchTakesItsSlotOnlyOnceItsBodyIsRead(t *testing.T) {
	t.Parallel()
	router := rackStateRouter(t, 1, func() bool { return true }, serveEveryRack)
	body, sender := io.Pipe()
	slow := make(chan *httptest.ResponseRecorder)
	go func() {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodPost, rackStateBatchPath, body))
		slow <- response
	}()
	// A pipe's write returns once the handler has read it, so the slow
	// request is past its readiness check and still reading its body.
	_, err := sender.Write([]byte(`{"racks": [`))
	require.NoError(t, err)

	require.Equal(t, http.StatusOK,
		postRackStates(t, router, batchBody(t, rackstate.RackRequest{Name: "rack", UID: "rack-uid"})).Code,
		"a client that is still sending its body holds no slot")

	_, err = sender.Write([]byte(`{"name": "rack", "uid": "rack-uid"}]}`))
	require.NoError(t, err)
	require.NoError(t, sender.Close())
	require.Equal(t, http.StatusOK, (<-slow).Code)
}

// TestRackStateBatchStopsWaitingForAStalledBody changes a package timeout, so
// it doesn't run in parallel.
func TestRackStateBatchStopsWaitingForAStalledBody(t *testing.T) {
	controlplane.SetRackStateReadTimeout(t, 50*time.Millisecond)
	tests := []struct {
		name   string
		ready  bool
		status int
		reason apierror.Reason
	}{
		{name: "a ready replica", ready: true, status: http.StatusBadRequest, reason: apierror.UnreadableRequest},
		{name: "a replica that isn't ready", status: http.StatusServiceUnavailable, reason: apierror.NotReady},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(rackStateRouter(t, 1, func() bool { return tt.ready }, serveEveryRack))
			t.Cleanup(server.Close)
			body, sender := io.Pipe()
			go func() { _, _ = sender.Write([]byte(`{"racks": [`)) }()
			// A client waits for its request body to end even after it gives
			// up on the response, so the test ends the body if the replica
			// doesn't answer.
			giveUp := time.AfterFunc(5*time.Second, func() {
				sender.CloseWithError(errors.New("the replica didn't answer a stalled body"))
			})
			t.Cleanup(func() {
				giveUp.Stop()
				_ = sender.Close()
			})
			request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+rackStateBatchPath, body)
			require.NoError(t, err)

			response, err := server.Client().Do(request)

			require.NoError(t, err, "the replica answers a body that stops arriving instead of waiting for it")
			t.Cleanup(func() { _ = response.Body.Close() })
			require.Equal(t, tt.status, response.StatusCode)
			var apiErr apierror.Error
			require.NoError(t, json.NewDecoder(response.Body).Decode(&apiErr))
			require.Equal(t, tt.reason, apiErr.Reason)
		})
	}
}

func TestRackStateBatchCompressesItsResponse(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(rackStateRouter(t, 8, func() bool { return true }, serveEveryRack))
	t.Cleanup(server.Close)
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+rackStateBatchPath,
		strings.NewReader(batchBody(t, rackstate.RackRequest{Name: "rack", UID: "rack-uid"})))
	require.NoError(t, err)
	request.Header.Set("Accept-Encoding", "gzip")

	response, err := server.Client().Do(request)

	require.NoError(t, err)
	t.Cleanup(func() { _ = response.Body.Close() })
	require.Equal(t, http.StatusOK, response.StatusCode)
	require.Equal(t, "gzip", response.Header.Get("Content-Encoding"))
	reader, err := gzip.NewReader(response.Body)
	require.NoError(t, err)
	var decoded rackstate.BatchGetResponse
	require.NoError(t, json.NewDecoder(reader).Decode(&decoded))
	require.Len(t, decoded.Racks, 1)
}

func TestRackStateBatchAnswersNothingToAClientThatLeft(t *testing.T) {
	t.Parallel()
	router := rackStateRouter(t, 1, func() bool { return true },
		func(ctx context.Context, _ []controller.RackStateRequest) ([]controller.RackStateResult, error) {
			return nil, ctx.Err()
		})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	response := httptest.NewRecorder()

	router.ServeHTTP(response, httptest.NewRequestWithContext(ctx, http.MethodPost, rackStateBatchPath,
		strings.NewReader(batchBody(t, rackstate.RackRequest{Name: "rack", UID: "rack-uid"}))))

	require.Zero(t, response.Body.Len())
}

// TestRackStateBatchFailsWhenARackFailsForAnotherReason replaces the global
// logger, so it doesn't run in parallel.
func TestRackStateBatchFailsWhenARackFailsForAnotherReason(t *testing.T) {
	core, logs := observer.New(zapcore.ErrorLevel)
	t.Cleanup(zap.ReplaceGlobals(zap.New(core)))
	var failing atomic.Bool
	failing.Store(true)
	router := rackStateRouter(t, 1, func() bool { return true },
		func(ctx context.Context, requests []controller.RackStateRequest) ([]controller.RackStateResult, error) {
			results, err := serveEveryRack(ctx, requests)
			if failing.CompareAndSwap(true, false) {
				results[1].Err = errors.New("rack cache contained *v1.Node")
			}
			return results, err
		})
	body := batchBody(t, rackstate.RackRequest{Name: "rack-a", UID: "rack-a-uid"},
		rackstate.RackRequest{Name: "rack-b", UID: "rack-b-uid"})

	apiErr := requireError(t, postRackStates(t, router, body), apierror.InternalError)

	require.Contains(t, apiErr.Message, `rack "rack-b"`, "retrying wouldn't help the rack, so it must not read as NotReady")
	require.Equal(t, 1, logs.FilterMessage("Failed to answer a rack state batch").Len())
	require.Equal(t, http.StatusOK, postRackStates(t, router, body).Code, "a failed batch frees its slot")
}

// TestRouterAnswersAPanicWithAnInternalError replaces the global logger,
// so it doesn't run in parallel.
func TestRouterAnswersAPanicWithAnInternalError(t *testing.T) {
	core, logs := observer.New(zapcore.ErrorLevel)
	t.Cleanup(zap.ReplaceGlobals(zap.New(core)))
	router := rackStateRouter(t, 1, func() bool { return true },
		func(context.Context, []controller.RackStateRequest) ([]controller.RackStateResult, error) {
			panic("a bug in the read")
		})
	body := batchBody(t, rackstate.RackRequest{Name: "rack", UID: "rack-uid"})

	requireError(t, postRackStates(t, router, body), apierror.InternalError)

	require.Equal(t, 1, logs.FilterMessage("HTTP handler panicked").Len())
}

type rackStatesFunc = func(context.Context, []controller.RackStateRequest) ([]controller.RackStateResult, error)

func rackStateRouter(t *testing.T, maxConcurrentBatches int, ready func() bool, states rackStatesFunc) http.Handler {
	t.Helper()
	return rackStateRouterWith(t, func(server *controlplane.ServerConfig) {
		server.RackAPI.MaxConcurrentBatches = maxConcurrentBatches
	}, ready, states)
}

func rackStateRouterWith(
	t *testing.T,
	configure func(*controlplane.ServerConfig),
	ready func() bool,
	states rackStatesFunc,
) http.Handler {
	t.Helper()
	cfg := controlplane.DefaultConfig()
	configure(&cfg.Server)
	return controlplane.NewRouter(cfg.Server, testReplica{ready: ready, states: states})
}

func serveEveryRack(_ context.Context, requests []controller.RackStateRequest) ([]controller.RackStateResult, error) {
	results := make([]controller.RackStateResult, 0, len(requests))
	for _, request := range requests {
		results = append(results, controller.RackStateResult{State: servedState(request.Name)})
	}
	return results, nil
}

func servedState(name string) rackstate.RackState {
	return rackstate.RackState{
		Rack:  rackstate.Rack{Name: name, UID: "uid", PublishedGeneration: 3},
		Nodes: []rackstate.Slot{{Index: 0}},
	}
}

func batchBody(t *testing.T, racks ...rackstate.RackRequest) string {
	t.Helper()
	body, err := json.Marshal(rackstate.BatchGetRequest{Racks: racks})
	require.NoError(t, err)
	return string(body)
}

// requireError checks that the response is the API error with the reason and
// its code, and returns it.
func requireError(t *testing.T, response *httptest.ResponseRecorder, reason apierror.Reason) apierror.Error {
	t.Helper()
	require.Equal(t, reason.Code(), response.Code, response.Body.String())
	require.Equal(t, "application/json", response.Header().Get("Content-Type"))
	var apiErr apierror.Error
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &apiErr))
	require.Equal(t, reason, apiErr.Reason)
	require.Equal(t, reason.Code(), apiErr.Code)
	require.NotEmpty(t, apiErr.Message)
	return apiErr
}

func postRackStates(t *testing.T, router http.Handler, body string) *httptest.ResponseRecorder {
	t.Helper()
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodPost, rackStateBatchPath,
		strings.NewReader(body)))
	return response
}
