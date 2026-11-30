// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

// Package nodecatalog maintains the controller's rebuildable, allocation-
// oriented view of eligible Kubernetes Nodes.
package nodecatalog

import (
	"cmp"
	"slices"
	"sync"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"

	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/allocate"
	sgpumetadata "github.com/NVIDIA/k8s-test-infra/internal/sgpu/metadata"
)

// Record is one immutable Node observation shared by catalog indexes and
// reconciliation snapshots.
type Record struct {
	node       *corev1.Node
	allocation allocate.KubernetesNode
}

// Node returns the informer-owned immutable Kubernetes view.
func (r *Record) Node() *corev1.Node { return r.node }

// Allocation returns the allocation-relevant view without copying labels.
func (r *Record) Allocation() allocate.KubernetesNode { return r.allocation }

// Snapshot is one immutable catalog generation. Its slices are shared between
// reconciles and must be treated as read-only.
type Snapshot struct {
	records    []*Record
	allocation []allocate.KubernetesNode
	generation uint64
}

// Records returns all records in deterministic Node identity order.
func (s *Snapshot) Records() []*Record { return s.records }

// AllocationNodes returns the cached allocator input for this generation.
func (s *Snapshot) AllocationNodes() []allocate.KubernetesNode { return s.allocation }

// Generation identifies the exact allocation-relevant Node input revision.
func (s *Snapshot) Generation() uint64 { return s.generation }

type recordSet map[*Record]struct{}

type labelValue struct {
	key   string
	value string
}

// Catalog is local derived state populated from one eligible-Node informer.
// Kubernetes remains authoritative and a restart rebuilds the entire catalog.
type Catalog struct {
	mu sync.RWMutex

	byName       map[string]*Record
	byLabelKey   map[string]recordSet
	byLabelValue map[labelValue]recordSet
	snapshot     *Snapshot
	generation   uint64
}

// New returns an empty catalog.
func New() *Catalog {
	return &Catalog{
		byName:       make(map[string]*Record),
		byLabelKey:   make(map[string]recordSet),
		byLabelValue: make(map[labelValue]recordSet),
	}
}

