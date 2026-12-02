// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package dataplane

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"

	api "github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	"github.com/NVIDIA/k8s-test-infra/internal/controlplane/apierror"
	state "github.com/NVIDIA/k8s-test-infra/internal/sgpu/rackstate"
)

type batchCall struct {
	racks []state.RackRequest
	reply chan batchReply
}

type batchReply struct {
	code       int
	retryAfter string
	apiErr     *apierror.Error
	results    []state.BatchEntry
}

func (reply batchReply) writeResponse(w http.ResponseWriter) error {
	if reply.code == 0 {
		return json.NewEncoder(w).Encode(state.BatchGetResponse{APIVersion: state.APIVersion, Racks: reply.results})
	}
	w.Header().Set("Retry-After", reply.retryAfter)
	w.WriteHeader(reply.code)
	if reply.apiErr == nil {
		return nil
	}
	return json.NewEncoder(w).Encode(reply.apiErr)
}

func testFetcher(t *testing.T, opts BatchConfig) (*rackFetcher, <-chan batchCall) {
	t.Helper()
	calls := make(chan batchCall, 10)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request state.BatchGetRequest
		if r.Method != http.MethodPost || r.URL.Path != "/mokka/v1alpha1/racks/state:batchGet" {
			http.NotFound(w, r)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		call := batchCall{racks: request.Racks, reply: make(chan batchReply, 1)}
		select {
		case calls <- call:
		case <-r.Context().Done():
			return
		}
		select {
		case reply := <-call.reply:
			if err := reply.writeResponse(w); err != nil {
				t.Log(err)
			}
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(server.Close)
	pods := newShardPods()
	t.Cleanup(pods.backfills.ShutDown)
	t.Cleanup(pods.allocations.ShutDown)
	f, err := newRackFetcher(Config{ControlPlaneURL: server.URL + "/mokka/", Batch: opts}, newRackViews(pods, func(labelTarget) {}))
	require.NoError(t, err)
	f.retries = workqueue.NewTypedItemExponentialFailureRateLimiter[*trackedRack](20*time.Millisecond, 100*time.Millisecond)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- f.run(ctx) }()
	t.Cleanup(func() { cancel(); require.NoError(t, <-done) })
	return f, calls
}

func watchedRack(name string, generation int64) *api.SGPURack {
	rack := &api.SGPURack{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(name + "-uid")}}
	rack.Spec.NodeType = api.NodeTypeKWOK
	rack.Spec.Nodes = []api.SGPURackNode{{NodeRef: &api.SGPUNodeReference{Name: "worker", UID: "worker-uid", AssignmentGeneration: 1}}}
	rack.Status.Published = &api.SGPURackPublication{Generation: generation}
	return rack
}

func nextBatch(t *testing.T, calls <-chan batchCall) batchCall {
	t.Helper()
	select {
	case c := <-calls:
		return c
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for a rack batch")
		return batchCall{}
	}
}

func rackResult(req state.RackRequest, revision int64) state.BatchEntry {
	return state.BatchEntry{State: &state.RackState{Rack: state.Rack{Name: req.Name, UID: req.UID, PublishedGeneration: req.MinPublishedGeneration}, Nodes: []state.Slot{{NodeRef: &api.SGPUNodeReference{Name: "worker", UID: "worker-uid", AssignmentGeneration: revision}}}}}
}

func TestFetchBatchesAndConcurrency(t *testing.T) {
	f, calls := testFetcher(t, BatchConfig{100, 100 * time.Millisecond, 2})
	for i := range 205 {
		rack := watchedRack(fmt.Sprintf("rack-%03d", i), 1)
		f.observe(rack)
		f.observe(rack)
	}
	first, second := nextBatch(t, calls), nextBatch(t, calls)
	require.Len(t, first.racks, 100)
	require.Len(t, second.racks, 100)
	select {
	case <-calls:
		t.Fatal("third concurrent request")
	case <-time.After(150 * time.Millisecond):
	}
	seen := map[types.UID]bool{}
	respond := func(c batchCall) {
		results := make([]state.BatchEntry, 0, len(c.racks))
		for _, r := range c.racks {
			require.False(t, seen[r.UID])
			seen[r.UID] = true
			results = append(results, state.BatchEntry{State: &state.RackState{Rack: state.Rack{Name: r.Name, UID: r.UID, PublishedGeneration: 1}}})
		}
		c.reply <- batchReply{results: results}
	}
	respond(second)
	last := nextBatch(t, calls)
	require.Len(t, last.racks, 5)
	respond(last)
	respond(first)
	require.Len(t, seen, 205)
}

