// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package source

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/delivery"
)

type fetchSnapshot func(context.Context, delivery.Request) (delivery.Response, error)

func (f fetchSnapshot) Fetch(ctx context.Context, req delivery.Request) (delivery.Response, error) {
	return f(ctx, req)
}

type memoryCheckpoint struct {
	stored    delivery.Response
	owner     *delivery.NodeIdentity
	intent    *delivery.Response
	recordErr error
	err       error
}

func (m *memoryCheckpoint) load(node delivery.NodeIdentity) (checkpointContents, error) {
	cached := checkpointContents{ownershipKnown: true, owned: m.owner != nil}
	if m.stored.Node == node {
		committed := m.stored
		cached.snapshot = &committed
	}
	if m.intent != nil && m.intent.Node == node {
		cached.intent = m.intent
	}
	return cached, nil
}

func (m *memoryCheckpoint) record(owner *delivery.NodeIdentity, snapshot, intent *delivery.Response) error {
	if m.recordErr != nil {
		return m.recordErr
	}
	m.owner, m.intent = nil, intent
	if owner != nil {
		m.owner = new(*owner)
	}
	m.stored = delivery.Response{}
	if snapshot != nil {
		m.stored = *snapshot
	}
	return nil
}

func (m *memoryCheckpoint) clear() error {
	return m.record(nil, nil, nil)
}

func (m *memoryCheckpoint) save(r delivery.Response) error {
	if m.err != nil {
		return m.err
	}
	var owner *delivery.NodeIdentity
	if r.State == delivery.Assigned {
		owner = &r.Node
	}
	return m.record(owner, &r, nil)
}

func TestPollOnlyAdvancesAfterApplyAndCheckpoint(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	node := delivery.NodeIdentity{NodeName: "worker-01", NodeUID: "node-instance-a"}
	store := &memoryCheckpoint{}
	var cursors []*delivery.Cursor
	var offered delivery.Response
	var count int
	applyErr := errors.New("stage failed")
	s := ControlPlaneSource{
		name: node.NodeName, store: store,
		lookup: func(context.Context, string) (string, error) { return node.NodeUID, nil },
		client: fetchSnapshot(func(_ context.Context, req delivery.Request) (delivery.Response, error) {
			require.Equal(t, node, req.Node)
			cursors = append(cursors, req.LastApplied)
			return offered, offered.Validate(req)
		}),
	}
	apply := func(_ context.Context, state *agent.State, claim func() error) error {
		require.NotNil(t, state)
		require.NoError(t, claim())
		count++
		return applyErr
	}
	var p deliveryProgress
	offered = testAssignedSnapshot(t)
	require.ErrorIs(t, s.poll(ctx, &p, apply), applyErr)
	require.Nil(t, p.committed)
	require.Equal(t, 1, count)

	applyErr = nil
	store.err = errors.New("checkpoint failed")
	require.ErrorIs(t, s.poll(ctx, &p, apply), store.err)
	require.Nil(t, p.committed)
	require.Equal(t, 2, count)
	require.Nil(t, cursors[0])
	require.Nil(t, cursors[1])

	store.err = nil
	require.NoError(t, s.poll(ctx, &p, apply))
	require.Equal(t, 2, count, "a failed checkpoint does not repeat host application")
	require.Equal(t, &offered.Cursor, cursors[2])
	require.Equal(t, offered, store.stored)
	require.NoError(t, s.poll(ctx, &p, apply))
	require.Equal(t, 2, count, "an equal committed snapshot is not restaged")

	offered.AssignmentRevision--
	require.Error(t, s.poll(ctx, &p, apply))
	require.Equal(t, 2, count)
}

func TestPollRejectsReplyWhenNodeChangesDuringRequest(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	node := delivery.NodeIdentity{NodeName: "worker-01", NodeUID: "node-instance-a"}
	uid := node.NodeUID
	store := &memoryCheckpoint{}
	s := ControlPlaneSource{
		name: node.NodeName, store: store,
		lookup: func(context.Context, string) (string, error) { return uid, nil },
		client: fetchSnapshot(func(_ context.Context, req delivery.Request) (delivery.Response, error) {
			require.Equal(t, node, req.Node)
			uid = "replacement"
			return delivery.Response{APIVersion: delivery.APIVersion, Node: node, Cursor: delivery.Cursor{AssignmentRevision: 8}, State: delivery.Unassigned}, nil
		}),
	}
	var p deliveryProgress
	var applied []*agent.State
	err := s.poll(ctx, &p, func(_ context.Context, state *agent.State, _ func() error) error {
		applied = append(applied, state)
		return nil
	})
	require.ErrorContains(t, err, "no longer matches")
	require.Empty(t, applied, "changing identity with no owner must not touch the host")
	require.Equal(t, uid, p.node.NodeUID)
	require.Nil(t, p.committed)
	require.Empty(t, store.stored.Node.NodeUID)
}