// Upsert publishes a new immutable record for the observed Node generation.
func (c *Catalog) Upsert(node *corev1.Node) {
	if node == nil || node.Name == "" || node.UID == "" {
		return
	}
	allocation := allocate.KubernetesNode{
		Name: node.Name, UID: node.UID,
		CreationTimestamp: node.CreationTimestamp.Time,
		Terminating:       node.DeletionTimestamp != nil,
		Labels:            allocate.PlacementLabels(node),
	}
	record := &Record{
		node:       node,
		allocation: allocation,
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	allocationChanged := true
	if previous := c.byName[node.Name]; previous != nil && previous.node.UID == node.UID {
		allocationChanged = !allocationNodeEqual(previous, allocation)
	}
	if previous := c.byName[node.Name]; previous != nil {
		c.removeLocked(previous)
	}
	c.byName[node.Name] = record
	c.indexLocked(record)
	if allocationChanged {
		c.generation++
	}
	c.snapshot = nil
}

// Delete removes only the exact Node instance, so a stale delete cannot evict
// a same-name replacement.
func (c *Catalog) Delete(name string, uid types.UID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	record := c.byName[name]
	if record == nil || record.node.UID != uid {
		return
	}
	c.removeLocked(record)
	c.generation++
	c.snapshot = nil
}

// Generation returns the current allocation-relevant Node revision.
func (c *Catalog) Generation() uint64 {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.generation
}

// GetByName returns the current immutable record for a Node name.
func (c *Catalog) GetByName(name string) (*Record, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	record, found := c.byName[name]
	return record, found
}

// Snapshot returns a cached immutable view until the next Node change.
func (c *Catalog) Snapshot() *Snapshot {
	c.mu.RLock()
	current := c.snapshot
	c.mu.RUnlock()
	if current != nil {
		return current
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.snapshot != nil {
		return c.snapshot
	}
	records := make([]*Record, 0, len(c.byName))
	for _, record := range c.byName {
		records = append(records, record)
	}
	sortRecords(records)
	allocation := make([]allocate.KubernetesNode, len(records))
	for index, record := range records {
		allocation[index] = record.allocation
	}
	c.snapshot = &Snapshot{records: records, allocation: allocation, generation: c.generation}
	return c.snapshot
}

// Candidates returns the smallest positively indexed candidate set. Selectors
// without a positive index use the full snapshot.
func (c *Catalog) Candidates(selector labels.Selector) []*Record {
	if labels.MatchesNothing(selector) {
		return nil
	}
	requirements, selectable := selector.Requirements()
	if !selectable {
		return nil
	}
	if records := c.indexedCandidates(requirements); records != nil {
		return records
	}
	return c.Snapshot().Records()
}

// indexedCandidates returns nil when no requirement has an index.
func (c *Catalog) indexedCandidates(requirements labels.Requirements) []*Record {
	c.mu.RLock()
	defer c.mu.RUnlock()

	var smallest []recordSet
	var smallestSize int
	for _, requirement := range requirements {
		buckets := c.indexBucketsLocked(requirement)
		if buckets == nil {
			continue
		}

		// A Node has one value per label key, so these buckets are disjoint.
		size := 0
		for _, bucket := range buckets {
			size += len(bucket)
		}
		if size == 0 {
			return []*Record{}
		}
		if smallest == nil || size < smallestSize {
			smallest, smallestSize = buckets, size
		}
	}
	if smallest == nil {
		return nil
	}
	records := make([]*Record, 0, smallestSize)
	for _, bucket := range smallest {
		for record := range bucket {
			records = append(records, record)
		}
	}
	return records
}

func (c *Catalog) indexBucketsLocked(requirement labels.Requirement) []recordSet {
	switch requirement.Operator() {
	case selection.Equals, selection.DoubleEquals, selection.In:
		values := requirement.Values()
		buckets := make([]recordSet, 0, len(values))
		for value := range values {
			buckets = append(buckets, c.byLabelValue[labelValue{key: requirement.Key(), value: value}])
		}
		return buckets
	case selection.Exists:
		return []recordSet{c.byLabelKey[requirement.Key()]}
	default:
		return nil
	}
}

func (c *Catalog) indexLocked(record *Record) {
	for key, value := range record.allocation.Labels {
		addToSet(c.byLabelKey, key, record)
		addToSet(c.byLabelValue, labelValue{key: key, value: value}, record)
	}
}

func (c *Catalog) removeLocked(record *Record) {
	if c.byName[record.node.Name] == record {
		delete(c.byName, record.node.Name)
	}
	for key, value := range record.allocation.Labels {
		removeFromSet(c.byLabelKey, key, record)
		removeFromSet(c.byLabelValue, labelValue{key: key, value: value}, record)
	}
}

func allocationNodeEqual(previous *Record, allocation allocate.KubernetesNode) bool {
	return previous.allocation.Name == allocation.Name &&
		previous.allocation.UID == allocation.UID &&
		previous.allocation.CreationTimestamp.Equal(allocation.CreationTimestamp) &&
		previous.allocation.Terminating == allocation.Terminating &&
		sgpumetadata.LabelsEqualIgnoringProjection(previous.allocation.Labels, allocation.Labels)
}

func addToSet[K comparable](index map[K]recordSet, key K, record *Record) {
	set := index[key]
	if set == nil {
		set = make(recordSet)
		index[key] = set
	}
	set[record] = struct{}{}
}

func removeFromSet[K comparable](index map[K]recordSet, key K, record *Record) {
	set := index[key]
	delete(set, record)
	if len(set) == 0 {
		delete(index, key)
	}
}

func sortRecords(records []*Record) {
	slices.SortFunc(records, func(a, b *Record) int {
		if order := cmp.Compare(a.node.Name, b.node.Name); order != 0 {
			return order
		}
		return cmp.Compare(string(a.node.UID), string(b.node.UID))
	})
}
