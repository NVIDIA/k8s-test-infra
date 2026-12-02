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

func TestDeliveryReservationBootstrapsNoOwnerReceipt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		receiptOnly bool
	}{
		{name: "fresh directory"},
		{name: "crash after writing the receipt", receiptOnly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			require.NoError(t, os.Chmod(dir, 0o700))
			if tc.receiptOnly {
				require.NoError(t, os.WriteFile(filepath.Join(dir, checkpointName), []byte(noOwnerCheckpoint), 0o600))
			}

			occupied := errors.New("occupied host assets")
			lock, err := ReserveDeliveryHostAssets(dir, func() error { return occupied })
			require.ErrorIs(t, err, occupied, "a receipt alone does not prove exclusivity")
			require.Nil(t, lock)
			require.NoFileExists(t, filepath.Join(dir, hostAssetReservation))

			lock, err = ReserveDeliveryHostAssets(dir, func() error { return nil })
			require.NoError(t, err)
			require.NoError(t, lock.Close())
			store := deliveryCheckpoint{dir: dir, authority: "https://control-plane.example"}
			cached, err := store.load(delivery.NodeIdentity{})
			require.NoError(t, err)
			require.Equal(t, checkpointContents{ownershipKnown: true}, cached)

			lock, err = ReserveDeliveryHostAssets(dir, func() error {
				t.Fatal("an established reservation must not recheck vacancy")
				return nil
			})
			require.NoError(t, err)
			require.NoError(t, lock.Close())
		})
	}
}

func TestColdPollRejectsLostOrContradictoryReservedReceipt(t *testing.T) {
	t.Parallel()
	const authority = "https://control-plane.example"
	assigned := testAssignedSnapshot(t)
	assignedJSON, err := json.Marshal(assigned)
	require.NoError(t, err)
	tombstoneJSON, err := json.Marshal(delivery.Response{
		APIVersion: delivery.APIVersion, Node: assigned.Node, State: delivery.Unassigned,
		Cursor: delivery.Cursor{AssignmentRevision: assigned.AssignmentRevision + 1},
	})
	require.NoError(t, err)
	ownerlessAssignment := &checkpointDocument{Version: checkpointVersion, Authority: authority, Snapshot: assignedJSON}
	ownerlessWithdrawal := &checkpointDocument{Version: checkpointVersion, Authority: authority, Intent: tombstoneJSON}
	for _, tc := range []struct {
		name, authority, uid, want string
		replacement                *checkpointDocument
	}{
		{"missing receipt", authority, assigned.Node.NodeUID, "reserved delivery checkpoint is missing", nil},
		{"ownerless assignment", authority, assigned.Node.NodeUID, "assigned checkpoint has no delivery owner", ownerlessAssignment},
		{"ownerless assignment from other authority", "https://other.example", assigned.Node.NodeUID, "assigned checkpoint has no delivery owner", ownerlessAssignment},
		{"ownerless assignment from replaced Node", authority, "replacement", "assigned checkpoint has no delivery owner", ownerlessAssignment},
		{"ownerless withdrawal intent", authority, assigned.Node.NodeUID, "withdrawal intent has no delivery owner", ownerlessWithdrawal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			require.NoError(t, os.Chmod(dir, 0o700))
			lock, err := ReserveDeliveryHostAssets(dir, func() error { return nil })
			require.NoError(t, err)
			store := deliveryCheckpoint{dir: dir, authority: authority}
			require.NoError(t, store.save(assigned))
			require.NoError(t, lock.Close())

			path := filepath.Join(dir, checkpointName)
			var corrupted []byte
			if tc.replacement == nil {
				require.NoError(t, os.Remove(path))
				lock, err = ReserveDeliveryHostAssets(dir, func() error {
					t.Fatal("receipt loss must not reopen bootstrap")
					return nil
				})
				require.ErrorContains(t, err, tc.want)
				require.Nil(t, lock)
			} else {
				corrupted, err = json.Marshal(tc.replacement)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(path, corrupted, 0o600))
			}

			store.authority = tc.authority
			s := ControlPlaneSource{
				name: assigned.Node.NodeName, store: store,
				lookup: func(context.Context, string) (string, error) { return tc.uid, nil },
				client: fetchSnapshot(func(context.Context, delivery.Request) (delivery.Response, error) {
					t.Fatal("unknown ownership must block fetch")
					return delivery.Response{}, nil
				}),
			}
			var p deliveryProgress
			err = s.poll(t.Context(), &p, func(context.Context, *agent.State, func() error) error {
				t.Fatal("unknown ownership must not authorize host mutation")
				return nil
			})
			require.ErrorContains(t, err, "verify delivery checkpoint ownership")
			require.ErrorContains(t, err, tc.want)
			require.Equal(t, deliveryProgress{}, p)
			if corrupted == nil {
				require.NoFileExists(t, path)
			} else {
				data, err := os.ReadFile(path)
				require.NoError(t, err)
				require.Equal(t, corrupted, data)
			}
		})
	}
}
