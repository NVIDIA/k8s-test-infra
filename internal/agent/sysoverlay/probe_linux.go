// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package sysoverlay

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// probeTimeout bounds the probe's mount.
const probeTimeout = 10 * time.Second

// probeOverlay mounts what the NRI plugin would, the layer over the node's
// sysfs, and reports whether the kernel accepted it. A mount the runtime
// rejects fails the container, so the plugin emits no overlay until this
// passes.
//
// The mount runs in a child process with a mount namespace of its own, which
// Go's exec makes private, so nothing reaches the node and the mount goes
// with the child. A namespace unshared on one of the agent's own threads
// could land on its main thread, and every /proc/self lookup of the agent
// would then see it.
func probeOverlay(layer, node string) error {
	dir, err := os.MkdirTemp("", "sys-overlay-probe-")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(dir) }() // an empty directory in the agent's own /tmp

	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "mount", "-t", "overlay", "overlay", "-o", "ro,lowerdir="+layer+":"+node, dir)
	cmd.SysProcAttr = &syscall.SysProcAttr{Unshareflags: syscall.CLONE_NEWNS}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("the kernel refuses %s as an overlay lower layer: %w: %s", node, err, strings.TrimSpace(string(out)))
	}
	return nil
}
