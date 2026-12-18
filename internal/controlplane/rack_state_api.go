// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/NVIDIA/k8s-test-infra/internal/controlplane/apierror"
	"github.com/NVIDIA/k8s-test-infra/internal/controlplane/controller"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/rackstate"
)

const (
	rackStateBatchPath = "/v1alpha1/racks/state:batchGet"
	// rackStateRequestBytesPerRack caps a request's body by the racks it may
	// name: one rack's entry, with a 253-character name, a UID and a
	// generation, takes under 400 bytes.
	rackStateRequestBytesPerRack = 1 << 10
	// rackStateWriteTimeout bounds a client that stalls while it reads a
	// response, so it can't hold its batch slot.
	rackStateWriteTimeout = 30 * time.Second
	// rackStateRetryAfter is a busy replica's hint: the KWOK data plane sends
	// its queue of racks once a second.
	rackStateRetryAfter = time.Second
)

// rackStateReadTimeout bounds a client that stalls while it sends a request.
// Tests shorten it.
var rackStateReadTimeout = 10 * time.Second

// rackStateAPI serves the states of many racks per request, so the KWOK data
// plane's request rate doesn't grow with its rack count.
type rackStateAPI struct {
	replica Replica
	// slots holds one token per batch being served.
	slots    chan struct{}
	maxRacks int
}

func newRackStateAPI(replica Replica, cfg RackAPIConfig) *rackStateAPI {
	return &rackStateAPI{
		replica:  replica,
		slots:    make(chan struct{}, cfg.MaxConcurrentBatches),
		maxRacks: cfg.MaxRacksPerBatch,
	}
}

// batchGet serves POST /v1alpha1/racks/state:batchGet.
func (a *rackStateAPI) batchGet(w http.ResponseWriter, r *http.Request) {
	// net/http reads a body that the handler left unread before it writes the
	// response, so the deadline bounds the 503 below too. It clears the
	// deadline once the body is read to its end, before it watches the
	// connection for a client that leaves.
	setDeadline(http.NewResponseController(w).SetReadDeadline, time.Now().Add(rackStateReadTimeout))

	if !a.replica.Ready() {
		writeError(w, apierror.New(apierror.NotReady, "this control plane replica is not ready"))
		return
	}

	requests, err := a.readRequests(w, r)
	if err != nil {
		writeError(w, err)
		return
	}

	select {
	case a.slots <- struct{}{}:
		defer func() { <-a.slots }()
	default:
		writeError(w, apierror.New(apierror.TooManyBatches,
			"this control plane replica serves its limit of concurrent rack state batches").
			WithRetryAfter(rackStateRetryAfter))
		return
	}

	body, err := a.answer(r.Context(), requests)
	if ctxErr := r.Context().Err(); ctxErr != nil {
		zap.L().Debug("Client left before its rack state batch was answered", zap.Error(ctxErr))
		return
	}
	if err != nil {
		if codeOf(err) == http.StatusInternalServerError {
			zap.L().Error("Failed to answer a rack state batch",
				zap.Int("racks", len(requests)),
				zap.Error(err),
			)
		}
		writeError(w, err)
		return
	}

	setDeadline(http.NewResponseController(w).SetWriteDeadline, time.Now().Add(rackStateWriteTimeout))
	w.Header().Set("Content-Type", "application/json")
	if _, err := w.Write(body); err != nil {
		zap.L().Debug("Failed to write a rack state batch", zap.Error(err))
	}
}

// readRequests reads and checks a batch request.
func (a *rackStateAPI) readRequests(w http.ResponseWriter, r *http.Request) ([]controller.RackStateRequest, error) {
	limit := int64(a.maxRacks) * rackStateRequestBytesPerRack
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	decoder.DisallowUnknownFields()
	var request rackstate.BatchGetRequest
	if err := decoder.Decode(&request); err != nil {
		return nil, decodeError(err, limit)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if err != nil {
			return nil, decodeError(err, limit)
		}
		return nil, apierror.New(apierror.UnreadableRequest, "the request has data after its JSON object")
	}

	return rackStateRequests(request, a.maxRacks)
}

