// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package controller

import (
	"cmp"
	"fmt"
	"slices"
	"sync"

	"go.uber.org/zap"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"

	mokkav1alpha1 "github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/allocate"
	sgpuassignment "github.com/NVIDIA/k8s-test-infra/internal/sgpu/assignment"
	sgpuinventory "github.com/NVIDIA/k8s-test-infra/internal/sgpu/inventory"
	sgpumetadata "github.com/NVIDIA/k8s-test-infra/internal/sgpu/metadata"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/nodecatalog"
	sgpuprojection "github.com/NVIDIA/k8s-test-infra/internal/sgpu/projection"
	sgpurelease "github.com/NVIDIA/k8s-test-infra/internal/sgpu/release"
)

// rackConflictWaiters indexes only name collisions observed by reconciliation.
// Initial Inventory events rebuild this derived state without expanding every
// desired rack coordinate in memory.
type rackConflictWaiters struct {
	mu          sync.RWMutex
	byRack      map[string]map[allocate.RackGroupKey]struct{}
	byGroup     map[allocate.RackGroupKey]map[string]struct{}
	byInventory map[string]map[allocate.RackGroupKey]struct{}
}

func newRackConflictWaiters() *rackConflictWaiters {
	return &rackConflictWaiters{
		byRack:      make(map[string]map[allocate.RackGroupKey]struct{}),
		byGroup:     make(map[allocate.RackGroupKey]map[string]struct{}),
		byInventory: make(map[string]map[allocate.RackGroupKey]struct{}),
	}
}

func (r *rackConflictWaiters) replaceInventory(
	inventory *mokkav1alpha1.SGPUInventory,
	conflicts []sgpuinventory.OwnershipConflict,
) {
	if inventory == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.removeInventoryLocked(inventory.Name, "", true)
	for _, conflict := range conflicts {
		if conflict.RackName == "" || conflict.RackGroup == "" {
			continue
		}
		r.addLocked(conflict.RackName, groupKey(inventory, conflict.RackGroup))
	}
}

func (r *rackConflictWaiters) replaceGroup(
	key allocate.RackGroupKey,
	conflicts []sgpuinventory.OwnershipConflict,
) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.removeGroupLocked(key)
	for _, conflict := range conflicts {
		if conflict.RackName != "" && conflict.RackGroup == key.RackGroup {
			r.addLocked(conflict.RackName, key)
		}
	}
}

func (r *rackConflictWaiters) retainInventory(inventory *mokkav1alpha1.SGPUInventory) {
	if inventory == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for key := range r.byInventory[inventory.Name] {
		if key.InventoryUID != inventory.UID {
			r.removeGroupLocked(key)
		}
	}
}

func (r *rackConflictWaiters) removeInventory(inventory *mokkav1alpha1.SGPUInventory) {
	if inventory == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.removeInventoryLocked(inventory.Name, inventory.UID, false)
}

func (r *rackConflictWaiters) removeInventoryLocked(name string, uid types.UID, allUIDs bool) {
	for key := range r.byInventory[name] {
		if allUIDs || key.InventoryUID == uid {
			r.removeGroupLocked(key)
		}
	}
}

func (r *rackConflictWaiters) removeGroupLocked(key allocate.RackGroupKey) {
	for name := range r.byGroup[key] {
		waiters := r.byRack[name]
		delete(waiters, key)
		if len(waiters) == 0 {
			delete(r.byRack, name)
		}
	}
	delete(r.byGroup, key)
	groups := r.byInventory[key.InventoryName]
	delete(groups, key)
	if len(groups) == 0 {
		delete(r.byInventory, key.InventoryName)
	}
}

func (r *rackConflictWaiters) addLocked(name string, key allocate.RackGroupKey) {
	waiters := r.byRack[name]
	if waiters == nil {
		waiters = make(map[allocate.RackGroupKey]struct{})
		r.byRack[name] = waiters
	}
	waiters[key] = struct{}{}
	names := r.byGroup[key]
	if names == nil {
		names = make(map[string]struct{})
		r.byGroup[key] = names
	}
	names[name] = struct{}{}
	groups := r.byInventory[key.InventoryName]
	if groups == nil {
		groups = make(map[allocate.RackGroupKey]struct{})
		r.byInventory[key.InventoryName] = groups
	}
	groups[key] = struct{}{}
}

func (r *rackConflictWaiters) waiters(name string) []allocate.RackGroupKey {
	r.mu.RLock()
	defer r.mu.RUnlock()
	waiters := make([]allocate.RackGroupKey, 0, len(r.byRack[name]))
	for key := range r.byRack[name] {
		waiters = append(waiters, key)
	}
	slices.SortFunc(waiters, allocate.RackGroupKey.Compare)
	return waiters
}

func (r *rackConflictWaiters) size() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	waiters := 0
	for _, groups := range r.byRack {
		waiters += len(groups)
	}
	return waiters
}

type placementRegistry struct {
	mu          sync.RWMutex
	byInventory map[string]placementInventory
	active      map[allocate.RackGroupKey]labels.Selector
}

type placementInventory struct {
	inventory *mokkav1alpha1.SGPUInventory
	groups    map[allocate.RackGroupKey]labels.Selector
}

type placementInventoryKey struct {
	name string
	uid  types.UID
}

func newPlacementRegistry() *placementRegistry {
	return &placementRegistry{
		byInventory: make(map[string]placementInventory),
		active:      make(map[allocate.RackGroupKey]labels.Selector),
	}
}