func TestColdPollFencesPublishedAssignmentBeforeFetch(t *testing.T) {
	t.Parallel()
	const authority = "https://control-plane.example"
	node := delivery.NodeIdentity{NodeName: "worker-01", NodeUID: "node-instance-a"}
	saved := testAssignedSnapshot(t)

	for _, tc := range []struct{ name, uid, authority string }{
		{"replacement Node", "node-instance-b", authority},
		{"absent Node", "", authority},
		{"different authority", node.NodeUID, "https://other.example"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			require.NoError(t, os.Chmod(dir, 0o700))
			lock, err := ReserveDeliveryHostAssets(dir, func() error { return nil })
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, lock.Close()) })
			require.NoError(t, (deliveryCheckpoint{dir: dir, authority: authority}).save(saved))

			// Simulate a crash: the publication survives, but no process state does.
			published := true
			outage := errors.New("delivery endpoint unavailable")
			s := ControlPlaneSource{
				name: node.NodeName, store: deliveryCheckpoint{dir: dir, authority: tc.authority},
				lookup: func(context.Context, string) (string, error) { return tc.uid, nil },
				client: fetchSnapshot(func(_ context.Context, req delivery.Request) (delivery.Response, error) {
					require.False(t, published, "withdraw before contacting delivery")
					require.Nil(t, req.LastApplied)
					return delivery.Response{}, outage
				}),
			}
			var p deliveryProgress
			err = s.poll(t.Context(), &p, func(_ context.Context, state *agent.State, _ func() error) error {
				require.Nil(t, state, "the rejected snapshot must not be replayed")
				published = false
				return nil
			})
			if tc.uid == "" {
				require.ErrorContains(t, err, "Node is absent")
			} else {
				require.ErrorIs(t, err, outage)
			}
			require.False(t, published)
			cached, err := (deliveryCheckpoint{dir: dir, authority: authority}).load(node)
			require.NoError(t, err)
			require.Equal(t, checkpointContents{ownershipKnown: true}, cached, "clearing a fenced snapshot must leave a durable no-owner receipt")
		})
	}
}

func TestColdPollFencesInitialPartialApply(t *testing.T) {
	t.Parallel()
	snapshot := testAssignedSnapshot(t)
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o700))
	store := deliveryCheckpoint{dir: dir, authority: "https://control-plane.example"}
	s := ControlPlaneSource{
		name: snapshot.Node.NodeName, store: store,
		lookup: func(context.Context, string) (string, error) { return snapshot.Node.NodeUID, nil },
		client: fetchSnapshot(func(context.Context, delivery.Request) (delivery.Response, error) { return snapshot, nil }),
	}
	var p deliveryProgress
	partialErr := errors.New("apply failed after publishing CDI")
	err := s.poll(t.Context(), &p, func(_ context.Context, state *agent.State, claim func() error) error {
		require.NotNil(t, state)
		require.Equal(t, snapshot.AssignmentRevision, state.AssignmentRevision)
		require.NoError(t, claim())
		cached, err := store.load(snapshot.Node)
		require.NoError(t, err)
		require.Equal(t, checkpointContents{ownershipKnown: true, owned: true, intent: &snapshot}, cached, "persist intent and ownership, not an applied receipt, before publication")
		return partialErr
	})
	require.ErrorIs(t, err, partialErr)
	require.Nil(t, p.committed)

	// No graceful shutdown: the next process sees only the persisted claim.
	outage := errors.New("delivery endpoint unavailable")
	s.client = fetchSnapshot(func(_ context.Context, req delivery.Request) (delivery.Response, error) {
		require.Nil(t, req.LastApplied)
		return delivery.Response{}, outage
	})
	p = deliveryProgress{}
	withdrawErr := errors.New("withdraw temporarily failed")
	apply := func(_ context.Context, state *agent.State, claim func() error) error {
		require.Nil(t, state, "an incomplete assignment cannot be replayed")
		require.Nil(t, claim)
		return withdrawErr
	}
	require.ErrorIs(t, s.poll(t.Context(), &p, apply), withdrawErr)
	cached, err := store.load(snapshot.Node)
	require.NoError(t, err)
	require.True(t, cached.owned, "keep ownership while withdrawal is incomplete")
	withdrawErr = nil
	require.ErrorIs(t, s.poll(t.Context(), &p, apply), outage)
	cached, err = store.load(snapshot.Node)
	require.NoError(t, err)
	require.Equal(t, checkpointContents{ownershipKnown: true, intent: &snapshot}, cached, "cleanup releases ownership without forgetting the floor")
	lower := snapshot
	lower.RackDeliveryGeneration--
	s.client = fetchSnapshot(func(context.Context, delivery.Request) (delivery.Response, error) { return lower, nil })
	require.ErrorContains(t, s.poll(t.Context(), &p, apply), "regresses the last-applied cursor")
}

