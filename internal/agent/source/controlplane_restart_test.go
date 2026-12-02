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

func TestPollRestartRestoresBaselineWithAssignmentIntent(t *testing.T) {
	t.Parallel()
	baseline := testAssignedSnapshot(t)
	high, intermediate := baseline, baseline
	high.RackDeliveryGeneration += 2
	intermediate.RackDeliveryGeneration++
	store := restartCheckpoint(t, baseline)
	outage := errors.New("delivery endpoint unavailable")
	partial := errors.New("stage failed after mutating the host")
	offered := high
	var fetchErr error
	var cursors []delivery.Cursor
	fetch := func(_ context.Context, req delivery.Request) (delivery.Response, error) {
		require.NotNil(t, req.LastApplied)
		cursors = append(cursors, *req.LastApplied)
		return offered, fetchErr
	}
	var mutations []int64
	stageErr := partial
	apply := func(_ context.Context, state *agent.State, authorize func() error) error {
		require.NotNil(t, state)
		require.NoError(t, authorize())
		gen := state.RackDeliveryGeneration
		mutations = append(mutations, gen)
		if gen == high.RackDeliveryGeneration {
			return stageErr
		}
		return nil
	}
	s := restartSource(baseline.Node, store, fetch)
	require.ErrorIs(t, s.poll(t.Context(), &deliveryProgress{}, apply), partial)
	cached, err := store.load(baseline.Node)
	require.NoError(t, err)
	require.Equal(t, checkpointContents{ownershipKnown: true, owned: true, snapshot: &baseline, intent: &high}, cached)

	// Only the disk record survives. Do not retry the incomplete high
	// assignment from disk or report it as applied while delivery is offline.
	s = restartSource(baseline.Node, store, fetch)
	var p deliveryProgress
	fetchErr = outage
	mutations = nil
	require.ErrorIs(t, s.poll(t.Context(), &p, apply), outage)
	require.Equal(t, []int64{baseline.RackDeliveryGeneration}, mutations)
	cached, err = store.load(baseline.Node)
	require.NoError(t, err)
	require.Equal(t, checkpointContents{ownershipKnown: true, owned: true, snapshot: &baseline, intent: &high}, cached)

	offered, fetchErr = intermediate, nil
	require.ErrorContains(t, s.poll(t.Context(), &p, apply), "regresses the last-applied cursor")
	require.Equal(t, []int64{baseline.RackDeliveryGeneration}, mutations)

	offered, stageErr = high, nil
	require.NoError(t, s.poll(t.Context(), &p, apply))
	require.NoError(t, s.poll(t.Context(), &p, apply))
	require.Equal(t, []int64{baseline.RackDeliveryGeneration, high.RackDeliveryGeneration}, mutations)
	require.Equal(t, []delivery.Cursor{baseline.Cursor, baseline.Cursor, baseline.Cursor, baseline.Cursor, high.Cursor}, cursors)
	cached, err = store.load(baseline.Node)
	require.NoError(t, err)
	require.Equal(t, checkpointContents{ownershipKnown: true, owned: true, snapshot: &high}, cached)
}

func TestPollRestartResumesWithdrawalWithoutReopeningAssignment(t *testing.T) {
	t.Parallel()
	baseline := testAssignedSnapshot(t)
	tombstone := delivery.Response{APIVersion: delivery.APIVersion, Node: baseline.Node,
		Cursor: delivery.Cursor{AssignmentRevision: baseline.AssignmentRevision + 1}, State: delivery.Unassigned}
	store := restartCheckpoint(t, baseline)
	interrupted := errors.New("withdrawal interrupted after closing publication")
	published := false
	s := restartSource(baseline.Node, store, func(_ context.Context, req delivery.Request) (delivery.Response, error) {
		require.Equal(t, &baseline.Cursor, req.LastApplied)
		return tombstone, nil
	})
	require.ErrorIs(t, s.poll(t.Context(), &deliveryProgress{}, func(_ context.Context, state *agent.State, authorize func() error) error {
		require.NoError(t, authorize())
		if state != nil {
			published = true
			return nil
		}
		cached, err := store.load(baseline.Node)
		require.NoError(t, err)
		require.Equal(t, checkpointContents{ownershipKnown: true, owned: true, snapshot: &baseline, intent: &tombstone}, cached)
		require.True(t, published)
		published = false
		return interrupted
	}), interrupted)

	outage := errors.New("delivery endpoint unavailable")
	fetches, withdrawals := 0, 0
	s = restartSource(baseline.Node, store, func(_ context.Context, req delivery.Request) (delivery.Response, error) {
		fetches++
		require.Equal(t, 2, withdrawals)
		require.Equal(t, &tombstone.Cursor, req.LastApplied)
		cached, err := store.load(baseline.Node)
		require.NoError(t, err)
		require.Equal(t, checkpointContents{ownershipKnown: true, snapshot: &tombstone}, cached, "persist the completed withdrawal before fetching")
		return delivery.Response{}, outage
	})
	var p deliveryProgress
	cleanupErr := interrupted
	apply := func(_ context.Context, state *agent.State, authorize func() error) error {
		require.Nil(t, state, "an authorized withdrawal must suppress the baseline replay")
		require.NoError(t, authorize())
		require.False(t, published)
		withdrawals++
		return cleanupErr
	}
	require.ErrorIs(t, s.poll(t.Context(), &p, apply), interrupted)
	require.Equal(t, 1, withdrawals, "resume withdrawal on the first poll after restart")
	require.Zero(t, fetches, "finish withdrawing before contacting delivery")
	cached, err := store.load(baseline.Node)
	require.NoError(t, err)
	require.Equal(t, checkpointContents{ownershipKnown: true, owned: true, snapshot: &baseline, intent: &tombstone}, cached)

	cleanupErr = nil
	require.ErrorIs(t, s.poll(t.Context(), &p, apply), outage)
	require.Equal(t, 1, fetches)

	// Even a newer rack generation from the old assignment cannot reopen it.
	intermediate := baseline
	intermediate.RackDeliveryGeneration++
	s.client = fetchSnapshot(func(_ context.Context, req delivery.Request) (delivery.Response, error) {
		return intermediate, intermediate.Validate(req)
	})
	require.ErrorContains(t, s.poll(t.Context(), &p, apply), "regresses the last-applied cursor")
}

func restartCheckpoint(t *testing.T, baseline delivery.Response) deliveryCheckpoint {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o700))
	store := deliveryCheckpoint{dir: dir, authority: "https://control-plane.example"}
	require.NoError(t, store.save(baseline))
	return store
}

func restartSource(node delivery.NodeIdentity, store deliveryCheckpoint, fetch fetchSnapshot) ControlPlaneSource {
	return ControlPlaneSource{
		name: node.NodeName, store: store, client: fetch,
		lookup: func(context.Context, string) (string, error) { return node.NodeUID, nil },
	}
}