func TestFetchMakesProgressWhileGenerationAdvances(t *testing.T) {
	f, calls := testFetcher(t, BatchConfig{1, time.Millisecond, 1})
	f.observe(watchedRack("rack", 1))
	call := nextBatch(t, calls)
	for generation := int64(1); generation <= 8; generation++ {
		require.Equal(t, generation, call.racks[0].MinPublishedGeneration)
		f.observe(watchedRack("rack", generation+1))
		call.reply <- batchReply{results: []state.BatchEntry{rackResult(call.racks[0], 1)}}
		call = nextBatch(t, calls)
		node, ok := f.node("worker-uid")
		require.True(t, ok)
		require.Equal(t, generation, node.rack.Rack.PublishedGeneration)
	}
	// A response below the requested floor still cannot replace applied state.
	below := call.racks[0]
	below.MinPublishedGeneration = 1
	call.reply <- batchReply{results: []state.BatchEntry{rackResult(below, 1)}}
	retry := nextBatch(t, calls)
	require.EqualValues(t, 9, retry.racks[0].MinPublishedGeneration)
	node, _ := f.node("worker-uid")
	require.EqualValues(t, 8, node.rack.Rack.PublishedGeneration)
}

func TestWatchUpdatesRespectRetryAfter(t *testing.T) {
	f, calls := testFetcher(t, BatchConfig{1, time.Millisecond, 1})
	f.observe(watchedRack("rack", 1))
	call := nextBatch(t, calls)
	// Cover both windows: an update during the HTTP request and another
	// after the retry has been scheduled.
	f.observe(watchedRack("rack", 2))
	start := time.Now()
	call.reply <- batchReply{code: http.StatusTooManyRequests, retryAfter: "1"}
	f.mu.RLock()
	item := f.owned["rack"]
	f.mu.RUnlock()
	require.Eventually(t, func() bool { return f.retries.NumRequeues(item) > 0 }, time.Second, time.Millisecond)
	f.observe(watchedRack("rack", 3))
	retry := nextBatch(t, calls)
	require.GreaterOrEqual(t, time.Since(start), time.Second)
	require.EqualValues(t, 3, retry.racks[0].MinPublishedGeneration)
}

func TestFetchRetryPreservesAppliedState(t *testing.T) {
	f, calls := testFetcher(t, BatchConfig{100, 10 * time.Millisecond, 2})
	rack := watchedRack("rack", 1)
	f.observe(rack)
	c := nextBatch(t, calls)
	c.reply <- batchReply{results: []state.BatchEntry{rackResult(c.racks[0], 1)}}
	require.Eventually(t, func() bool { _, ok := f.node("worker-uid"); return ok }, time.Second, time.Millisecond)
	rack = watchedRack("rack", 2)
	f.observe(rack)
	for _, failure := range []batchReply{{code: 429}, {code: 503}, {code: 500, apiErr: apierror.New(apierror.InternalError, "compile failed")}, {results: []state.BatchEntry{{Rack: state.RackKey{Name: c.racks[0].Name, UID: c.racks[0].UID}, Status: state.StatusNotReady}}}, {results: []state.BatchEntry{{Rack: state.RackKey{Name: c.racks[0].Name, UID: c.racks[0].UID}, Status: state.StatusNotFound}}}} {
		c = nextBatch(t, calls)
		require.EqualValues(t, 2, c.racks[0].MinPublishedGeneration)
		c.reply <- failure
		select {
		case <-calls:
			t.Fatal("a failed rack retried without backoff")
		case <-time.After(8 * time.Millisecond):
		}
		n, ok := f.node("worker-uid")
		require.True(t, ok)
		require.EqualValues(t, 1, n.rack.Rack.PublishedGeneration)
	}
	c = nextBatch(t, calls)
	c.reply <- batchReply{results: []state.BatchEntry{rackResult(c.racks[0], 1)}}
	require.Eventually(t, func() bool { n, ok := f.node("worker-uid"); return ok && n.rack.Rack.PublishedGeneration == 2 }, time.Second, time.Millisecond)
}

