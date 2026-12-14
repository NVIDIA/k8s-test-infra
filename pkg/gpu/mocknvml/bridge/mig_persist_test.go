// Copyright (c) 2026, NVIDIA CORPORATION.  All rights reserved.
// SPDX-License-Identifier: Apache-2.0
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

package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unsafe"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/pkg/gpu/mockctl"
	"github.com/NVIDIA/k8s-test-infra/pkg/gpu/mocknvml/engine"
)

// migOffConfig is one MIG-capable board with MIG switched off, the state
// `nvidia-smi -mig 1` is pointed at.
const migOffConfig = `version: "1.0"
system:
  driver_version: "550.163.01"
device_defaults:
  name: "NVIDIA A100-SXM4-40GB"
  architecture: "ampere"
  mig:
    mode_current: "disabled"
    mode_pending: "disabled"
    max_gpu_instances: 7
    # A board is MIG-capable by declaring its profile table. Only the row
    # these tests partition with is declared; the full A100 table lives in the
    # chart's a100 profile.
    supported_profiles:
      - name: "1g.5gb"
        nvml_profile: "1_SLICE"
        profile_id: 19
        instances: 7
        memory_mb: 4864
        multiprocessors: 14
        copy_engines: 1
        placements:
          - {start: 0, size: 1}
          - {start: 1, size: 1}
          - {start: 2, size: 1}
          - {start: 3, size: 1}
          - {start: 4, size: 1}
          - {start: 5, size: 1}
          - {start: 6, size: 1}
        compute_instances:
          - nvml_profile: "1_SLICE"
            slices: 1
            instances: 1
            multiprocessors: 14
            shared_copy_engines: 1
devices:
  - index: 0
    uuid: "GPU-12345678-1234-1234-1234-123456780000"
`

// migDeclaredConfig is the same board partitioned by its profile rather than
// at runtime, which is the layout a delta writer has to learn before it can
// edit it.
const migDeclaredConfig = `version: "1.0"
system:
  driver_version: "550.163.01"
device_defaults:
  name: "NVIDIA A100-SXM4-40GB"
  architecture: "ampere"
  mig:
    mode_current: "enabled"
    mode_pending: "enabled"
    max_gpu_instances: 7
    supported_profiles:
      - name: "1g.5gb"
        nvml_profile: "1_SLICE"
        profile_id: 19
        instances: 7
        memory_mb: 4864
        multiprocessors: 14
        copy_engines: 1
        placements:
          - {start: 0, size: 1}
          - {start: 1, size: 1}
          - {start: 2, size: 1}
          - {start: 3, size: 1}
          - {start: 4, size: 1}
          - {start: 5, size: 1}
          - {start: 6, size: 1}
        compute_instances:
          - nvml_profile: "1_SLICE"
            slices: 1
            instances: 1
            multiprocessors: 14
            shared_copy_engines: 1
    gpu_instances:
      - profile: "1g.5gb"
        count: 3
devices:
  - index: 0
    uuid: "GPU-12345678-1234-1234-1234-123456780000"
`

// bootMIGEngine starts the engine on the given config with its override
// document at overrides, and hands back the handle for device 0. The engine is
// a process-global singleton, so tests using it cannot run in parallel.
func bootMIGEngine(t *testing.T, config, overrides string) unsafe.Pointer {
	t.Helper()
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(configPath, []byte(config), 0o600))
	t.Setenv("MOCK_NVML_CONFIG", configPath)
	t.Setenv("MOCK_NVML_OVERRIDES", overrides)
	engine.ResetForTesting()
	t.Cleanup(engine.ResetForTesting)
	e := engine.GetEngine()
	require.Equal(t, nvml.SUCCESS, e.Init())
	t.Cleanup(func() { require.Equal(t, nvml.SUCCESS, e.Shutdown()) })

	handle, ret := e.DeviceGetHandleByIndex(0)
	require.Equal(t, nvml.SUCCESS, ret)
	return handle
}

// recordedMIG reads back what the document says about device 0's MIG state,
// through the same merge the engine applies, so a test cannot pass on a block
// the engine would reject.
func recordedMIG(t *testing.T, overrides string) *engine.MIGConfig {
	t.Helper()
	doc, err := mockctl.Load(overrides)
	require.NoError(t, err)
	require.Contains(t, doc.Devices, "0", "no overrides recorded for device 0")
	cfg, err := engine.MergeDeviceConfig(&engine.DeviceConfig{}, doc.Devices["0"])
	require.NoError(t, err)
	require.NotNil(t, cfg.MIG, "no mig block recorded for device 0")
	return cfg.MIG
}

// recordedInstances is the explicit layout the document carries, which is what
// a later process rebuilds the board from.
func recordedInstances(t *testing.T, overrides string) []engine.MIGGPUInstanceRecord {
	t.Helper()
	mig := recordedMIG(t, overrides)
	require.NotNil(t, mig.Instances, "no explicit layout recorded")
	return *mig.Instances
}

