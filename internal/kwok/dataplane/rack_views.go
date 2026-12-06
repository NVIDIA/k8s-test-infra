// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package dataplane

import (
	"context"
	"sync"

	"go.uber.org/zap"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/cache"

	api "github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	state "github.com/NVIDIA/k8s-test-infra/internal/sgpu/rackstate"
)

// Each period of ownership has a distinct queue key, even if the same rack
// leaves this shard and returns while its old HTTP request is in flight.
type trackedRack struct {
	ref             state.RackKey
	wanted, applied int64
	rejectedThrough int64
	members         map[types.UID]string
	firstRead       chan struct{}
	waitingForNode  bool
	lastState       *state.RackState
}

type nodeVersion struct{ revision, generation int64 }

func (v nodeVersion) precedes(other nodeVersion) bool {
	return v.revision < other.revision || v.revision == other.revision && v.generation < other.generation
}

// nodeState pairs one bound slot with the immutable rack response that supplied it.
type nodeState struct {
	rack              *state.RackState
	waitForGeneration int64
	state.Slot
}

func rackKey(r *state.RackState) state.RackKey {
	return state.RackKey{Name: r.Rack.Name, UID: r.Rack.UID}
}

type rackViews struct {
	mu        sync.RWMutex
	owned     map[string]*trackedRack
	nodes     map[types.UID]nodeState
	floors    map[types.UID]nodeVersion
	liveNodes cache.Store
	notify    func(string)
	pods      *shardPods
}

func newRackViews(pods *shardPods, liveNodes cache.Store, notify func(string)) *rackViews {
	return &rackViews{owned: make(map[string]*trackedRack), nodes: make(map[types.UID]nodeState), floors: make(map[types.UID]nodeVersion), pods: pods, liveNodes: liveNodes, notify: notify}
}

func (f *rackFetcher) observe(obj any) {
	rack := obj.(*api.SGPURack)
	if rack.Spec.NodeType != api.NodeTypeKWOK {
		f.remove(rack)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	item := f.owned[rack.Name]
	if item == nil || item.ref.UID != rack.UID {
		if item != nil {
			f.drop(item)
		}
		item = &trackedRack{ref: state.RackKey{Name: rack.Name, UID: rack.UID}, firstRead: make(chan struct{})}
		f.owned[rack.Name] = item
	}
	if d := rack.Status.Published; d != nil && d.Generation > item.wanted {
		// A pending item already has a queued request, an in-flight request,
		// or a retry timer. Only the transition from current to pending needs Add.
		wasCurrent := !item.pending()
		item.wanted = d.Generation
		if wasCurrent && item.wanted > item.applied {
			f.queue.Add(item)
		}
	}
}

func (f *rackFetcher) remove(obj any) {
	if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = tombstone.Obj
	}
	rack, ok := obj.(*api.SGPURack)
	if !ok {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if item := f.owned[rack.Name]; item != nil && item.ref.UID == rack.UID {
		f.drop(item)
	}
}

func (v *rackViews) drop(item *trackedRack) {
	item.finishFirstRead()
	v.clearNodes(item)
	v.pods.setRack(item.ref.Name, nil)
	delete(v.owned, item.ref.Name)
}

func (v *rackViews) clearNodes(item *trackedRack) {
	for uid, name := range item.members {
		if n, ok := v.nodes[uid]; ok && rackKey(n.rack) == item.ref {
			delete(v.nodes, uid)
			v.notify(name)
		}
	}
}

func (item *trackedRack) pending() bool {
	return max(item.wanted, item.applied) > item.rejectedThrough && (item.wanted > item.applied || item.waitingForNode)
}

// A rejection applies only to the requested generation and ownership period.
func (f *rackFetcher) reject(item *trackedRack, requested int64) {
	defer f.queue.Done(item)
	f.retries.Forget(item)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.owned[item.ref.Name] != item {
		return
	}
	item.rejectedThrough = requested
	item.finishFirstRead()
	// A newer publication may already have arrived during the rejected read.
	if item.pending() {
		f.queue.Add(item)
	}
}

func (v *rackViews) request(item *trackedRack) (state.RackRequest, bool) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return state.RackRequest{Name: item.ref.Name, UID: item.ref.UID, MinPublishedGeneration: max(item.wanted, item.applied)}, v.owned[item.ref.Name] == item && item.pending()
}

// waitInitialReads takes a finite snapshot after the rack handler has synced.
// Later arrivals use the normal per-Node backfill. An explicit unavailable
// result defers that rack without blocking Pod tracking for healthy racks.
func (v *rackViews) waitInitialReads(ctx context.Context) bool {
	v.mu.RLock()
	var pending []<-chan struct{}
	for _, item := range v.owned {
		if item.wanted > 0 && item.firstRead != nil {
			pending = append(pending, item.firstRead)
		}
	}
	v.mu.RUnlock()
	for _, ch := range pending {
		select {
		case <-ch:
		case <-ctx.Done():
			return false
		}
	}
	return ctx.Err() == nil
}

// Called under the view lock on the first usable state, an explicit per-rack
// unavailable result, or the end of this ownership period.
func (item *trackedRack) finishFirstRead() {
	if item.firstRead != nil {
		close(item.firstRead)
		item.firstRead = nil
	}
}