func (r *placementRegistry) replace(inventory *mokkav1alpha1.SGPUInventory) {
	if inventory == nil {
		return
	}
	groups := make(map[allocate.RackGroupKey]labels.Selector, len(inventory.Spec.RackGroups))
	for _, group := range inventory.Spec.RackGroups {
		key := groupKey(inventory, group.ID)
		selector, err := allocate.CompilePlacementSelector(group.NodeSelector(), group.Node.Type)
		if err != nil {
			selector = labels.Nothing()
		}
		groups[key] = selector
	}
	r.mu.Lock()
	r.byInventory[inventory.Name] = placementInventory{inventory: inventory, groups: groups}
	r.rebuildActiveLocked()
	r.mu.Unlock()
}

func (r *placementRegistry) remove(inventory *mokkav1alpha1.SGPUInventory) ([]placementInventoryKey, bool) {
	if inventory == nil {
		return nil, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	old, exists := r.byInventory[inventory.Name]
	if !exists || old.inventory.UID != inventory.UID {
		return nil, false
	}
	delete(r.byInventory, inventory.Name)
	r.rebuildActiveLocked()
	return r.inventoryKeysLocked(), true
}

func (r *placementRegistry) rebuildActiveLocked() {
	inventories := make([]*mokkav1alpha1.SGPUInventory, 0, len(r.byInventory))
	for _, registered := range r.byInventory {
		inventories = append(inventories, registered.inventory)
	}
	admitted := sgpuinventory.AdmittedRackGroupInventoryUIDs(inventories)
	active := make(map[allocate.RackGroupKey]labels.Selector, sgpuinventory.MaxRackGroups)
	for _, registered := range r.byInventory {
		if _, ok := admitted[registered.inventory.UID]; !ok {
			continue
		}
		for key, selector := range registered.groups {
			active[key] = selector
		}
	}
	r.active = active
}

func (r *placementRegistry) inventoryKeysLocked() []placementInventoryKey {
	inventories := make([]placementInventoryKey, 0, len(r.byInventory))
	for name, registered := range r.byInventory {
		inventories = append(inventories, placementInventoryKey{name: name, uid: registered.inventory.UID})
	}
	slices.SortFunc(inventories, func(a, b placementInventoryKey) int {
		if order := cmp.Compare(a.name, b.name); order != 0 {
			return order
		}
		return cmp.Compare(string(a.uid), string(b.uid))
	})
	return inventories
}

func (r *placementRegistry) matching(node *corev1.Node) []allocate.RackGroupKey {
	// Routing may over-approximate allocate.NodeEligible: skipping a terminating
	// Node's groups would leave their status and bindings stale.
	if node == nil || node.Labels[allocate.EligibleNodeLabel] != "true" {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	matches := make([]allocate.RackGroupKey, 0, 1)
	set := allocate.PlacementLabels(node)
	for key, selector := range r.active {
		if selector.Matches(set) {
			matches = append(matches, key)
		}
	}
	slices.SortFunc(matches, allocate.RackGroupKey.Compare)
	return matches
}

type eventRouter struct {
	inventories        cache.Indexer
	racks              cache.Indexer
	nodes              *nodecatalog.Catalog
	registry           *placementRegistry
	waiters            *rackConflictWaiters
	queues             *queues
	invalidate         func()
	invalidateCapacity func()
	capacityWakeup     func() string
	pendingCleanup     func(sgpurelease.Cleanup) (sgpurelease.Cleanup, bool)
	// observeRackStatus reports whether the leader wrote the rack's status.
	observeRackStatus func(*mokkav1alpha1.SGPURack) bool
	forgetRackStatus  func(string, types.UID)
}

func newEventRouter(
	inventories, racks cache.Indexer,
	nodes *nodecatalog.Catalog,
	registry *placementRegistry,
	queues *queues,
	invalidators ...func(),
) *eventRouter {
	var invalidate func()
	if len(invalidators) > 0 {
		invalidate = invalidators[0]
	}
	var invalidateCapacity func()
	if len(invalidators) > 1 {
		invalidateCapacity = invalidators[1]
	}
	return &eventRouter{
		inventories: inventories, racks: racks, nodes: nodes, registry: registry, waiters: newRackConflictWaiters(),
		queues: queues, invalidate: invalidate, invalidateCapacity: invalidateCapacity,
	}
}

func (r *eventRouter) invalidateAllocation() {
	if r.invalidate != nil {
		r.invalidate()
	}
}

func (r *eventRouter) invalidateTopology() {
	r.invalidateAllocation()
	if r.invalidateCapacity != nil {
		r.invalidateCapacity()
	}
}

func (r *eventRouter) invalidateRackCapacity() {
	var wakeup string
	if r.capacityWakeup != nil {
		wakeup = r.capacityWakeup()
	}
	r.invalidateTopology()
	if wakeup != "" {
		r.queues.inventories.Add(wakeup)
	}
}

func (r *eventRouter) inventoryAdd(object any) {
	inventory, ok := eventObject[*mokkav1alpha1.SGPUInventory](object)
	if !ok {
		return
	}
	zap.L().Debug("Received informer event", eventFields("SGPUInventory", "add", inventory)...)
	r.invalidateTopology()
	r.registry.replace(inventory)
	r.waiters.retainInventory(inventory)
	// The newcomer drives the lazy admission rebuild. The rebuilt snapshot
	// separately reports every incumbent displaced by timestamp/name/UID order,
	// while initial informer delivery remains linear before a snapshot exists.
	r.routeInventory(inventory)
	r.routeInventoryRacks(inventory)
}

func (r *eventRouter) inventoryUpdate(oldObject, newObject any) {
	oldInventory, oldOK := eventObject[*mokkav1alpha1.SGPUInventory](oldObject)
	newInventory, newOK := eventObject[*mokkav1alpha1.SGPUInventory](newObject)
	if !oldOK || !newOK {
		return
	}
	zap.L().Debug("Received informer event", eventFields("SGPUInventory", "update", newInventory)...)
	topologyChanged := !inventoryAllocationUnchanged(oldInventory, newInventory)
	if topologyChanged {
		r.invalidateTopology()
	}
	if inventoryUnchanged(oldInventory, newInventory) {
		return
	}
	if topologyChanged {
		r.waiters.removeInventory(oldInventory)
	}
	r.registry.replace(newInventory)
	r.waiters.retainInventory(newInventory)
	if topologyChanged {
		r.routeAllInventories()
	} else {
		r.routeInventory(newInventory)
	}
	r.routeInventoryRacks(newInventory)
}

func (r *eventRouter) inventoryDelete(object any) {
	inventory, ok := eventObject[*mokkav1alpha1.SGPUInventory](object)
	if !ok {
		return
	}
	zap.L().Debug("Received informer event", eventFields("SGPUInventory", "delete", inventory)...)
	r.invalidateTopology()
	survivors, removed := r.registry.remove(inventory)
	r.waiters.removeInventory(inventory)
	r.routeInventory(inventory)
	if !removed {
		return
	}
	for _, survivor := range survivors {
		r.routeInventoryKey(survivor)
	}
}

func (r *eventRouter) routeInventory(inventory *mokkav1alpha1.SGPUInventory) {
	r.routeInventoryKey(placementInventoryKey{name: inventory.Name, uid: inventory.UID})
	// Runtime policies are validated against the inventory and its profiles.
	r.routeRuntimePolicies(inventory.Name)
}

func (r *eventRouter) routeRuntimePolicies(inventoryName string) {
	r.queues.addStatus(statusKey{kind: statusRuntimePolicies, name: inventoryName})
}

// routeInventoryRacks queues the status of each of the inventory's racks.
// Policy conflicts are settled across the whole inventory, so a change to it,
// one of its profiles or one of its runtime policies can change the accepted
// policies of racks the change does not re-render. A rack whose inputs did not
// change costs one policy evaluation and no API call.
func (r *eventRouter) routeInventoryRacks(inventory *mokkav1alpha1.SGPUInventory) {
	objects, err := r.racks.ByIndex(sgpuinventory.RackByInventoryUIDIndex, string(inventory.UID))
	if err != nil {
		zap.L().Error("Look up racks for inventory", zap.Error(err), zap.String("inventory", inventory.Name))
		return
	}
	for _, object := range objects {
		if rack, ok := object.(*mokkav1alpha1.SGPURack); ok {
			r.queues.addStatus(statusKey{kind: statusRack, name: rack.Name, uid: rack.UID})
		}
	}
}

func (r *eventRouter) routeTargetRacks(inventoryName string) {
	object, exists, err := r.inventories.GetByKey(inventoryName)
	if err != nil {
		zap.L().Error("Look up the target inventory of a runtime policy",
			zap.Error(err),
			zap.String("inventory", inventoryName),
		)
		return
	}
	if inventory, ok := object.(*mokkav1alpha1.SGPUInventory); exists && ok {
		r.routeInventoryRacks(inventory)
	}
}

// routeProfileRacks queues the racks of every inventory with a rack group that
// uses the profile. The profile's shape bounds the GPUs a policy target selects
// in those rack groups, so racks with other profiles can change too.
func (r *eventRouter) routeProfileRacks(profileName string) {
	usesProfile := func(group mokkav1alpha1.RackGroup) bool { return group.ProfileRef.Name == profileName }
	for _, object := range r.inventories.List() {
		inventory, ok := object.(*mokkav1alpha1.SGPUInventory)
		if ok && slices.ContainsFunc(inventory.Spec.RackGroups, usesProfile) {
			r.routeInventoryRacks(inventory)
		}
	}
}

func (r *eventRouter) runtimePolicyAdd(object any) {
	policy, ok := eventObject[*mokkav1alpha1.SGPURuntimePolicy](object)
	if !ok {
		return
	}
	zap.L().Debug("Received informer event", eventFields("SGPURuntimePolicy", "add", policy)...)
	r.routeRuntimePolicies(policy.Spec.TargetRef.Name)
	r.routeTargetRacks(policy.Spec.TargetRef.Name)
}

func (r *eventRouter) runtimePolicyUpdate(oldObject, newObject any) {
	oldPolicy, oldOK := eventObject[*mokkav1alpha1.SGPURuntimePolicy](oldObject)
	newPolicy, newOK := eventObject[*mokkav1alpha1.SGPURuntimePolicy](newObject)
	if !oldOK || !newOK {
		return
	}
	zap.L().Debug("Received informer event", eventFields("SGPURuntimePolicy", "update", newPolicy)...)
	if runtimePolicyUnchanged(oldPolicy, newPolicy) {
		return
	}
	targets := []string{newPolicy.Spec.TargetRef.Name}
	if oldPolicy.Spec.TargetRef.Name != newPolicy.Spec.TargetRef.Name {
		targets = append(targets, oldPolicy.Spec.TargetRef.Name)
	}
	// Rack manifests record policy generations, not status, so a status-only
	// update changes no rack.
	specChanged := !equality.Semantic.DeepEqual(oldPolicy.Spec, newPolicy.Spec)
	for _, target := range targets {
		r.routeRuntimePolicies(target)
		if specChanged {
			r.routeTargetRacks(target)
		}
	}
}

func (r *eventRouter) runtimePolicyDelete(object any) {
	policy, ok := eventObject[*mokkav1alpha1.SGPURuntimePolicy](object)
	if !ok {
		return
	}
	zap.L().Debug("Received informer event", eventFields("SGPURuntimePolicy", "delete", policy)...)
	r.routeRuntimePolicies(policy.Spec.TargetRef.Name)
	r.routeTargetRacks(policy.Spec.TargetRef.Name)
}

func (r *eventRouter) routeInventoryKey(inventory placementInventoryKey) {
	r.queues.inventories.Add(inventory.name)
	r.queues.addStatus(statusKey{kind: statusInventory, name: inventory.name, uid: inventory.uid})
}

func (r *eventRouter) routeAllInventories() {
	for _, object := range r.inventories.List() {
		inventory, ok := object.(*mokkav1alpha1.SGPUInventory)
		if !ok {
			continue
		}
		r.routeInventory(inventory)
	}
}

func (r *eventRouter) profileAdd(object any) {
	profile, ok := eventObject[*mokkav1alpha1.SGPURackProfile](object)
	if !ok {
		return
	}
	zap.L().Debug("Received informer event", eventFields("SGPURackProfile", "add", profile)...)
	r.invalidateTopology()
	r.routeAllInventories()
	r.routeProfileRacks(profile.Name)
}

func (r *eventRouter) profileUpdate(oldObject, newObject any) {
	oldProfile, oldOK := eventObject[*mokkav1alpha1.SGPURackProfile](oldObject)
	newProfile, newOK := eventObject[*mokkav1alpha1.SGPURackProfile](newObject)
	if !oldOK || !newOK {
		return
	}
	zap.L().Debug("Received informer event", eventFields("SGPURackProfile", "update", newProfile)...)
	if profileUnchanged(oldProfile, newProfile) {
		return
	}
	r.invalidateTopology()
	r.routeAllInventories()
	r.routeProfileRacks(newProfile.Name)
}

func (r *eventRouter) profileDelete(object any) {
	profile, ok := eventObject[*mokkav1alpha1.SGPURackProfile](object)
	if !ok {
		return
	}
	zap.L().Debug("Received informer event", eventFields("SGPURackProfile", "delete", profile)...)
	r.invalidateTopology()
	r.routeAllInventories()
	r.routeProfileRacks(profile.Name)
}

func (r *eventRouter) nodeAdd(object any) {
	node, ok := eventObject[*corev1.Node](object)
	if !ok {
		return
	}
	zap.L().Debug("Received informer event", eventFields("Node", "add", node)...)
	r.routeNodeWithBindings(node, nil, nil, true)
}

func (r *eventRouter) nodeUpdate(oldObject, newObject any) {
	oldNode, oldOK := eventObject[*corev1.Node](oldObject)
	newNode, newOK := eventObject[*corev1.Node](newObject)
	if !oldOK || !newOK {
		return
	}
	zap.L().Debug("Received informer event", eventFields("Node", "update", newNode)...)
	if oldNode.UID != newNode.UID {
		r.resumeDeletedNode(oldNode)
	}
	if nodeUnchanged(oldNode, newNode) {
		return
	}
	bound := r.boundRacks(newNode.Name, newNode.UID)
	if projectionOnlyNodeUpdate(oldNode, newNode) && projectionsMatchBindings(newNode, bound) {
		for _, rack := range bound {
			r.queues.addStatus(statusKey{kind: statusRack, name: rack.Name, uid: rack.UID})
			r.queues.addStatus(statusKey{
				kind: statusInventory, name: rack.Spec.InventoryRef.Name, uid: rack.Spec.InventoryRef.UID,
			})
		}
		return
	}
	groups := append(r.registry.matching(oldNode), r.registry.matching(newNode)...)
	r.routeNodeWithBindings(newNode, uniqueGroupKeys(groups), bound, false)
}

func (r *eventRouter) nodeDelete(object any) {
	node, ok := eventObject[*corev1.Node](object)
	if !ok {
		return
	}
	zap.L().Debug("Received informer event", eventFields("Node", "delete", node)...)
	groups := r.registry.matching(node)
	bound := r.boundRacks(node.Name, node.UID)
	deferred := make(map[allocate.RackGroupKey]struct{})
	for _, rack := range bound {
		for _, slot := range rack.Spec.Nodes {
			if !slot.BoundTo(node.Name, node.UID) {
				continue
			}
			cleanup := cleanupFor(rack, slot, sgpurelease.NodeGone)
			if r.pendingCleanup != nil {
				if pending, found := r.pendingCleanup(cleanup); found {
					cleanup = pending
				}
			}
			r.queues.projections.Add(projectionKey{mode: projectionCleanup, cleanup: cleanup})
			deferred[cleanup.Binding.Coordinate.Group] = struct{}{}
		}
	}
	for _, key := range groups {
		if _, waitForCleanup := deferred[key]; !waitForCleanup {
			r.queues.groups.Add(key)
		}
		r.queues.addStatus(statusKey{kind: statusInventory, name: key.InventoryName, uid: key.InventoryUID})
	}
}

func (r *eventRouter) routeNodeWithBindings(
	node *corev1.Node,
	groups []allocate.RackGroupKey,
	bound []*mokkav1alpha1.SGPURack,
	fresh bool,
) {
	if groups == nil {
		groups = r.registry.matching(node)
	}
	for _, key := range groups {
		r.queues.groups.Add(key)
		r.queues.addStatus(statusKey{kind: statusInventory, name: key.InventoryName, uid: key.InventoryUID})
	}
	if bound == nil {
		bound = r.boundRacks(node.Name, node.UID)
	}
	if len(bound) > 0 {
		r.routeNodeRelease(node, bound, false)
	}
	for _, rack := range bound {
		var freshSlots map[int32]types.UID
		if fresh {
			freshSlots = make(map[int32]types.UID)
			for _, slot := range rack.Spec.Nodes {
				if slot.BoundTo(node.Name, node.UID) {
					freshSlots[slot.Index] = slot.NodeRef.UID
				}
			}
		}
		r.routeRackCurrent(rack, false, freshSlots)
	}
}

// A Node can leave the placement selector before its publisher releases the
// labels. Follow the recorded assignment without making the Node allocatable.
func (r *eventRouter) recordedNodeHandler() cache.ResourceEventHandlerFuncs {
	return cache.ResourceEventHandlerFuncs{
		AddFunc:    func(obj any) { r.recordedNodeChanged(nil, obj) },
		UpdateFunc: r.recordedNodeChanged,
		DeleteFunc: func(obj any) {
			if node, ok := eventObject[*corev1.Node](obj); ok {
				r.resumeDeletedNode(node)
			}
		},
	}
}

func (r *eventRouter) recordedNodeChanged(oldObject, newObject any) {
	node, ok := eventObject[*corev1.Node](newObject)
	if !ok {
		return
	}
	old, _ := oldObject.(*corev1.Node)
	if old != nil && old.UID != node.UID {
		r.resumeDeletedNode(old)
	}
	newAssignment := old == nil || old.UID != node.UID ||
		old.Annotations[sgpumetadata.AssignmentAnnotation] != node.Annotations[sgpumetadata.AssignmentAnnotation]
	if !newAssignment && old.Labels[sgpumetadata.PublishedLabel] == node.Labels[sgpumetadata.PublishedLabel] {
		return
	}
	r.routeNodeRelease(node, r.boundRacks(node.Name, node.UID), newAssignment)
}

func (r *eventRouter) routeNodeRelease(node *corev1.Node, racks []*mokkav1alpha1.SGPURack, publish bool) {
	a, err := sgpuassignment.DecodeAssignment(node.Annotations[sgpumetadata.AssignmentAnnotation])
	released := node.Labels[sgpumetadata.PublishedLabel] != "true"
	for _, rack := range racks {
		for _, slot := range rack.Spec.Nodes {
			if !slot.BoundTo(node.Name, node.UID) {
				continue
			}
			if publish && err == nil && a.Released(node.UID, slot.NodeRef.AssignmentGeneration) {
				r.queues.addStatus(statusKey{kind: statusRack, name: rack.Name, uid: rack.UID})
			}
			// The same update can remove the annotation. The pending cleanup
			// checks the live assignment again before it frees the binding.
			if released {
				r.resumeCleanup(rack, slot)
			}
		}
	}
}

func (r *eventRouter) resumeDeletedNode(node *corev1.Node) {
	for _, rack := range r.boundRacks(node.Name, node.UID) {
		for _, slot := range rack.Spec.Nodes {
			if slot.BoundTo(node.Name, node.UID) {
				r.resumeCleanup(rack, slot)
			}
		}
	}
}

func (r *eventRouter) resumeCleanup(rack *mokkav1alpha1.SGPURack, slot mokkav1alpha1.SGPURackNode) {
	if r.pendingCleanup == nil {
		return
	}
	// Keep the original reason: retiring a rack must resume the inventory,
	// whereas releasing a single binding resumes just its group.
	if cleanup, ok := r.pendingCleanup(cleanupFor(rack, slot, "")); ok {
		r.queues.projections.Add(projectionKey{mode: projectionCleanup, cleanup: cleanup})
	}
}

func (r *eventRouter) rackAdd(object any) {
	rack, ok := eventObject[*mokkav1alpha1.SGPURack](object)
	if !ok {
		return
	}
	zap.L().Debug("Received informer event", eventFields("SGPURack", "add", rack)...)
	if r.observeRackStatus != nil {
		r.observeRackStatus(rack)
	}
	r.invalidateRackCapacity()
	r.routeRackWaiters(rack.Name)
	fresh := make(map[int32]types.UID)
	freeSlot := false
	for _, slot := range rack.Spec.Nodes {
		if slot.NodeRef == nil {
			freeSlot = true
			continue
		}
		fresh[slot.Index] = slot.NodeRef.UID
	}
	r.routeRackCurrent(rack, freeSlot || !rackOwnedByReference(rack), fresh)
}

//nolint:cyclop // Rack updates route independent cleanup, projection, allocation, and status edges.
func (r *eventRouter) rackUpdate(oldObject, newObject any) {
	oldRack, oldOK := eventObject[*mokkav1alpha1.SGPURack](oldObject)
	newRack, newOK := eventObject[*mokkav1alpha1.SGPURack](newObject)
	if !oldOK || !newOK {
		return
	}
	zap.L().Debug("Received informer event", eventFields("SGPURack", "update", newRack)...)
	written := r.observeRackStatus != nil && r.observeRackStatus(newRack)
	if rackUnchanged(oldRack, newRack) {
		if !equality.Semantic.DeepEqual(oldRack.Status.Published, newRack.Status.Published) {
			r.routePendingProjections(newRack)
			// A published state the leader did not write may come from a
			// previous leader that was still writing from older caches, and no
			// revision shows an older accepted-policy set; or the record was
			// lost. Only the rack's status reconcile publishes the current state
			// again: informers never resync.
			if !written {
				r.queues.addStatus(statusKey{kind: statusRack, name: newRack.Name, uid: newRack.UID})
			}
		}
		return
	}
	if rackCapacityUnchanged(oldRack, newRack) {
		r.invalidateAllocation()
	} else {
		r.invalidateRackCapacity()
	}
	deletionStarted := oldRack.DeletionTimestamp == nil && newRack.DeletionTimestamp != nil
	if rackOwnershipChanged(oldRack, newRack) || deletionStarted {
		r.routeRackWaiters(oldRack.Name)
		if oldRack.Name != newRack.Name {
			r.routeRackWaiters(newRack.Name)
		}
	}
	newBindings := make(map[int32]types.UID, len(newRack.Spec.Nodes))
	for _, slot := range newRack.Spec.Nodes {
		if slot.NodeRef != nil {
			newBindings[slot.Index] = slot.NodeRef.UID
		}
	}
	oldBindings := make(map[int32]types.UID, len(oldRack.Spec.Nodes))
	for _, slot := range oldRack.Spec.Nodes {
		if slot.NodeRef != nil {
			oldBindings[slot.Index] = slot.NodeRef.UID
		}
		if slot.NodeRef == nil || newBindings[slot.Index] == slot.NodeRef.UID {
			continue
		}
		cleanup := cleanupFor(oldRack, slot, sgpurelease.CapacityShrink)
		r.queues.projections.Add(projectionKey{mode: projectionCleanup, cleanup: cleanup})
		r.routeReleasedNode(cleanup.Binding.Node)
	}
	if newRack.DeletionTimestamp != nil {
		r.routeRackInventory(newRack)
		r.routeRackCurrent(newRack, false, nil)
		return
	}
	templateChanged := !rackTemplateUnchanged(oldRack, newRack)
	if templateChanged {
		r.routeRackInventory(oldRack)
		r.routeRackInventory(newRack)
	}
	fresh := make(map[int32]types.UID)
	for index, uid := range newBindings {
		if oldBindings[index] != uid {
			fresh[index] = uid
		}
	}
	r.routeRackCurrent(newRack, !templateChanged && !rackBindingsUnchanged(oldRack, newRack), fresh)
}

func (r *eventRouter) rackDelete(object any) {
	rack, ok := eventObject[*mokkav1alpha1.SGPURack](object)
	if !ok {
		return
	}
	zap.L().Debug("Received informer event", eventFields("SGPURack", "delete", rack)...)
	if r.forgetRackStatus != nil {
		r.forgetRackStatus(rack.Name, rack.UID)
	}
	r.invalidateRackCapacity()
	for _, slot := range rack.Spec.Nodes {
		if slot.NodeRef == nil {
			continue
		}
		cleanup := cleanupFor(rack, slot, sgpurelease.RackDeleting)
		r.queues.projections.Add(projectionKey{mode: projectionCleanup, cleanup: cleanup})
		r.routeReleasedNode(cleanup.Binding.Node)
	}
	if !r.currentRackDelete(rack) {
		return
	}
	r.routeRackWaiters(rack.Name)
	if r.rackDesired(rack) {
		r.routeRackInventory(rack)
	}
}

// A destination may have already processed the Node's placement and cleanup
// events while the old durable binding still prevented allocation.
func (r *eventRouter) routeReleasedNode(reference allocate.NodeReference) {
	record, exists := r.nodes.GetByName(reference.Name)
	if !exists || record.Node().UID != reference.UID {
		return
	}
	for _, key := range r.registry.matching(record.Node()) {
		r.queues.groups.Add(key)
		r.queues.addStatus(statusKey{kind: statusInventory, name: key.InventoryName, uid: key.InventoryUID})
	}
}

func (r *eventRouter) routeRackWaiters(name string) {
	waiters := r.waiters.waiters(name)
	for _, key := range waiters {
		r.queues.inventories.Add(key.InventoryName)
		r.queues.addStatus(statusKey{
			kind: statusInventory, name: key.InventoryName, uid: key.InventoryUID,
		})
	}
}

func rackOwnerGroup(rack *mokkav1alpha1.SGPURack) (allocate.RackGroupKey, bool) {
	owner := rack.InventoryOwner()
	if owner == nil || owner.Name == "" || owner.UID == "" || rack.Spec.Identity.RackGroup == "" {
		return allocate.RackGroupKey{}, false
	}
	return allocate.RackGroupKey{
		InventoryName: owner.Name,
		InventoryUID:  owner.UID,
		RackGroup:     rack.Spec.Identity.RackGroup,
	}, true
}

func (r *eventRouter) currentRackDelete(deleted *mokkav1alpha1.SGPURack) bool {
	object, exists, err := r.racks.GetByKey(deleted.Name)
	if err != nil {
		zap.L().Error("Check Rack delete against informer cache", zap.Error(err), zap.String("rack", deleted.Name))
		return true
	}
	if !exists {
		return true
	}
	current, ok := object.(*mokkav1alpha1.SGPURack)
	return !ok || current.UID == deleted.UID
}

func rackOwnershipChanged(old, current *mokkav1alpha1.SGPURack) bool {
	return !equality.Semantic.DeepEqual(old.OwnerReferences, current.OwnerReferences) ||
		old.Spec.InventoryRef != current.Spec.InventoryRef
}

func (r *eventRouter) routeRackCurrent(rack *mokkav1alpha1.SGPURack, reconcile bool, fresh map[int32]types.UID) {
	if reconcile {
		r.routeRackDependencies(rack)
	}
	if rackOwnedByReference(rack) {
		for _, slot := range rack.Spec.Nodes {
			if slot.NodeRef != nil {
				r.queues.projections.Add(projectionKey{
					mode: projectionApply, rackName: rack.Name, nodeIndex: slot.Index,
					fresh: fresh[slot.Index] == slot.NodeRef.UID,
				})
			}
		}
	}
	r.queues.addStatus(statusKey{kind: statusRack, name: rack.Name, uid: rack.UID})
}

// routePendingProjections queues projection for each binding whose Node does
// not publish it yet. A Node publishes its binding only once the rack's
// published state covers that binding, so a newer publication can unblock it.
func (r *eventRouter) routePendingProjections(rack *mokkav1alpha1.SGPURack) {
	if !rackOwnedByReference(rack) {
		return
	}
	for _, slot := range rack.Spec.Nodes {
		if slot.NodeRef == nil {
			continue
		}
		if record, exists := r.nodes.GetByName(slot.NodeRef.Name); exists &&
			sgpuprojection.MatchesBinding(record.Node(), rack, &slot) {
			continue
		}
		r.queues.projections.Add(projectionKey{mode: projectionApply, rackName: rack.Name, nodeIndex: slot.Index})
	}
}

func rackOwnedByReference(rack *mokkav1alpha1.SGPURack) bool {
	_, owned := rackOwnerGroup(rack)
	return owned && rack.OwnerMatchesInventoryRef()
}

func (r *eventRouter) rackDesired(rack *mokkav1alpha1.SGPURack) bool {
	key, owned := rackOwnerGroup(rack)
	if !owned {
		return false
	}
	object, exists, err := r.inventories.GetByKey(key.InventoryName)
	if err != nil || !exists {
		return false
	}
	inventory, ok := object.(*mokkav1alpha1.SGPUInventory)
	if !ok || inventory.UID != key.InventoryUID || inventory.DeletionTimestamp != nil {
		return false
	}
	for _, group := range inventory.Spec.RackGroups {
		if group.ID == rack.Spec.Identity.RackGroup {
			return rack.Spec.Identity.RackIndex >= 0 && rack.Spec.Identity.RackIndex < group.Count
		}
	}
	return false
}

func (r *eventRouter) routeRackDependencies(rack *mokkav1alpha1.SGPURack) {
	key, owned := rackOwnerGroup(rack)
	if !owned {
		return
	}
	r.queues.groups.Add(key)
	r.queues.addStatus(statusKey{
		kind: statusInventory, name: key.InventoryName, uid: key.InventoryUID,
	})
}

func (r *eventRouter) routeRackInventory(rack *mokkav1alpha1.SGPURack) {
	key, owned := rackOwnerGroup(rack)
	if !owned {
		return
	}
	r.queues.inventories.Add(key.InventoryName)
	r.queues.addStatus(statusKey{
		kind: statusInventory, name: key.InventoryName, uid: key.InventoryUID,
	})
}

func (r *eventRouter) boundRacks(name string, uid types.UID) []*mokkav1alpha1.SGPURack {
	indexed := make(map[string]*mokkav1alpha1.SGPURack)
	for index, value := range map[string]string{
		sgpuinventory.RackByNodeUIDIndex:  string(uid),
		sgpuinventory.RackByNodeNameIndex: name,
	} {
		objects, err := r.racks.ByIndex(index, value)
		if err != nil {
			zap.L().Error("Look up racks for Node", zap.Error(err), zap.String("node", name), zap.String("index", index))
			continue
		}
		for _, object := range objects {
			if rack, ok := object.(*mokkav1alpha1.SGPURack); ok {
				indexed[rack.Name] = rack
			}
		}
	}
	racks := make([]*mokkav1alpha1.SGPURack, 0, len(indexed))
	for _, rack := range indexed {
		racks = append(racks, rack)
	}
	slices.SortFunc(racks, func(a, b *mokkav1alpha1.SGPURack) int { return cmp.Compare(a.Name, b.Name) })
	return racks
}

func cleanupFor(rack *mokkav1alpha1.SGPURack, slot mokkav1alpha1.SGPURackNode, reason sgpurelease.Reason) sgpurelease.Cleanup {
	return sgpurelease.Cleanup{
		RackName:             rack.Name,
		RackUID:              rack.UID,
		AssignmentGeneration: slot.NodeRef.AssignmentGeneration,
		Reason:               reason,
		Binding: allocate.Binding{
			Coordinate: allocate.Coordinate{
				Group: allocate.RackGroupKey{
					InventoryName: rack.Spec.InventoryRef.Name,
					InventoryUID:  rack.Spec.InventoryRef.UID,
					RackGroup:     rack.Spec.Identity.RackGroup,
				},
				RackIndex: rack.Spec.Identity.RackIndex,
				NodeIndex: slot.Index,
			},
			Node: allocate.NodeReference{Name: slot.NodeRef.Name, UID: slot.NodeRef.UID},
		},
	}
}

// eventFields identifies a received informer event in log entries.
func eventFields(kind, event string, object metav1.Object) []zap.Field {
	return []zap.Field{
		zap.String("kind", kind),
		zap.String("event", event),
		zap.String("name", object.GetName()),
		zap.String("uid", string(object.GetUID())),
		zap.String("resourceVersion", object.GetResourceVersion()),
	}
}

func eventObject[T any](object any) (T, bool) {
	if typed, ok := object.(T); ok {
		return typed, true
	}
	switch tombstone := object.(type) {
	case cache.DeletedFinalStateUnknown:
		typed, ok := tombstone.Obj.(T)
		return typed, ok
	case *cache.DeletedFinalStateUnknown:
		typed, ok := tombstone.Obj.(T)
		return typed, ok
	default:
		var zero T
		// The event is dropped and informers keep running, so this is unexpected
		// rather than a failed operation.
		zap.L().Warn("Unexpected informer event object", zap.String("type", fmt.Sprintf("%T", object)))
		return zero, false
	}
}

func inventoryUnchanged(old, current *mokkav1alpha1.SGPUInventory) bool {
	return old.UID == current.UID &&
		equality.Semantic.DeepEqual(old.Spec, current.Spec) &&
		equality.Semantic.DeepEqual(old.Finalizers, current.Finalizers) &&
		equality.Semantic.DeepEqual(old.DeletionTimestamp, current.DeletionTimestamp)
}

func inventoryAllocationUnchanged(old, current *mokkav1alpha1.SGPUInventory) bool {
	return old.Name == current.Name && old.UID == current.UID &&
		equality.Semantic.DeepEqual(old.Spec, current.Spec) &&
		equality.Semantic.DeepEqual(old.DeletionTimestamp, current.DeletionTimestamp)
}

func profileUnchanged(old, current *mokkav1alpha1.SGPURackProfile) bool {
	return old.UID == current.UID &&
		equality.Semantic.DeepEqual(old.Spec, current.Spec) &&
		equality.Semantic.DeepEqual(old.DeletionTimestamp, current.DeletionTimestamp)
}

// runtimePolicyUnchanged ignores metadata-only updates. Unlike racks, a
// status-only update still counts: the status reconciler trusts a cached
// status that already matches its decision, so it must look again once the
// informer observes a status write it had not seen.
func runtimePolicyUnchanged(old, current *mokkav1alpha1.SGPURuntimePolicy) bool {
	return old.UID == current.UID &&
		equality.Semantic.DeepEqual(old.Spec, current.Spec) &&
		equality.Semantic.DeepEqual(old.Status, current.Status)
}

func rackUnchanged(old, current *mokkav1alpha1.SGPURack) bool {
	return old.UID == current.UID &&
		old.Labels[sgpuinventory.KWOKShardLabel] == current.Labels[sgpuinventory.KWOKShardLabel] &&
		equality.Semantic.DeepEqual(old.Spec, current.Spec) &&
		equality.Semantic.DeepEqual(old.OwnerReferences, current.OwnerReferences) &&
		equality.Semantic.DeepEqual(old.DeletionTimestamp, current.DeletionTimestamp)
}

func rackCapacityUnchanged(old, current *mokkav1alpha1.SGPURack) bool {
	if old.Name != current.Name || old.UID != current.UID ||
		old.Spec.InventoryRef != current.Spec.InventoryRef ||
		old.Spec.Identity.RackGroup != current.Spec.Identity.RackGroup ||
		!equality.Semantic.DeepEqual(old.OwnerReferences, current.OwnerReferences) ||
		len(old.Spec.Nodes) != len(current.Spec.Nodes) {
		return false
	}
	return old.Spec.GPUCount() == current.Spec.GPUCount()
}

func rackTemplateUnchanged(old, current *mokkav1alpha1.SGPURack) bool {
	return old.Labels[sgpuinventory.KWOKShardLabel] == current.Labels[sgpuinventory.KWOKShardLabel] &&
		equality.Semantic.DeepEqual(old.Spec.WithoutBindings(), current.Spec.WithoutBindings()) &&
		equality.Semantic.DeepEqual(old.OwnerReferences, current.OwnerReferences)
}

func rackBindingsUnchanged(old, current *mokkav1alpha1.SGPURack) bool {
	oldBindings := make(map[int32]*mokkav1alpha1.SGPUNodeReference, len(old.Spec.Nodes))
	for _, slot := range old.Spec.Nodes {
		oldBindings[slot.Index] = slot.NodeRef
	}
	currentBindings := make(map[int32]*mokkav1alpha1.SGPUNodeReference, len(current.Spec.Nodes))
	for _, slot := range current.Spec.Nodes {
		currentBindings[slot.Index] = slot.NodeRef
	}
	return equality.Semantic.DeepEqual(oldBindings, currentBindings)
}

func nodeUnchanged(old, current *corev1.Node) bool {
	return old.UID == current.UID &&
		equality.Semantic.DeepEqual(allocate.PlacementLabels(old), allocate.PlacementLabels(current)) &&
		old.Annotations[sgpumetadata.AssignmentAnnotation] == current.Annotations[sgpumetadata.AssignmentAnnotation] &&
		equality.Semantic.DeepEqual(old.ManagedFields, current.ManagedFields) &&
		equality.Semantic.DeepEqual(old.DeletionTimestamp, current.DeletionTimestamp)
}

func projectionOnlyNodeUpdate(old, current *corev1.Node) bool {
	return old.Name == current.Name && old.UID == current.UID &&
		sgpumetadata.LabelsEqualIgnoringProjection(allocate.PlacementLabels(old), allocate.PlacementLabels(current)) &&
		equality.Semantic.DeepEqual(old.DeletionTimestamp, current.DeletionTimestamp)
}

func projectionsMatchBindings(node *corev1.Node, racks []*mokkav1alpha1.SGPURack) bool {
	found := false
	for _, rack := range racks {
		for i := range rack.Spec.Nodes {
			slot := &rack.Spec.Nodes[i]
			if !slot.BoundTo(node.Name, node.UID) {
				continue
			}
			found = true
			if !sgpuprojection.MatchesBinding(node, rack, slot) {
				return false
			}
		}
	}
	return found
}

func groupKey(inventory *mokkav1alpha1.SGPUInventory, group string) allocate.RackGroupKey {
	return allocate.RackGroupKey{InventoryName: inventory.Name, InventoryUID: inventory.UID, RackGroup: group}
}

func uniqueGroupKeys(keys []allocate.RackGroupKey) []allocate.RackGroupKey {
	slices.SortFunc(keys, allocate.RackGroupKey.Compare)
	return slices.Compact(keys)
}