func TestInitialReadCanDeferOrDropARack(t *testing.T) {
	f, calls := testFetcher(t, BatchConfig{2, time.Millisecond * 20, 1})
	unavailable, removed := watchedRack("waiting", 1), watchedRack("leaving", 1)
	f.observe(unavailable)
	f.observe(removed)
	call := nextBatch(t, calls)
	require.Len(t, call.racks, 2)
	ready := make(chan bool, 1)
	go func() { ready <- f.waitInitialReads(t.Context()) }()
	f.remove(removed)
	select {
	case <-ready:
		t.Fatal("initial load completed before the remaining rack replied")
	case <-time.After(10 * time.Millisecond):
	}
	results := make([]state.BatchEntry, 0, len(call.racks))
	for _, req := range call.racks {
		results = append(results, state.BatchEntry{Status: state.StatusNotReady, Rack: state.RackKey{Name: req.Name, UID: req.UID}})
	}
	call.reply <- batchReply{results: results}
	select {
	case ok := <-ready:
		require.True(t, ok)
	case <-time.After(time.Second):
		t.Fatal("unavailable rack blocked initial Pod list")
	}
	retry := nextBatch(t, calls)
	require.Len(t, retry.racks, 1)
	require.Equal(t, unavailable.UID, retry.racks[0].UID)
}

func TestFetchDiscardsSupersededOwnershipAndRevision(t *testing.T) {
	f, calls := testFetcher(t, BatchConfig{1, time.Second, 2})
	rack := watchedRack("rack", 7)
	rack.Spec.Nodes[0].NodeRef.AssignmentGeneration = 3
	f.observe(rack)
	old := nextBatch(t, calls)
	f.remove(cache.DeletedFinalStateUnknown{Key: rack.Name, Obj: rack})
	f.observe(rack)
	current := nextBatch(t, calls)
	current.reply <- batchReply{results: []state.BatchEntry{rackResult(current.racks[0], 3)}}
	require.Eventually(t, func() bool { n, ok := f.node("worker-uid"); return ok && n.NodeRef.AssignmentGeneration == 3 }, time.Second, time.Millisecond)
	old.reply <- batchReply{results: []state.BatchEntry{rackResult(old.racks[0], 99)}}
	other := watchedRack("replacement", 1)
	other.Spec.Nodes[0].NodeRef.AssignmentGeneration = 4
	f.observe(other)
	moved := nextBatch(t, calls)
	moved.reply <- batchReply{results: []state.BatchEntry{rackResult(moved.racks[0], 4)}}
	require.Eventually(t, func() bool {
		n, ok := f.node("worker-uid")
		return ok && n.NodeRef.AssignmentGeneration == 4 && n.rack.Rack.PublishedGeneration == 1
	}, time.Second, time.Millisecond)
	rack = watchedRack("rack", 8)
	rack.Spec.Nodes[0].NodeRef.AssignmentGeneration = 3
	f.observe(rack)
	delayed := nextBatch(t, calls)
	delayed.reply <- batchReply{results: []state.BatchEntry{rackResult(delayed.racks[0], 3)}}
	// Reusing a rack name invalidates the previous UID and any delayed delete.
	recreated := rack.DeepCopy()
	recreated.UID = "new-uid"
	f.observe(recreated)
	f.remove(rack)
	c := nextBatch(t, calls)
	require.Equal(t, recreated.UID, c.racks[0].UID)
	n, ok := f.node("worker-uid")
	require.True(t, ok)
	require.EqualValues(t, 4, n.NodeRef.AssignmentGeneration)
}

func TestLateReplyAfterRackBindingChanges(t *testing.T) {
	t.Parallel()
	f, calls := testFetcher(t, BatchConfig{1, time.Millisecond, 1})
	rack := watchedRack("rack", 1)
	f.observe(rack)
	call := nextBatch(t, calls)
	call.reply <- batchReply{results: []state.BatchEntry{rackResult(call.racks[0], 1)}}
	require.Eventually(t, func() bool { _, ok := f.node("worker-uid"); return ok }, time.Second, time.Millisecond)
	f.observe(watchedRack("rack", 2))
	delayed := nextBatch(t, calls)
	// The rack watch reports a replacement while the old batch is in flight.
	replacement := watchedRack("rack", 2)
	replacement.Spec.Nodes[0].NodeRef.UID = "replacement"
	f.observe(replacement)
	_, cached := f.node("worker-uid")
	require.False(t, cached)
	delayed.reply <- batchReply{results: []state.BatchEntry{rackResult(delayed.racks[0], 1)}}
	require.Eventually(t, func() bool {
		f.mu.RLock()
		defer f.mu.RUnlock()
		_, cached := f.nodes["worker-uid"]
		return f.owned[rack.Name].applied == 2 && !cached
	}, time.Second, time.Millisecond)
	replacement.Status.Published.Generation = 3
	f.observe(replacement)
	retry := nextBatch(t, calls)
	result := rackResult(retry.racks[0], 1)
	result.State.Nodes[0].NodeRef.UID = "replacement"
	retry.reply <- batchReply{results: []state.BatchEntry{result}}
	require.Eventually(t, func() bool { _, ok := f.node("replacement"); return ok }, time.Second, time.Millisecond)
}

