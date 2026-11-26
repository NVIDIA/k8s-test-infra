// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package dataplane

import (
	"context"
	"slices"
	"sync"

	"go.uber.org/zap"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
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
	specGeneration  int64
	rejectedThrough int64
	members         map[types.UID]string
	firstRead       chan struct{}
	bindings        map[types.UID]rackBinding
	lastState       *state.RackState
}

// A batch slot must still match the binding in the most recent rack event.
type rackBinding struct {
	index      int32
	name       string
	generation int64
}

type nodeVersion struct{ revision, generation int64 }

func (v nodeVersion) precedes(other nodeVersion) bool {
	return v.revision < other.revision || v.revision == other.revision && v.generation < other.generation
}

// nodeState pairs one bound slot with the immutable rack response that supplied it.
type nodeState struct {
	domain    string
	confirmed bool
	rack      *state.RackState
	state.Slot
}

func rackKey(r *state.RackState) state.RackKey {
	return state.RackKey{Name: r.Rack.Name, UID: r.Rack.UID}
}

type rackViews struct {
	byName     map[string]types.UID
	mu         sync.RWMutex
	owned      map[string]*trackedRack
	nodes      map[types.UID]nodeState
	floors     map[types.UID]nodeVersion
	references map[types.UID]int
	gone       sets.Set[types.UID]

	notify func(labelTarget)
	pods   *shardPods
}

