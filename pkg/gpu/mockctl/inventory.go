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
// it. A serial or bus ID the profile does not declare is empty.
type GPU struct {
	Index  int    `json:"index"`
	UUID   string `json:"uuid"`
	Serial string `json:"serial,omitempty"`
	BDF    string `json:"bdf,omitempty"`
}

// Inventory lists the GPUs of cfg, one entry per index in [0, cfg.NumDevices).
// The UUID, serial and bus ID are the profile's, verbatim: the values that a
// UUID, serial: or bdf: target is matched against. Without a profile only the
// indices are known, and a nil cfg has no GPUs.
func Inventory(cfg *engine.Config) []GPU {
	if cfg == nil {
		return nil
	}
	gpus := make([]GPU, 0, max(cfg.NumDevices, 0))
	for i := range cfg.NumDevices {
		gpu := GPU{Index: i, UUID: cfg.GetDeviceUUID(i), BDF: cfg.GetDevicePCIBusID(i)}
		if dev := cfg.GetDeviceConfig(i); dev != nil {
			gpu.Serial = dev.Serial
		}
		gpus = append(gpus, gpu)
	}
	return gpus
}
