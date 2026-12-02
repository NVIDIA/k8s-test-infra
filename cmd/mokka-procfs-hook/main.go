// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Command mokka-procfs-hook is the OCI createContainer hook that mounts the
// node agent's staged /proc/driver over a selected container's own. The NRI
// plugin injects it; runc runs it with the container's state on stdin. It
// always exits 0. See internal/procfshook.
package main

import (
	"os"

	"github.com/NVIDIA/k8s-test-infra/internal/procfshook"
)

func main() {
	procfshook.Main(os.Args[1:], os.Stdin, os.Stderr, os.Exit)
}