func newRackViews(pods *shardPods, notify func(labelTarget)) *rackViews {
	return &rackViews{
		byName:     make(map[string]types.UID),
		owned:      make(map[string]*trackedRack),
		nodes:      make(map[types.UID]nodeState),
		floors:     make(map[types.UID]nodeVersion),
		references: make(map[types.UID]int),
		gone:       sets.New[types.UID](),
		pods:       pods,
		notify:     notify,
	}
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
	f.observeBindings(item, rack.Spec.Nodes)
	item.specGeneration = rack.Generation

	// A retiring rack may no longer have compilable hardware state.
	f.pods.allocations.Add(rack.Name)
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

// A rack may change its bindings while an older state request is in flight.
func (v *rackViews) observeBindings(item *trackedRack, slots []api.SGPURackNode) {
	bindings := make(map[types.UID]rackBinding, len(slots))
	for _, slot := range slots {
		ref := slot.NodeRef
		if ref == nil {
			continue
		}
		_, exists := item.bindings[ref.UID]
		bindings[ref.UID] = rackBinding{index: slot.Index, name: ref.Name, generation: ref.AssignmentGeneration}
		if !exists {
			v.references[ref.UID]++
		}
	}
	for uid, previous := range item.bindings {
		next, retained := bindings[uid]
		if !retained || next != previous {
			v.retireBinding(item, uid, retained)
		}
	}
	item.bindings = bindings
}

func (v *rackViews) retireBinding(item *trackedRack, uid types.UID, retained bool) {
	if n, ok := v.nodes[uid]; ok && rackKey(n.rack) == item.ref {
		v.detachNode(n)
		v.removeNode(uid)
	}
	if retained {
		return
	}
	v.references[uid]--
	if v.references[uid] == 0 {
		v.gone.Delete(uid)
		delete(v.references, uid)
		delete(v.floors, uid)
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
	v.observeBindings(item, nil)
	v.clearNodes(item)
	v.pods.setRack(item.ref.Name, nil)
	delete(v.owned, item.ref.Name)
}

func (v *rackViews) clearNodes(item *trackedRack) {
	for uid := range item.members {
		if n, ok := v.nodes[uid]; ok && rackKey(n.rack) == item.ref {
			v.removeNode(uid)
		}
	}
}

func (item *trackedRack) pending() bool {
	return item.wanted > item.rejectedThrough && item.wanted > item.applied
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
	return state.RackRequest{Name: item.ref.Name, UID: item.ref.UID, MinPublishedGeneration: item.wanted}, v.owned[item.ref.Name] == item && item.pending()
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
	// A newer response can include bindings the rack watch has not seen yet.
	// Do not mark that generation applied until we can check its slots.
	r := result.State
	if r == nil || rackKey(r) != item.ref || r.Rack.PublishedGeneration < requested || r.Rack.PublishedGeneration > item.wanted {
		return false
	}
	if v.regresses(r) {
		return false
	}
	v.apply(item, r)
	return true
}

// apply replaces the cached slots while the caller holds the view lock.
func (v *rackViews) apply(item *trackedRack, r *state.RackState) {
	hardwareChanged := discoveryHardwareChanged(item.lastState, r)
	members := make(map[types.UID]string, len(r.Nodes))
	var moved []nodeState
	names := sets.New[string]()
	for _, slot := range r.Nodes {
		if slot.NodeRef == nil {
			continue
		}
		if v.gone.Has(slot.NodeRef.UID) || !item.acceptsSlot(slot) {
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
	v.pods.setRack(item.ref.Name, names)
	// Add the new owner first so a move keeps the Node's cached Pods.
	for _, old := range moved {
		v.detachNode(old)
	}
	item.finishFirstRead()
	zap.L().Debug("Applied KWOK rack state", zap.String("rack", item.ref.Name), zap.Int64("generation", r.Rack.PublishedGeneration))
}

func (item *trackedRack) acceptsSlot(slot state.Slot) bool {
	ref := slot.NodeRef
	binding, ok := item.bindings[ref.UID]
	if !ok || binding.index != slot.Index || binding.name != ref.Name {
		return false
	}
	generation := binding.generation
	if slot.Releasing {
		generation++
	}
	return ref.AssignmentGeneration == generation
}

func discoveryHardwareChanged(previous, current *state.RackState) bool {
	return previous == nil || !apiequality.Semantic.DeepEqual(previous.Node.GPUs, current.Node.GPUs) ||
		!apiequality.Semantic.DeepEqual(previous.Software, current.Software) ||
		!apiequality.Semantic.DeepEqual(previous.Node.Topology, current.Node.Topology) || previous.Rack.Identity != current.Rack.Identity
}

func (v *rackViews) updateDiscoverySlot(next nodeState, hardwareChanged bool) {
	uid := next.NodeRef.UID
	old, found := v.nodes[uid]
	sameSlot := found && sameDiscoverySlot(old, next)
	if !next.Releasing && (hardwareChanged || !sameSlot) {
		v.notify(labelTarget{rack: rackKey(next.rack), index: next.Index, uid: uid})
	}

	next.confirmed = old.confirmed && sameSlot
	next.domain = old.domain
	v.byName[next.NodeRef.Name] = uid
	v.nodes[uid] = next
}

func sameDiscoverySlot(a, b nodeState) bool {
	return rackKey(a.rack) == rackKey(b.rack) &&
		a.rack.Rack.Identity.RackGroup == b.rack.Rack.Identity.RackGroup &&
		a.rack.Rack.Identity.RackIndex == b.rack.Rack.Identity.RackIndex &&
		*a.NodeRef == *b.NodeRef && a.Index == b.Index && a.Releasing == b.Releasing && sameSliceDevices(a.GPUs, b.GPUs)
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

// A missing or replaced UID can never become live again. Fence late rack
// replies until the control plane removes this binding from the rack.
func (v *rackViews) nodeGone(target labelTarget) {
	v.mu.Lock()
	defer v.mu.Unlock()
	item := v.owned[target.rack.Name]
	if item == nil || item.ref != target.rack {
		return
	}
	binding, ok := item.bindings[target.uid]
	if !ok || binding.index != target.index {
		return
	}
	v.gone.Insert(target.uid)
	if n, ok := v.nodes[target.uid]; ok {
		v.detachNode(n)
		v.removeNode(target.uid)
	}
	delete(v.floors, target.uid)
}

// detachNode drops the old rack's Pod interest even when its next read is delayed.
func (v *rackViews) detachNode(old nodeState) {
	item := v.owned[old.rack.Rack.Name]
	delete(item.members, old.NodeRef.UID)
	v.pods.removeRackNode(item.ref.Name, old.NodeRef.Name)
}

func (v *rackViews) removeNode(uid types.UID) {
	name := v.nodes[uid].NodeRef.Name
	if v.byName[name] == uid {
		delete(v.byName, name)
	}
	delete(v.nodes, uid)
}

func (v *rackViews) namedTarget(name string) (labelTarget, bool) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	uid := v.byName[name]
	n, ok := v.nodes[uid]
	if !ok {
		return labelTarget{}, false
	}
	return labelTarget{rack: rackKey(n.rack), index: n.Index, uid: uid}, true
}

// Runtime policy changes do not alter DRA device identity or topology.
func sameSliceDevices(a, b []state.GPU) bool {
	return slices.EqualFunc(a, b, func(x, y state.GPU) bool { return x.SGPURackGPU == y.SGPURackGPU })
}