func TestFirstTombstoneDoesNotWithdrawUnownedHost(t *testing.T) {
	t.Parallel()
	node := testAssignedSnapshot(t).Node
	store := &memoryCheckpoint{}
	tombstone := delivery.Response{APIVersion: delivery.APIVersion, Node: node, Cursor: delivery.Cursor{AssignmentRevision: 8}, State: delivery.Unassigned}
	s := ControlPlaneSource{
		name: node.NodeName, store: store,
		lookup: func(context.Context, string) (string, error) { return node.NodeUID, nil },
		client: fetchSnapshot(func(context.Context, delivery.Request) (delivery.Response, error) { return tombstone, nil }),
	}
	// Verify both the first tombstone and a replay on cold restart.
	for range 2 {
		var p deliveryProgress
		require.NoError(t, s.poll(t.Context(), &p, func(context.Context, *agent.State, func() error) error {
			t.Fatal("an unowned tombstone must not call the host reconciler (including CDI or NUMA withdrawal)")
			return nil
		}))
		require.Equal(t, &tombstone, p.committed)
	}
}

func TestPollRetriesWithdrawalSaveBeforeFetching(t *testing.T) {
	t.Parallel()
	prior := testAssignedSnapshot(t)
	node := prior.Node
	tombstone := delivery.Response{APIVersion: delivery.APIVersion, Node: node,
		Cursor: delivery.Cursor{AssignmentRevision: prior.AssignmentRevision + 1}, State: delivery.Unassigned}

	for _, tc := range []struct {
		name  string
		owned bool
	}{
		{name: "ownerless"},
		{name: "owned", owned: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := &memoryCheckpoint{}
			var initialCursor *delivery.Cursor
			var wantReconciles []bool // true for assignment, false for withdrawal
			if tc.owned {
				require.NoError(t, store.save(prior))
				initialCursor = &prior.Cursor
				wantReconciles = []bool{true, false} // replay the baseline, then withdraw
			}
			saveErr := errors.New("checkpoint save failed")
			store.err = saveErr
			offered := tombstone
			var cursors []*delivery.Cursor
			s := ControlPlaneSource{
				name: node.NodeName, store: store,
				lookup: func(context.Context, string) (string, error) { return node.NodeUID, nil },
				client: fetchSnapshot(func(_ context.Context, req delivery.Request) (delivery.Response, error) {
					cursors = append(cursors, req.LastApplied)
					return offered, offered.Validate(req)
				}),
			}
			var reconciles []bool
			apply := func(_ context.Context, state *agent.State, authorize func() error) error {
				reconciles = append(reconciles, state != nil)
				return authorize()
			}
			var p deliveryProgress
			require.ErrorIs(t, s.poll(t.Context(), &p, apply), saveErr)
			require.Equal(t, wantReconciles, reconciles)

			offered = prior
			for range 2 {
				require.ErrorIs(t, s.poll(t.Context(), &p, apply), saveErr)
				require.Equal(t, []*delivery.Cursor{initialCursor}, cursors, "do not fetch while the tombstone is uncommitted")
			}

			store.err = nil
			require.ErrorContains(t, s.poll(t.Context(), &p, apply), "regresses the last-applied cursor")
			require.Equal(t, []*delivery.Cursor{initialCursor, &tombstone.Cursor}, cursors)
			require.Equal(t, tombstone, store.stored)
			require.Equal(t, wantReconciles, reconciles, "neither save retries nor the stale offer should touch the host")
		})
	}
}

