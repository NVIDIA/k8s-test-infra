// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package source

import (
	"context"
	"errors"
	"os"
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
	stored delivery.Response
	err    error
}

func (m *memoryCheckpoint) load(node delivery.NodeIdentity) (delivery.Response, error) {
	if m.stored.Node != node {
		return delivery.Response{}, os.ErrNotExist
	}
	return m.stored, nil
}

func (m *memoryCheckpoint) save(r delivery.Response) error {
	if m.err != nil {
		return m.err
	}
	m.stored = r
	return nil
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
	apply := func(_ context.Context, state *agent.State) error {
		require.Nil(t, state, "an unassigned snapshot requests withdrawal")
		count++
		return applyErr
	}
	var p deliveryProgress
	offered = delivery.Response{APIVersion: delivery.APIVersion, Node: node, Cursor: delivery.Cursor{AssignmentRevision: 8}, State: delivery.Unassigned}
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
	err := s.poll(ctx, &p, func(_ context.Context, state *agent.State) error {
		applied = append(applied, state)
		return nil
	})
	require.ErrorContains(t, err, "no longer matches")
	require.Equal(t, []*agent.State{nil}, applied, "only the identity fence may touch the host")
	require.Equal(t, uid, p.node.NodeUID)
	require.Nil(t, p.committed)
	require.Empty(t, store.stored.Node.NodeUID)
}

func TestPollRestoresOnlyVerifiedNodeAndFencesReplacement(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	node := delivery.NodeIdentity{NodeName: "worker-01", NodeUID: "node-instance-a"}
	data, err := os.ReadFile("../../sgpu/delivery/testdata/assigned-a100.json")
	require.NoError(t, err)
	saved, err := delivery.DecodeResponse(data, delivery.Request{Node: node})
	require.NoError(t, err)
	store := &memoryCheckpoint{stored: saved}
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
	apply := func(_ context.Context, state *agent.State) error {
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