func TestReplyAheadOfRackWatch(t *testing.T) {
	t.Parallel()
	f, calls := testFetcher(t, BatchConfig{1, time.Millisecond, 1})
	f.observe(watchedRack("rack", 1))
	call := nextBatch(t, calls)
	newer := rackResult(call.racks[0], 2)
	newer.State.Rack.PublishedGeneration = 2
	call.reply <- batchReply{results: []state.BatchEntry{newer}}

	// A retry must still be pending when the watch catches up.
	retry := nextBatch(t, calls)
	rack := watchedRack("rack", 2)
	rack.Spec.Nodes[0].NodeRef.AssignmentGeneration = 2
	f.observe(rack)
	retry.reply <- batchReply{results: []state.BatchEntry{newer}}
	require.Eventually(t, func() bool {
		node, ok := f.node("worker-uid")
		return ok && node.NodeRef.AssignmentGeneration == 2
	}, time.Second, time.Millisecond)
}

func TestLateRackReplyAfterNodeReplacement(t *testing.T) {
	t.Parallel()
	f, calls := testFetcher(t, BatchConfig{1, time.Millisecond, 1})
	rack := watchedRack("rack", 1)
	f.observe(rack)
	call := nextBatch(t, calls)
	call.reply <- batchReply{results: []state.BatchEntry{rackResult(call.racks[0], 1)}}
	require.Eventually(t, func() bool { _, ok := f.node("worker-uid"); return ok }, time.Second, time.Millisecond)
	f.observe(watchedRack("rack", 2))
	delayed := nextBatch(t, calls)
	// A targeted GET can discover the missing UID before the control plane
	// removes it. A previous batch cannot reintroduce that UID.
	f.nodeGone(labelTarget{rack: state.RackKey{Name: rack.Name, UID: rack.UID}, uid: "worker-uid"})
	delayed.reply <- batchReply{results: []state.BatchEntry{rackResult(delayed.racks[0], 1)}}
	require.Eventually(t, func() bool {
		f.mu.RLock()
		defer f.mu.RUnlock()
		_, cached := f.nodes["worker-uid"]
		return f.owned[rack.Name].applied == 2 && !cached
	}, time.Second, time.Millisecond)
	replacement := watchedRack("rack", 3)
	replacement.Spec.Nodes[0].NodeRef.UID = "replacement"
	f.observe(replacement)
	retry := nextBatch(t, calls)
	result := rackResult(retry.racks[0], 1)
	result.State.Nodes[0].NodeRef.UID = "replacement"
	retry.reply <- batchReply{results: []state.BatchEntry{result}}
	require.Eventually(t, func() bool { _, ok := f.node("replacement"); return ok }, time.Second, time.Millisecond)
}

func TestRejectedBatchWaitsForNewInput(t *testing.T) {
	t.Parallel()
	f, calls := testFetcher(t, BatchConfig{2, 50 * time.Millisecond, 1})
	f.observe(watchedRack("a", 1))
	f.observe(watchedRack("b", 1))
	both := nextBatch(t, calls)
	require.Len(t, both.racks, 2)
	// Only A changes while the HTTP request is in flight.
	f.observe(watchedRack("a", 2))
	both.reply <- batchReply{code: 422, apiErr: apierror.New(apierror.TooManyRacks, "at most one rack")}
	again := nextBatch(t, calls)
	require.Len(t, again.racks, 1)
	require.Equal(t, "a", again.racks[0].Name)
	require.EqualValues(t, 2, again.racks[0].MinPublishedGeneration)
	again.reply <- batchReply{results: []state.BatchEntry{rackResult(again.racks[0], 1)}}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	require.True(t, f.waitInitialReads(ctx))
	f.observe(watchedRack("b", 1))
	f.observe(watchedRack("b", 2))
	advanced := nextBatch(t, calls)
	require.Len(t, advanced.racks, 1)
	require.Equal(t, "b", advanced.racks[0].Name)
	require.EqualValues(t, 2, advanced.racks[0].MinPublishedGeneration)
	advanced.reply <- batchReply{results: []state.BatchEntry{rackResult(advanced.racks[0], 2)}}
}

