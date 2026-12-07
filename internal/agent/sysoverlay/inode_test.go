// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package sysoverlay

import (
	"os"
	"syscall"
)

func inodeOf(info os.FileInfo) uint64 {
	return info.Sys().(*syscall.Stat_t).Ino
}
