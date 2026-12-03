// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

//go:build !linux

package procfshook

import "time"

// deliver needs Linux mounts and openat2; anywhere else the hook only skips,
// so the binary still builds for local development.
func deliver(_ ociState, _ Options, _ time.Time, _ *settle) (Outcome, string) {
	return OutcomeSkipped, "the procfs hook runs only on Linux"
}