func recordedIDs(records []engine.MIGGPUInstanceRecord) []uint32 {
	ids := make([]uint32, 0, len(records))
	for _, rec := range records {
		ids = append(ids, rec.ID)
	}
	return ids
}

// The whole point: every mutation NVML can make has to be in the document by
// the time the call returns, because the process that made it is about to
// exit and take its engine with it.
func TestMIGMutations_AreRecordedAsTheyHappen(t *testing.T) {
	overrides := filepath.Join(t.TempDir(), "overrides.yaml")
	device := bootMIGEngine(t, migOffConfig, overrides)

	ret, _ := migSetMode(device, nvml.DEVICE_MIG_ENABLE)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, "enabled", recordedMIG(t, overrides).ModeCurrent)

	gi, ret := migCreateGpuInstance(device, nvml.GPU_INSTANCE_PROFILE_1_SLICE, nil)
	require.Equal(t, nvml.SUCCESS, ret)
	giInfo, _, ret := engine.GetEngine().GpuInstanceGetInfo(gi)
	require.Equal(t, nvml.SUCCESS, ret)

	records := recordedInstances(t, overrides)
	require.Equal(t, []uint32{giInfo.Id}, recordedIDs(records))
	require.NotNil(t, records[0].ComputeInstances,
		"a created GPU instance has no compute instances, and the record has to say so")
	require.Empty(t, *records[0].ComputeInstances)

	ci, ret := migCreateComputeInstance(gi, nvml.COMPUTE_INSTANCE_PROFILE_1_SLICE, nil)
	require.Equal(t, nvml.SUCCESS, ret)
	ciInfo, _, _, ret := engine.GetEngine().ComputeInstanceGetInfo(ci)
	require.Equal(t, nvml.SUCCESS, ret)
	records = recordedInstances(t, overrides)
	require.Len(t, records, 1)
	require.Equal(t, []engine.MIGComputeInstanceRecord{{ID: ciInfo.Id, ProfileID: new(0)}},
		*records[0].ComputeInstances)

	require.Equal(t, nvml.SUCCESS, migDestroyComputeInstance(ci))
	records = recordedInstances(t, overrides)
	require.Len(t, records, 1)
	require.Empty(t, *records[0].ComputeInstances)

	require.Equal(t, nvml.SUCCESS, migDestroyGpuInstance(gi))
	require.Empty(t, recordedInstances(t, overrides),
		"a board emptied at runtime is an empty layout, not an absent one")

	ret, _ = migSetMode(device, nvml.DEVICE_MIG_DISABLE)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, "disabled", recordedMIG(t, overrides).ModeCurrent)
}

// A board partitioned by its profile has no explicit layout in the document,
// so a destroy recorded as a bare difference would leave the survivors
// unrecorded and a later process would rebuild all three.
func TestMIGMutations_DestroyOnADeclaredBoardKeepsTheSurvivors(t *testing.T) {
	overrides := filepath.Join(t.TempDir(), "overrides.yaml")
	device := bootMIGEngine(t, migDeclaredConfig, overrides)

	e := engine.GetEngine()
	dev := e.LookupConfigurableDevice(device)
	require.NotNil(t, dev)
	before := dev.MIGLayoutRecords()
	require.Len(t, before, 3, "the profile declares three instances")

	handles, ret := e.DeviceGetGpuInstances(device, nvml.GPU_INSTANCE_PROFILE_1_SLICE)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Len(t, handles, 3)

	// A declared instance comes up holding a compute instance, and NVML will
	// not destroy a GPU instance until that is gone.
	cis, ret := e.GpuInstanceGetComputeInstances(handles[1], nvml.COMPUTE_INSTANCE_PROFILE_1_SLICE)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Len(t, cis, 1)
	require.Equal(t, nvml.SUCCESS, migDestroyComputeInstance(cis[0]))
	require.Equal(t, nvml.SUCCESS, migDestroyGpuInstance(handles[1]))

	require.Equal(t, []uint32{before[0].ID, before[2].ID}, recordedIDs(recordedInstances(t, overrides)),
		"the survivors have to be recorded, not just the instance that went away")
}

