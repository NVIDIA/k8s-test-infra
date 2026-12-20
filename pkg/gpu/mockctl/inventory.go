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

import "github.com/NVIDIA/k8s-test-infra/pkg/gpu/mocknvml/engine"

// GPU is one GPU of the profile, under each name ResolveTarget accepts for
// it. A serial the profile does not declare is empty, and so is the bus ID of
// a GPU the engine serves at no address.
type GPU struct {
	Index  int    `json:"index"`
	UUID   string `json:"uuid"`
	Serial string `json:"serial,omitempty"`
	BDF    string `json:"bdf,omitempty"`
}

// Inventory lists the GPUs of cfg, one entry per index in [0, cfg.NumDevices),
// under the values that a UUID, serial: or bdf: target is matched against. The
// UUID and serial are the profile's, verbatim, so a GPU whose profile declares
// no uuid cannot be named by one. The bus ID is the one the engine serves the
// GPU at: see servedBusID. Without a profile only the indices are known, and a
// nil cfg has no GPUs.
func Inventory(cfg *engine.Config) []GPU {
	if cfg == nil {
		return nil
	}
	gpus := make([]GPU, 0, max(cfg.NumDevices, 0))
	for i := range cfg.NumDevices {
		gpu := GPU{Index: i, UUID: cfg.GetDeviceUUID(i), BDF: servedBusID(cfg, i)}
		if dev := cfg.GetDeviceConfig(i); dev != nil {
			gpu.Serial = dev.Serial
		}
		gpus = append(gpus, gpu)
	}
	return gpus
}

// servedBusID is the PCI bus ID the engine serves GPU index at: the profile's
// pci.bus_id, verbatim, or for a GPU that declares none the address it
// inherits from the base mock. That keeps the inventory and bdf: on the name
// nvidia-smi shows for the GPU. Without a profile there is none.
func servedBusID(cfg *engine.Config, index int) string {
	if cfg.YAMLConfig == nil {
		return ""
	}
	if busID := cfg.GetDevicePCIBusID(index); busID != "" {
		return busID
	}
	return engine.BaseDevicePCIBusID(index)
}
