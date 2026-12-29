// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package dataplane

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"
	"k8s.io/client-go/util/workqueue"

	"github.com/NVIDIA/k8s-test-infra/internal/controlplane/apierror"
	state "github.com/NVIDIA/k8s-test-infra/internal/sgpu/rackstate"
)

type rackFetcher struct {
	*rackViews
	queue workqueue.TypedDelayingInterface[*trackedRack]
	// Use the same per-rack counter for both server-directed and local retries.
	retries  workqueue.TypedRateLimiter[*trackedRack]
	endpoint string
	client   *http.Client
	options  BatchConfig
}

func newRackFetcher(c Config, views *rackViews) (*rackFetcher, error) {
	endpoint, err := url.JoinPath(c.ControlPlaneURL, "v1alpha1/racks/state:batchGet")
	if err != nil {
		return nil, fmt.Errorf("build rack-state endpoint: %w", err)
	}
	retries := workqueue.NewTypedItemExponentialFailureRateLimiter[*trackedRack](time.Second, time.Minute)
	return &rackFetcher{
		rackViews: views, options: c.Batch,
		queue: workqueue.NewTypedDelayingQueue[*trackedRack](), retries: retries,
		endpoint: endpoint,
		client:   &http.Client{Timeout: 30 * time.Second},
	}, nil
}

func (f *rackFetcher) run(ctx context.Context) error {
	group, ctx := errgroup.WithContext(ctx)
	items := make(chan *trackedRack)
	batches := make(chan []*trackedRack)
	stop := context.AfterFunc(ctx, f.queue.ShutDown)
	defer stop()
	group.Go(func() error {
		defer close(items)
		for {
			item, shutdown := f.queue.Get()
			if shutdown {
				return nil
			}
			select {
			case items <- item:
			case <-ctx.Done():
				return nil
			}
		}
	})
	group.Go(func() error { defer close(batches); f.collect(ctx, items, batches); return nil })
	for range f.options.MaxInFlight {
		group.Go(func() error {
			for batch := range batches {
				f.fetch(ctx, batch)
			}
			return nil
		})
	}
	return group.Wait()
}

func (f *rackFetcher) collect(ctx context.Context, items <-chan *trackedRack, batches chan<- []*trackedRack) {
	for first := range items {
		batch := []*trackedRack{first}
		deadline := time.NewTimer(f.options.Window)
	collect:
		for len(batch) < f.options.Size {
			select {
			case item, ok := <-items:
				if !ok {
					deadline.Stop()
					return
				}
				batch = append(batch, item)
			case <-deadline.C:
				break collect
			}
		}
		deadline.Stop()
		select {
		case batches <- batch:
		case <-ctx.Done():
			return
		}
	}
}

func (f *rackFetcher) fetch(ctx context.Context, items []*trackedRack) {
	active, requests := f.pending(items)
	if len(active) == 0 {
		return
	}
	results, delay, err := f.batchGet(ctx, requests)
	if rejection, ok := errors.AsType[*apierror.Error](err); ok && rejectsBatch(rejection.Code) {
		zap.L().Error("Control plane rejected rack state request",
			zap.Int("status", rejection.Code), zap.String("reason", string(rejection.Reason)),
			zap.Error(rejection), zap.Any("requests", requests))
		for i, item := range active {
			f.reject(item, requests[i].MinPublishedGeneration)
		}
		return
	}
	if err != nil && ctx.Err() == nil {
		zap.L().Warn("Fetch KWOK rack state", zap.Error(err), zap.Int("racks", len(active)))
	}
	for i, item := range active {
		var result state.BatchEntry
		if err == nil {
			result = results[i]
		}
		f.finish(item, requests[i].MinPublishedGeneration, result, delay)
	}
}

// Only the worker schedules follow-up work while a rack is pending. Watch
// updates can advance wanted without shortening a server or local backoff.
func (f *rackFetcher) finish(item *trackedRack, requested int64, result state.BatchEntry, delay time.Duration) {
	defer f.queue.Done(item)
	accepted := f.accept(item, requested, result)
	_, pending := f.request(item)
	if !accepted && pending {
		retryAfter := max(f.retries.When(item), delay)
		if result.Status == state.StatusNotReady || result.Status == state.StatusNotFound {
			zap.L().Debug("Retrying unavailable KWOK rack",
				zap.String("rack", item.ref.Name),
				zap.Int64("requestedGeneration", requested),
				zap.String("status", string(result.Status)),
				zap.Duration("retryAfter", retryAfter),
			)
		}
		f.queue.AddAfter(item, retryAfter)
		return
	}
	f.retries.Forget(item)
	if pending {
		f.queue.Add(item)
	}
}

func (f *rackFetcher) pending(items []*trackedRack) ([]*trackedRack, []state.RackRequest) {
	requests := make([]state.RackRequest, 0, len(items))
	active := make([]*trackedRack, 0, len(items))
	for _, item := range items {
		request, needed := f.request(item)
		if needed {
			active = append(active, item)
			requests = append(requests, request)
		} else {
			f.retries.Forget(item)
			f.queue.Done(item)
		}
	}
	return active, requests
}

func (f *rackFetcher) batchGet(ctx context.Context, racks []state.RackRequest) ([]state.BatchEntry, time.Duration, error) {
	body, err := json.Marshal(state.BatchGetRequest{Racks: racks})
	if err != nil {
		return nil, 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := f.client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		apiErr, delay := readBatchError(resp)
		return nil, delay, apiErr
	}
	var batch state.BatchGetResponse
	if err = json.NewDecoder(resp.Body).Decode(&batch); err != nil {
		return nil, 0, err
	}
	if err := validateBatch(batch, racks); err != nil {
		return nil, 0, err
	}
	return batch.Racks, 0, nil
}

// These statuses reject the contents or size of the request. Waiting alone
// cannot make the same inputs valid.
func rejectsBatch(code int) bool {
	return code == http.StatusRequestEntityTooLarge || code == http.StatusUnprocessableEntity
}

func readBatchError(resp *http.Response) (*apierror.Error, time.Duration) {
	var result apierror.Error
	// A proxy may send plain text, HTML, or a status with no body.
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&result); err != nil {
		result = apierror.Error{}
	}
	result.Code = resp.StatusCode
	if result.Message == "" {
		result.Message = "rack batch returned " + resp.Status
	}
	seconds, _ := strconv.ParseUint(resp.Header.Get("Retry-After"), 10, 31)
	delay, _ := result.RetryAfter()
	return &result, max(time.Duration(seconds)*time.Second, delay)
}

func validateBatch(batch state.BatchGetResponse, racks []state.RackRequest) error {
	if batch.APIVersion != state.APIVersion || len(batch.Racks) != len(racks) {
		return fmt.Errorf("invalid rack batch version %q or result count %d", batch.APIVersion, len(batch.Racks))
	}
	for i, result := range batch.Racks {
		key := result.Rack
		if result.State != nil {
			key = rackKey(result.State)
		}
		if key.Name != racks[i].Name || key.UID != racks[i].UID {
			return fmt.Errorf("unexpected rack identity at batch index %d", i)
		}
	}
	return nil
}
