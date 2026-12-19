// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/urfave/cli/v3"

	"github.com/NVIDIA/k8s-test-infra/internal/nic/faults"
	"github.com/NVIDIA/k8s-test-infra/internal/nicsysfs"
	"github.com/NVIDIA/k8s-test-infra/internal/syslayer"
)

func nicCharDevCommand() *cli.Command {
	return &cli.Command{
		Name:  "chardev",
		Usage: "remove an RDMA device's character devices (its umad, issm and uverbs class entries), or bring them back",
		Description: "The device and its ports stay up, as on a node where ib_umad or ib_uverbs didn't register the\n" +
			"device. Selected containers stop seeing the entries in /sys/class/infiniband_mad and\n" +
			"/sys/class/infiniband_verbs, by listing and by name. A class the node's kernel has keeps its entries;\n" +
			"/readyz nic-faults says so.",
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "device", Usage: "RDMA device, such as mlx5_0", Required: true},
			&cli.BoolFlag{Name: "clear", Usage: "bring the character devices back"},
		},
		Action: func(_ context.Context, cmd *cli.Command) error {
			device, restore := cmd.String("device"), cmd.Bool("clear")
			root := nicRoot(cmd)
			return editFaults(cmd, func(doc *faults.Doc) (bool, string, error) {
				if restore {
					return doc.ClearCharDevicesMissing(device), device + " character devices back", nil
				}
				if err := charDevicesRendered(root, device); err != nil {
					return false, "", err
				}
				changed := !doc.CharDevicesMissing(device)
				doc.SetCharDevicesMissing(device)
				return changed, device + " character devices missing", nil
			})
		},
	}
}

// charDevicesRendered checks that the node renders character devices for
// device, so a typo fails the command rather than becoming a fault that
// never applies.
func charDevicesRendered(root, device string) error {
	if !validEntryName(device) {
		return fmt.Errorf("%q is not an RDMA device name", device)
	}
	entries, err := nicsysfs.RenderedCharDevices(root, device)
	if err != nil {
		return failf("read the node's character devices: %v", err)
	}
	if len(entries) == 0 {
		return fmt.Errorf("%s: no character devices among this node's simulated NICs", device)
	}
	return nil
}

// charDevicesShown says whether the merged /sys lacks every character
// device entry of device. Where it doesn't, the cause may last, as on a
// class the node's kernel has, so it names no time and points at the
// agent's /readyz, which says why.
func charDevicesShown(root string, f faults.CharDeviceFault) string {
	entries, err := nicsysfs.RenderedCharDevices(root, f.Device)
	if err != nil || len(entries) == 0 {
		return "not applied: not on this node (the node agent's /readyz nic-faults component says why)"
	}
	for _, class := range slices.Sorted(maps.Keys(entries)) {
		for _, entry := range entries[class] {
			if _, err := os.Lstat(filepath.Join(syslayer.Dir(root), class, entry)); !errors.Is(err, fs.ErrNotExist) {
				return "not applied (the node agent's /readyz nic-faults says why)"
			}
		}
	}
	return "applied"
}