func testAssignedSnapshot(t *testing.T) delivery.Response {
	t.Helper()
	node := delivery.NodeIdentity{NodeName: "worker-01", NodeUID: "node-instance-a"}
	data, err := os.ReadFile("../../sgpu/delivery/testdata/assigned-a100.json")
	require.NoError(t, err)
	snapshot, err := delivery.DecodeResponse(data, delivery.Request{Node: node})
	require.NoError(t, err)
	return snapshot
}

func TestPollRestoresOnlyVerifiedNodeAndFencesReplacement(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	node := delivery.NodeIdentity{NodeName: "worker-01", NodeUID: "node-instance-a"}
	saved := testAssignedSnapshot(t)
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o700))
	store := deliveryCheckpoint{dir: dir, authority: "https://control-plane.example"}
	require.NoError(t, store.save(saved))
	outage := errors.New("offline")
	lookupErr := outage
	uid := node.NodeUID
	var request delivery.Request
	fetchErr := outage
	s := ControlPlaneSource{
		name: node.NodeName, store: store,
		lookup: func(context.Context, string) (string, error) { return uid, lookupErr },
		client: fetchSnapshot(func(_ context.Context, r delivery.Request) (delivery.Response, error) {
			request = r
			return delivery.Response{}, fetchErr
		}),
	}
	var applied []*agent.State
	apply := func(_ context.Context, state *agent.State, claim func() error) error {
		if state != nil {
			require.NoError(t, claim())
		}
		applied = append(applied, state)
		return nil
	}
	var p deliveryProgress
	require.ErrorIs(t, s.poll(ctx, &p, apply), outage)
	require.Empty(t, applied, "name alone is not enough to restore")
	lookupErr = nil
	require.ErrorIs(t, s.poll(ctx, &p, apply), outage)
	require.Len(t, applied, 1)
	restored := applied[0]
	require.NotNil(t, restored)
	require.Equal(t, saved.AssignmentRevision, restored.AssignmentRevision)
	require.Equal(t, saved.RackDeliveryGeneration, restored.RackDeliveryGeneration)
	require.Equal(t, saved.Configuration.NVML, restored.NVML)
	require.Equal(t, saved.Configuration.Infiniband, restored.Infiniband)
	require.Equal(t, &saved.Cursor, request.LastApplied)

	fetchErr = &DeliveryHTTPError{StatusCode: 409, Code: delivery.NodeUIDMismatch}
	require.ErrorIs(t, s.poll(ctx, &p, apply), fetchErr)
	require.Equal(t, []*agent.State{restored}, applied, "a response cannot choose the identity")
	uid = "replacement"
	require.ErrorIs(t, s.poll(ctx, &p, apply), fetchErr)
	require.Equal(t, []*agent.State{restored, nil}, applied)
	fetchErr = outage
	require.ErrorIs(t, s.poll(ctx, &p, apply), outage)
	require.Equal(t, uid, request.Node.NodeUID)
	require.Nil(t, request.LastApplied)
}

