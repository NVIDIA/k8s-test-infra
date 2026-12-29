// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package nicsysfs

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/NVIDIA/k8s-test-infra/internal/syslayer"
)

// CharDeviceClasses are the classes of an RDMA device's character devices,
// relative to a sysfs root: ib_umad's umadN and issmN, ib_uverbs' uverbsN.
// Each entry names its RDMA device in its ibdev file.
var CharDeviceClasses = []string{syslayer.ClassInfinibandMADRelPath, syslayer.ClassInfinibandVerbsRelPath}

// CharDeviceOf is the RDMA device a character device's class entry names in
// its ibdev, following a verbs class link; ok is false for an entry without
// one, such as a class's abi_version.
func CharDeviceOf(entry string) (device string, ok bool) {
	b, err := os.ReadFile(filepath.Join(entry, "ibdev"))
	if err != nil {
		return "", false
	}
	device = strings.TrimSpace(string(b))
	return device, device != ""
}

// RenderedCharDevices are the class entries of device's character devices
// in the rendered tree below root, by class relative to sys/. A class the
// tree doesn't render has none.
func RenderedCharDevices(root, device string) (map[string][]string, error) {
	found := map[string][]string{}
	var errs []error
	for _, class := range CharDeviceClasses {
		dir := filepath.Join(root, "sys", class)
		entries, err := os.ReadDir(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("read the rendered %s: %w", class, err))
			continue
		}
		for _, e := range entries {
			if e.Type().IsRegular() {
				continue
			}
			if dev, ok := CharDeviceOf(filepath.Join(dir, e.Name())); ok && dev == device {
				found[class] = append(found[class], e.Name())
			}
		}
	}
	return found, errors.Join(errs...)
}
