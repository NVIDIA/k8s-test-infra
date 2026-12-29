// Copyright (c) 2026, NVIDIA CORPORATION.  All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package mockctl

// Resetting overrides as a single operation, for callers that have no command
// dispatcher to hang it off. nvml-mock-ctl reaches Doc.Reset through its generic
// load-mutate-validate-write flow; the mock NVML library serves
// `nvidia-smi --gpu-reset` from a CGo callback with no such flow around it, and
// the node agent clears the file before any of that exists or, in standalone
// mode, when the profile changes under it.
//
// The two differ in what "reset" means. ResetDevice clears one device's bucket
// and rewrites the document, so a concurrent injection on another device
// survives. ResetOverrides removes the document outright. That is correct at
// process start, where nothing has been injected yet and a document left
// corrupt by a killed writer must not be parsed, and when the profile changes,
// since every override names a GPU of the old profile by its index.

import (
	"fmt"
	"os"
	"strconv"
)

// ResetDevice returns one device to its healthy baseline by removing its
// override bucket, taking the same flock as every other writer of this file so a
// concurrent injection cannot interleave with the reset.
//
// The exception is a mode nvmlDeviceSetEccMode or nvmlDeviceSetGpuOperationMode
// left pending. A GPU reset is what makes a pending mode current on hardware, so
// the reset writes it back as both modes instead of dropping it with the
// injected state.
//
// The index is deliberately not a Target: a Target can say "all", and the shared
// `all:` bucket is not resettable per device. Doc.Reset leaves that bucket alone
// for a device target (so state injected with `--gpu all` survives, and needs
// `Doc.Reset(Target{All: true})` to clear), and a caller resetting a single GPU
// must not be able to ask for something this cannot honour.
//
// A device with nothing injected is reset without touching the file at all — no
// write and no lock. That is not just an optimisation: resetting a healthy device
// is the common case, and skipping the write keeps it working where the overrides
// are not writable. Only a reset that genuinely has state to clear can fail.
func ResetDevice(path string, index int) error {
	if path == "" {
		// No config, so no injected state to clear: the device is already at its
		// baseline and the reset has nothing to do.
		return nil
	}
	if has, err := deviceHasOverrides(path, index); err != nil || !has {
		return err
	}

	unlock, err := LockOverride(path)
	if err != nil {
		return err
	}
	defer unlock()

	// Re-read under the lock: the peek above raced with any concurrent writer.
	doc, err := Load(path)
	if err != nil {
		return err
	}
	eccMode, eccPending := doc.pendingEccMode(index)
	gom, gomPending := doc.pendingGpuOperationMode(index)
	doc.Reset(Target{Index: index})
	if eccPending {
		doc.SetFields(Target{Index: index}, map[string]any{
			"ecc": map[string]any{"mode_current": eccMode, "mode_pending": eccMode},
		})
	}
	if gomPending {
		doc.SetFields(Target{Index: index}, map[string]any{
			"gpu_operation_mode": map[string]any{"current": gom, "pending": gom},
		})
	}
	return WriteAtomic(path, doc)
}

// pendingEccMode reports the ECC mode SetEccModePending recorded for device
// index. Only the device's own bucket is read: it is the one SetEccModePending
// writes, and the only one a per-device reset rewrites.
func (d *Doc) pendingEccMode(index int) (string, bool) {
	ecc, _ := d.Devices[strconv.Itoa(index)]["ecc"].(map[string]any)
	mode, ok := ecc["mode_pending"].(string)
	return mode, ok
}

// pendingGpuOperationMode reports the GPU operation mode
// SetGpuOperationModePending recorded for device index, read from the same
// bucket for the same reason as pendingEccMode.
func (d *Doc) pendingGpuOperationMode(index int) (string, bool) {
	gom, _ := d.Devices[strconv.Itoa(index)]["gpu_operation_mode"].(map[string]any)
	mode, ok := gom["pending"].(string)
	return mode, ok
}

// deviceHasOverrides reports whether the document carries a bucket for the
// device. A missing or empty file is not an error: it means nothing was injected.
func deviceHasOverrides(path string, index int) (bool, error) {
	doc, err := Load(path)
	if err != nil {
		return false, err
	}
	_, ok := doc.Devices[strconv.Itoa(index)]
	return ok, nil
}

// ResetOverrides removes the override document so simulated state falls back to
// the pristine profile. It takes the same lock as WriteAtomic's callers because
// the allocation watcher publishes on its own interval and would otherwise
// re-create the file mid-removal. A missing file is already the desired state.
func ResetOverrides(path string) error {
	unlock, err := LockOverride(path)
	if err != nil {
		return fmt.Errorf("lock %s: %w", path, err)
	}
	defer unlock()

	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove %s: %w", path, err)
	}
	return nil
}
