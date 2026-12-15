// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package source

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

const hostAssetReservation = "exclusive-host-assets-v1"

// ReserveDeliveryHostAssets checks a new deployment before it may use delivery
// receipts to mutate host assets. The returned directory lock must be held
// through reconciliation AND agent teardown. Only the dedicated deployment
// may write these assets, even while unassigned; this lock serializes agents
// sharing this directory, not file-mode agents or external writers.
func ReserveDeliveryHostAssets(path string, checkVacant func() error) (_ *os.File, err error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("delivery checkpoint directory must be absolute")
	}
	dir, err := (deliveryCheckpoint{dir: path}).openDir()
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, dir.Close())
		}
	}()

	fd := int(dir.Fd())
	var info unix.Stat_t
	if err := unix.Fstat(fd, &info); err != nil {
		return nil, fmt.Errorf("stat delivery checkpoint directory: %w", err)
	}
	if int(info.Uid) != os.Geteuid() {
		return nil, errors.New("delivery checkpoint directory must be owned by the agent")
	}
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return nil, fmt.Errorf("lock delivery checkpoint directory (only one agent may use it): %w", err)
	}
	if err := ensureHostAssetReservation(dir, checkVacant); err != nil {
		return nil, fmt.Errorf("reserve exclusive delivery host assets: %w", err)
	}
	if err := dir.Sync(); err != nil {
		return nil, fmt.Errorf("sync host asset reservation directory: %w", err)
	}
	return dir, nil
}

func ensureHostAssetReservation(dir *os.File, checkVacant func() error) error {
	fd := int(dir.Fd())
	var info unix.Stat_t
	err := unix.Fstatat(fd, hostAssetReservation, &info, unix.AT_SYMLINK_NOFOLLOW)
	switch {
	case err == nil:
		if !validHostAssetReservation(info) {
			return errors.New("invalid host asset reservation")
		}
		_, err := readCheckpoint(dir)
		return err
	case !errors.Is(err, unix.ENOENT):
		return fmt.Errorf("inspect host asset reservation: %w", err)
	}

	// An interrupted bootstrap can leave only the empty no-owner receipt.
	// Never adopt other receipts without a reservation, and repeat the host
	// vacancy check even when that empty receipt already exists.
	if err := checkUnreservedCheckpoint(dir); err != nil {
		return err
	}
	if err := checkVacant(); err != nil {
		return err
	}

	// Make the receipt durable before publishing the reservation. A visible
	// reservation without a receipt can never be a normal bootstrap state.
	if err := promoteCheckpoint(dir, []byte(noOwnerCheckpoint)); err != nil {
		return err
	}
	markerFD, err := unix.Openat(fd, hostAssetReservation, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return fmt.Errorf("create host asset reservation: %w", err)
	}
	marker := os.NewFile(uintptr(markerFD), hostAssetReservation)
	return errors.Join(marker.Sync(), marker.Close())
}

func checkUnreservedCheckpoint(dir *os.File) error {
	data, err := readCheckpoint(dir)
	if err == nil && !bytes.Equal(data, []byte(noOwnerCheckpoint)) {
		return errors.New("existing delivery checkpoint has no host asset reservation; resolve host state offline before starting delivery")
	}
	if errors.Is(err, errCheckpointAbsent) {
		return nil
	}
	return err
}

func validHostAssetReservation(info unix.Stat_t) bool {
	return info.Mode == unix.S_IFREG|0o600 && info.Size == 0 && info.Nlink == 1 && int(info.Uid) == os.Geteuid()
}