// With nowhere to record it, a mutation has to be refused rather than applied
// in this process alone: the engine assigns the instance id, so a mutation
// that has already happened cannot be taken back.
//
// The document is placed in a directory nothing may write to. A MIG-capable
// board is one whose profile declares a table, so the board itself cannot be
// the thing that is missing — what is missing is somewhere to record the
// change.
func TestMIGMutations_RefusedWhenThereIsNowhereToRecord(t *testing.T) {
	sealed := filepath.Join(t.TempDir(), "sealed")
	require.NoError(t, os.Mkdir(sealed, 0o500))

	device := bootMIGEngine(t, migOffConfig, filepath.Join(sealed, "overrides.yaml"))
	e := engine.GetEngine()

	modeRet, _ := migSetMode(device, nvml.DEVICE_MIG_ENABLE)
	require.Equal(t, nvml.ERROR_NO_PERMISSION, modeRet)

	dev := e.LookupConfigurableDevice(device)
	require.NotNil(t, dev)
	mode, _, ret := dev.GetMigMode()
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, nvml.DEVICE_MIG_DISABLE, mode, "a refused mutation must not have been applied")
}

// migPartitionCount counts the board's live MIG devices through a getter that
// refreshes, which is what makes a resync the document never asked for
// observable from outside the engine.
func migPartitionCount(t *testing.T, dev *engine.ConfigurableDevice) int {
	t.Helper()
	maxCount, ret := dev.GetMaxMigDeviceCount()
	require.Equal(t, nvml.SUCCESS, ret)
	count := 0
	for i := range maxCount {
		if _, ret := dev.GetMigDeviceHandleByIndex(i); ret == nvml.SUCCESS {
			count++
		}
	}
	return count
}

// Answering the caller is only half of what a failed record owes. The other
// half is the mark: the board has moved and the document has not, so neither
// the generation nor the last-applied config has anything to report, and
// without it nothing would ever reopen the reconciler — the board would stay
// ahead of the authoritative file for the life of the process.
func TestMIGPersistFailed_AnswersTheCallerAndResyncsTheBoard(t *testing.T) {
	overrides := filepath.Join(t.TempDir(), "overrides.yaml")
	device := bootMIGEngine(t, migDeclaredConfig, overrides)
	e := engine.GetEngine()
	dev := e.LookupConfigurableDevice(device)
	require.NotNil(t, dev)
	require.Equal(t, 3, migPartitionCount(t, dev), "the profile declares three instances")

	// Straight through the engine rather than through migDestroyGpuInstance,
	// so the board moves without the document hearing about it: that is the
	// state a record that failed after the engine ran leaves behind.
	handles, ret := e.DeviceGetGpuInstances(device, nvml.GPU_INSTANCE_PROFILE_1_SLICE)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Len(t, handles, 3)
	cis, ret := e.GpuInstanceGetComputeInstances(handles[1], nvml.COMPUTE_INSTANCE_PROFILE_1_SLICE)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Len(t, cis, 1)
	require.Equal(t, nvml.SUCCESS, e.ComputeInstanceDestroy(cis[0]))
	require.Equal(t, nvml.SUCCESS, e.GpuInstanceDestroy(handles[1]))
	require.Equal(t, 2, migPartitionCount(t, dev), "the board has drifted and nothing has noticed")

	require.Equal(t, nvml.ERROR_UNKNOWN,
		migPersistFailed(dev, "GPU instance destroy", errors.New("the document rejected it")))

	require.Equal(t, 3, migPartitionCount(t, dev),
		"the document is authoritative and still declares three partitions")
}

// Another process can make the GPU a vGPU host after this one last read the
// document. Turning MIG on judges that from the document under its lock, so it
// still refuses, and neither the board nor the document has MIG on.
func TestMIGSetMode_RefusedOnAHostAnotherProcessRecorded(t *testing.T) {
	config := strings.Replace(migOffConfig, "  architecture: \"ampere\"\n", `  architecture: "ampere"
  virtualization:
    mode: none
    host_vgpu_mode: sriov
    vgpu:
      types:
        - {id: 474, name: "NVIDIA A100-4C", framebuffer_mib: 4096, max_instances: 10}
`, 1)
	overrides := filepath.Join(t.TempDir(), "overrides.yaml")
	device := bootMIGEngine(t, config, overrides)
	dev := engine.GetEngine().LookupConfigurableDevice(device)
	require.NotNil(t, dev)
	// Reading the config caches the document as it stands, and the store's
	// TTL keeps this process on that view after the other process writes.
	require.False(t, dev.IsVgpuHost())

	require.NoError(t, mockctl.SetVirtualizationMode(overrides, 0, engine.VirtualizationModeHostVGPU, dev.BaseConfig()))
	require.False(t, dev.IsVgpuHost(), "this process must still see no host")

	modeRet, _ := migSetMode(device, nvml.DEVICE_MIG_ENABLE)
	require.Equal(t, nvml.ERROR_NOT_SUPPORTED, modeRet)

	mode, _, ret := dev.GetMigMode()
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, nvml.DEVICE_MIG_DISABLE, mode, "a refused mutation must not have been applied")
	doc, err := mockctl.Load(overrides)
	require.NoError(t, err)
	require.NotContains(t, doc.Devices["0"], "mig")
}