// accept holds the ownership check and publication under the same lock. A
// failed read keeps the last usable state until the watch removes ownership.
func (v *rackViews) accept(item *trackedRack, requested int64, result state.BatchEntry) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.owned[item.ref.Name] != item {
		return true
	}
	if result.Status == state.StatusNotReady || result.Status == state.StatusNotFound {
		item.finishFirstRead()
		return false
	}
	r := result.State
	if r == nil || rackKey(r) != item.ref || r.Rack.PublishedGeneration < requested {
		return false
	}
	if v.regresses(r) {
		return false
	}
	return v.apply(item, r)
}

// apply replaces the cached slots while the caller holds the view lock.
func (v *rackViews) apply(item *trackedRack, r *state.RackState) bool {
	complete := true
	previous := item.lastState
	hardwareChanged := previous == nil || !apiequality.Semantic.DeepEqual(previous.Node.GPUs, r.Node.GPUs) ||
		!apiequality.Semantic.DeepEqual(previous.Software, r.Software)
	members := make(map[types.UID]string, len(r.Nodes))
	var moved []nodeState
	names := sets.New[string]()
	for _, slot := range r.Nodes {
		if slot.NodeRef == nil {
			continue
		}
		// A late rack reply must not restore a deleted UID. A newly created
		// Node can reach the rack watch first; retry until both watches agree.
		obj, exists, err := v.liveNodes.GetByKey(slot.NodeRef.Name)
		if err != nil {
			zap.L().Error("Read Node identity from cache", zap.String("node", slot.NodeRef.Name), zap.Error(err))
			complete = false
			continue
		}
		if !exists || obj.(*metav1.PartialObjectMetadata).UID != slot.NodeRef.UID {
			complete = false
			continue
		}
		ver := nodeVersion{slot.NodeRef.AssignmentGeneration, r.Rack.PublishedGeneration}
		if ver.precedes(v.floors[slot.NodeRef.UID]) {
			continue
		}
		if old, ok := v.nodes[slot.NodeRef.UID]; ok && rackKey(old.rack) != item.ref {
			moved = append(moved, old)
		}
		uid := slot.NodeRef.UID
		v.updateDiscoverySlot(nodeState{rack: r, Slot: slot}, hardwareChanged)
		delete(item.members, uid)
		v.floors[uid] = ver
		members[uid] = slot.NodeRef.Name
		names.Insert(slot.NodeRef.Name)
	}
	v.clearNodes(item) // Only members absent from the accepted publication remain.
	item.lastState = r
	item.members = members
	item.applied = r.Rack.PublishedGeneration
	item.waitingForNode = !complete
	v.pods.setRack(item.ref.Name, names)
	// Add the new owner first so a move keeps the Node's cached Pods.
	for _, old := range moved {
		v.detachNode(old)
	}
	item.finishFirstRead()
	zap.L().Debug("Applied KWOK rack state", zap.String("rack", item.ref.Name), zap.Int64("generation", r.Rack.PublishedGeneration))
	return complete
}

func (v *rackViews) updateDiscoverySlot(next nodeState, hardwareChanged bool) {
	uid := next.NodeRef.UID
	old, found := v.nodes[uid]
	sameSlot := found && sameDiscoverySlot(old, next)
	if sameSlot && old.waitForGeneration > next.rack.Rack.PublishedGeneration {
		next.waitForGeneration = old.waitForGeneration
	}
	if hardwareChanged || !sameSlot || (old.waitForGeneration != 0 && next.waitForGeneration == 0) {
		v.notify(next.NodeRef.Name)
	}
	v.nodes[uid] = next
}

func sameDiscoverySlot(a, b nodeState) bool {
	return rackKey(a.rack) == rackKey(b.rack) &&
		a.rack.Rack.Identity.RackGroup == b.rack.Rack.Identity.RackGroup &&
		a.rack.Rack.Identity.RackIndex == b.rack.Rack.Identity.RackIndex &&
		*a.NodeRef == *b.NodeRef && a.Index == b.Index && a.Releasing == b.Releasing && len(a.GPUs) == len(b.GPUs)
}

// Preserve a newer accepted slot if the server offers an older revision for this rack.
func (v *rackViews) regresses(r *state.RackState) bool {
	for _, slot := range r.Nodes {
		if slot.NodeRef == nil {
			continue
		}
		old, ok := v.nodes[slot.NodeRef.UID]
		version := nodeVersion{slot.NodeRef.AssignmentGeneration, r.Rack.PublishedGeneration}
		if ok && rackKey(old.rack) == rackKey(r) && version.precedes(v.floors[slot.NodeRef.UID]) {
			return true
		}
	}
	return false
}

func (v *rackViews) node(uid types.UID) (nodeState, bool) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	n, ok := v.nodes[uid]
	return n, ok
}

// A live Node can move across racks while an older request is in flight.
// Keep its ordering floor across moves, and retire it with the Kubernetes UID.
func (v *rackViews) removeNode(obj any) {
	if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = tombstone.Obj
	}
	node, ok := obj.(*metav1.PartialObjectMetadata)
	if !ok {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	delete(v.floors, node.UID)
	if old, ok := v.nodes[node.UID]; ok {
		v.detachNode(old)
		delete(v.nodes, node.UID)
	}
}

// detachNode drops the old rack's Pod interest even when its next read is delayed.
func (v *rackViews) detachNode(old nodeState) {
	item := v.owned[old.rack.Rack.Name]
	delete(item.members, old.NodeRef.UID)
	v.pods.removeRackNode(item.ref.Name, old.NodeRef.Name)
}

func (v *rackViews) forgetNode(uid types.UID) {
	v.mu.Lock()
	defer v.mu.Unlock()
	delete(v.floors, uid)
	delete(v.nodes, uid)
}