func decodeError(err error, limit int64) error {
	if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
		return apierror.New(apierror.RequestTooLarge, fmt.Sprintf("the body is over %d bytes", limit))
	}
	return apierror.New(apierror.UnreadableRequest, fmt.Sprintf("decode the request: %v", err))
}

// rackStateRequests checks each rack a batch names, and reports every invalid
// field at once. Too many racks has a reason of its own: a client can split
// its batch.
func rackStateRequests(request rackstate.BatchGetRequest, maxRacks int) ([]controller.RackStateRequest, error) {
	if len(request.Racks) > maxRacks {
		return nil, apierror.New(apierror.TooManyRacks,
			fmt.Sprintf("a request names at most %d racks, not %d", maxRacks, len(request.Racks)))
	}

	var invalid []string
	if len(request.Racks) == 0 {
		invalid = append(invalid, "racks must name at least one rack")
	}
	requests := make([]controller.RackStateRequest, 0, len(request.Racks))
	for i, rack := range request.Racks {
		if rack.Name == "" {
			invalid = append(invalid, fmt.Sprintf("racks[%d].name is required", i))
		}
		if rack.UID == "" {
			invalid = append(invalid, fmt.Sprintf("racks[%d].uid is required", i))
		}
		if rack.MinPublishedGeneration < 0 {
			invalid = append(invalid, fmt.Sprintf("racks[%d].minPublishedGeneration must not be negative", i))
		}
		requests = append(requests, controller.RackStateRequest{
			Name: rack.Name, UID: rack.UID, MinPublishedGeneration: rack.MinPublishedGeneration,
		})
	}
	if len(invalid) > 0 {
		return nil, apierror.New(apierror.InvalidRequest, "the request is invalid: "+strings.Join(invalid, "; "))
	}

	return requests, nil
}

// answer compiles the requested racks and encodes the response. A rack that
// fails for another reason than a lagging cache fails the batch: retrying
// wouldn't help it, so it must not read as NotReady.
func (a *rackStateAPI) answer(ctx context.Context, requests []controller.RackStateRequest) ([]byte, error) {
	results, err := a.replica.RackStates(ctx, requests)
	if errors.Is(err, controller.ErrCacheNotReady) {
		return nil, apierror.New(apierror.NotReady, err.Error())
	}
	if err != nil {
		return nil, apierror.Internal(err)
	}
	if len(results) != len(requests) {
		return nil, apierror.Internal(fmt.Errorf("compiled %d results for %d racks", len(results), len(requests)))
	}

	response := rackstate.BatchGetResponse{APIVersion: rackstate.APIVersion, Racks: make([]rackstate.BatchEntry, 0, len(results))}
	for i, result := range results {
		entry, err := batchEntry(requests[i], result)
		if err != nil {
			return nil, apierror.Internal(err)
		}
		response.Racks = append(response.Racks, entry)
	}

	body, err := json.Marshal(response)
	if err != nil {
		return nil, apierror.Internal(fmt.Errorf("encode the rack state batch: %w", err))
	}
	return body, nil
}

func batchEntry(request controller.RackStateRequest, result controller.RackStateResult) (rackstate.BatchEntry, error) {
	key := rackstate.RackKey{Name: request.Name, UID: request.UID}
	switch {
	case result.Err == nil:
		return rackstate.BatchEntry{State: &result.State}, nil
	case errors.Is(result.Err, controller.ErrRackNotFound):
		return rackstate.BatchEntry{Rack: key, Status: rackstate.StatusNotFound}, nil
	case errors.Is(result.Err, controller.ErrRackNotReady):
		return rackstate.BatchEntry{Rack: key, Status: rackstate.StatusNotReady}, nil
	default:
		return rackstate.BatchEntry{}, fmt.Errorf("compile rack %q: %w", request.Name, result.Err)
	}
}

// setDeadline sets a connection deadline. A writer without one, such as a
// test recorder, serves the request without a deadline.
func setDeadline(set func(time.Time) error, deadline time.Time) {
	if err := set(deadline); err != nil && !errors.Is(err, http.ErrNotSupported) {
		zap.L().Debug("Failed to set a connection deadline", zap.Error(err))
	}
}
