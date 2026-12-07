// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

//go:build !linux

package sysoverlay

import "errors"

func probeOverlay(_, _ string) error {
	return errors.New("overlayfs is available only on Linux")
}
