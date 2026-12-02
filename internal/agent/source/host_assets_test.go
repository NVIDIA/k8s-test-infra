// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package source

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/delivery"
)

func TestDeliveryReservationRejectsLegacyClaim(t *testing.T) {
	t.Parallel()
	path := t.TempDir()
	require.NoError(t, os.Chmod(path, 0o700))
	store := deliveryCheckpoint{dir: path, authority: "https://delivery.example.com"}
	node := delivery.NodeIdentity{NodeName: "worker", NodeUID: "uid-a"}
	// The old process persisted the initial claim then exited before staging.
	require.NoError(t, store.record(&node, nil, nil))

	vacancyChecked := false
	lock, err := ReserveDeliveryHostAssets(path, func() error {
		vacancyChecked = true
		return nil
	})
	require.ErrorContains(t, err, "checkpoint has no host asset reservation")
	require.Nil(t, lock)
	require.False(t, vacancyChecked)
	require.NoFileExists(t, filepath.Join(path, hostAssetReservation))
	cached, err := store.load(node)
	require.NoError(t, err)
	require.True(t, cached.owned, "do not erase the old claim or use it for cold cleanup")
	require.Nil(t, cached.snapshot)
}

func TestDeliveryReservationSurvivesFirstClaimAndExcludesConcurrentAgent(t *testing.T) {
	t.Parallel()
	path := t.TempDir()
	require.NoError(t, os.Chmod(path, 0o700))
	checks := 0
	checkVacant := func() error {
		checks++
		return nil
	}
	lock, err := ReserveDeliveryHostAssets(path, checkVacant)
	require.NoError(t, err)
	require.Equal(t, 1, checks)

	other, err := ReserveDeliveryHostAssets(path, checkVacant)
	require.ErrorContains(t, err, "only one agent may use it")
	require.Nil(t, other)
	store := deliveryCheckpoint{dir: path, authority: "https://delivery.example.com"}
	node := delivery.NodeIdentity{NodeName: "worker", NodeUID: "uid-a"}
	require.NoError(t, store.record(&node, nil, nil))
	require.NoError(t, lock.Close())

	lock, err = ReserveDeliveryHostAssets(path, checkVacant)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lock.Close()) })
	require.Equal(t, 1, checks, "a reserved deployment can recover its own partial publication")
	cached, err := store.load(node)
	require.NoError(t, err)
	require.True(t, cached.ownershipKnown)
	require.True(t, cached.owned)
	require.Nil(t, cached.snapshot)
	require.Nil(t, cached.intent)
}

func TestDeliveryReservationRejectsSymlinkMarker(t *testing.T) {
	t.Parallel()
	path := t.TempDir()
	require.NoError(t, os.Chmod(path, 0o700))
	target := filepath.Join(path, "unrelated")
	require.NoError(t, os.WriteFile(target, nil, 0o600))
	require.NoError(t, os.Symlink(target, filepath.Join(path, hostAssetReservation)))
	lock, err := ReserveDeliveryHostAssets(path, func() error { return nil })
	require.ErrorContains(t, err, "invalid host asset reservation")
	require.Nil(t, lock)
}