func TestColdPollBlocksUnknownCheckpointOwnership(t *testing.T) {
	t.Parallel()
	const authority = "https://control-plane.example"
	node := delivery.NodeIdentity{NodeName: "worker-01", NodeUID: "node-instance-a"}
	tombstone := delivery.Response{APIVersion: delivery.APIVersion, Node: node, Cursor: delivery.Cursor{AssignmentRevision: 8}, State: delivery.Unassigned}
	for _, tc := range []struct {
		name string
		data string
		mode os.FileMode
	}{
		{name: "truncated record", data: `{"version":1,"authority":"https://control-plane.example","owner":{"nodeName":"worker-01","nodeUID":"node-instance-a"},"snapshot":`, mode: 0o600},
		{name: "unusable file mode", data: `{"version":1,"authority":"https://control-plane.example"}`, mode: 0o644},
		{name: "unknown format with apparent owner", data: `{"version":2,"authority":"https://control-plane.example","owner":{"nodeName":"worker-01","nodeUID":"node-instance-a"}}`, mode: 0o600},
		{name: "incomplete owner", data: `{"version":1,"authority":"https://control-plane.example","owner":{"nodeName":"worker-01"}}`, mode: 0o600},
		{name: "missing checkpoint directory"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := filepath.Join(t.TempDir(), "checkpoints")
			path := filepath.Join(dir, checkpointName)
			if tc.mode != 0 {
				require.NoError(t, os.Mkdir(dir, 0o700))
				require.NoError(t, os.WriteFile(path, []byte(tc.data), tc.mode))
			}
			store := deliveryCheckpoint{dir: dir, authority: authority}
			canFetch := false
			s := ControlPlaneSource{
				name: node.NodeName, store: store,
				lookup: func(context.Context, string) (string, error) { return node.NodeUID, nil },
				client: fetchSnapshot(func(_ context.Context, req delivery.Request) (delivery.Response, error) {
					require.True(t, canFetch, "do not fetch until ownership can be determined")
					require.Nil(t, req.LastApplied)
					return tombstone, nil
				}),
			}
			reconcile := func(context.Context, *agent.State, func() error) error {
				t.Fatal("neither unknown ownership nor true absence authorizes host mutation")
				return nil
			}
			var p deliveryProgress
			for range 2 {
				require.ErrorContains(t, s.poll(t.Context(), &p, reconcile), "verify delivery checkpoint ownership")
				require.Equal(t, deliveryProgress{}, p)
			}
			if tc.mode != 0 {
				data, err := os.ReadFile(path)
				require.NoError(t, err)
				require.Equal(t, tc.data, string(data), "leave the existing record intact")
				require.NoError(t, os.Remove(path))
			} else {
				require.NoError(t, os.Mkdir(dir, 0o700))
			}
			canFetch = true
			require.NoError(t, s.poll(t.Context(), &p, reconcile), "an absent receipt in a usable directory is legitimate")
			require.Equal(t, &tombstone, p.committed)
			cached, err := store.load(node)
			require.NoError(t, err)
			require.False(t, cached.owned)
			require.Equal(t, &tombstone, cached.snapshot)
		})
	}
}

func TestColdPollWithdrawsKnownOwnerWithUnusableSnapshot(t *testing.T) {
	t.Parallel()
	const authority = "https://control-plane.example"
	node := delivery.NodeIdentity{NodeName: "worker-01", NodeUID: "node-instance-a"}
	foreign := delivery.Response{
		APIVersion: delivery.APIVersion,
		Node:       delivery.NodeIdentity{NodeName: node.NodeName, NodeUID: "foreign-uid"},
		Cursor:     delivery.Cursor{AssignmentRevision: 8},
		State:      delivery.Unassigned,
	}
	foreignJSON, err := json.Marshal(foreign)
	require.NoError(t, err)
	for name, snapshot := range map[string]json.RawMessage{"invalid": json.RawMessage(`{}`), "foreign": foreignJSON} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			require.NoError(t, os.Chmod(dir, 0o700))
			store := deliveryCheckpoint{dir: dir, authority: authority}
			data, err := json.Marshal(checkpointDocument{Version: checkpointVersion, Authority: authority, Owner: &node, Snapshot: snapshot})
			require.NoError(t, err)
			path := filepath.Join(dir, checkpointName)
			require.NoError(t, os.WriteFile(path, data, 0o600))
			withdrawn := false
			outage := errors.New("delivery endpoint unavailable")
			s := ControlPlaneSource{
				name: node.NodeName, store: store,
				lookup: func(context.Context, string) (string, error) { return node.NodeUID, nil },
				client: fetchSnapshot(func(_ context.Context, req delivery.Request) (delivery.Response, error) {
					require.True(t, withdrawn, "withdraw known ownership before fetching")
					require.Nil(t, req.LastApplied, "do not acknowledge an unusable snapshot")
					return delivery.Response{}, outage
				}),
			}
			var p deliveryProgress
			err = s.poll(t.Context(), &p, func(_ context.Context, state *agent.State, claim func() error) error {
				require.Nil(t, state)
				require.Nil(t, claim)
				withdrawn = true
				return nil
			})
			require.ErrorIs(t, err, outage)
			cached, err := store.load(node)
			require.NoError(t, err)
			require.Equal(t, checkpointContents{ownershipKnown: true}, cached)
		})
	}
}