func TestRackWatchQueuesEachReleaseOnce(t *testing.T) {
	t.Parallel()
	var notified []labelTarget
	views := newRackViews(newShardPods(), func(target labelTarget) { notified = append(notified, target) })
	t.Cleanup(views.pods.backfills.ShutDown)
	t.Cleanup(views.pods.allocations.ShutDown)
	f := &rackFetcher{rackViews: views, queue: workqueue.NewTypedDelayingQueue[*trackedRack]()}
	t.Cleanup(f.queue.ShutDown)
	rack := watchedRack("rack", 1)
	rack.Status.Published.ReleasingNodes = map[types.UID]int64{"worker-uid": 2}
	want := labelTarget{rack: state.RackKey{Name: rack.Name, UID: rack.UID}, uid: "worker-uid"}
	f.observe(rack)
	require.Equal(t, []labelTarget{want}, notified)

	// A policy change must not restart cleanup while the batch API is unavailable.
	next := rack.DeepCopy()
	next.Status.Published.Generation++
	notified = nil
	f.observe(next)
	require.Empty(t, notified)

	// The same Node can be released again after a new assignment.
	rebound := next.DeepCopy()
	rebound.Spec.Nodes[0].NodeRef.AssignmentGeneration = 3
	rebound.Status.Published.Generation++
	rebound.Status.Published.ReleasingNodes["worker-uid"] = 4
	f.observe(rebound)
	require.Equal(t, []labelTarget{want}, notified)
}

func TestRackUpdateQueuesOnlyAffectedNodes(t *testing.T) {
	t.Parallel()
	var notified []string
	views := newRackViews(newShardPods(), func(target labelTarget) { notified = append(notified, string(target.uid)) })
	t.Cleanup(views.pods.backfills.ShutDown)
	t.Cleanup(views.pods.allocations.ShutDown)
	item := &trackedRack{ref: state.RackKey{Name: "rack", UID: "rack-uid"}, bindings: map[types.UID]rackBinding{"a-uid": {name: "a", generation: 1}, "b-uid": {name: "b", generation: 1, index: 1}}}
	publish := func(generation int64, slots []state.Slot, software *api.SGPUSoftware, want ...string) {
		t.Helper()
		notified = nil
		views.apply(item, &state.RackState{Rack: state.Rack{Name: item.ref.Name, UID: item.ref.UID, PublishedGeneration: generation}, Nodes: slots, Software: software})
		require.ElementsMatch(t, want, notified)
		require.Equal(t, generation, item.applied)
	}
	a := state.Slot{NodeRef: &api.SGPUNodeReference{Name: "a", UID: "a-uid", AssignmentGeneration: 1}, GPUs: make([]state.GPU, 1)}
	b := state.Slot{Index: 1, NodeRef: &api.SGPUNodeReference{Name: "b", UID: "b-uid", AssignmentGeneration: 1}, GPUs: make([]state.GPU, 1)}
	publish(1, []state.Slot{a, b}, nil, "a-uid", "b-uid")
	a.GPUs = []state.GPU{{Runtime: api.RuntimeState{DeviceState: api.DeviceStateDegraded}}}
	publish(2, []state.Slot{a, b}, nil)
	a.GPUs = make([]state.GPU, 2)
	publish(3, []state.Slot{a, b}, nil, "a-uid")
	software := &api.SGPUSoftware{DriverVersion: "580.65.06"}
	publish(4, []state.Slot{a, b}, software, "a-uid", "b-uid")
	b.Releasing = true
	b.NodeRef = b.NodeRef.DeepCopy()
	b.NodeRef.AssignmentGeneration++
	// The rack watch already queued the release before the batch arrived.
	publish(5, []state.Slot{a, b}, software)
	publish(6, []state.Slot{a}, software)
}
