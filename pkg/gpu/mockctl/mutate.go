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

// Mutate and the NVML setters share one locked read-modify-write. The lock is
// held from the load through the atomic write, so a concurrent writer's update
// is never lost, and the two callers cannot drift into variants of it.

import (
	"errors"
	"fmt"

	"github.com/NVIDIA/k8s-test-infra/pkg/gpu/mocknvml/engine"
)

// ErrOverrideIO marks a failure to lock, load or write the override document,
// as opposed to a change that was refused. Callers tell the two apart with
// errors.Is: nvml-mock-ctl reports them with different exit codes.
var ErrOverrideIO = errors.New("override document I/O")

// overrideIOError is an ErrOverrideIO failure. Its text is "<op>: <cause>",
// what nvml-mock-ctl has always printed for one; a second %w would append the
// sentinel's text to the message. The cause stays in the chain, so errors.Is
// still finds it.
type overrideIOError struct {
	op    string
	cause error
}

func (e *overrideIOError) Error() string { return e.op + ": " + e.cause.Error() }

func (e *overrideIOError) Unwrap() []error { return []error{ErrOverrideIO, e.cause} }

// Mutation applies one change to the override document. Mutate runs it with
// the lock held, between the load and the atomic write. base is the pristine
// device config the resulting document is validated against.
type Mutation func(doc *Doc, target Target, base *engine.DeviceConfig) error

// Mutate applies apply's change to the override document at path, under the
// lock every writer of the document takes. The document is re-read inside the
// lock, so a concurrent writer's update is never lost. The whole result is
// validated against base before it is published, not just the change, so a bad
// value in any bucket fails the caller instead of reaching a consumer process.
//
// An error from apply comes back unchanged, and nothing is written. A failure
// to lock, load or write matches ErrOverrideIO.
func Mutate(path string, base *engine.DeviceConfig, target Target, apply Mutation) error {
	return readModifyWrite(path, func(doc *Doc) error {
		if err := apply(doc, target, base); err != nil {
			return err
		}
		if err := ValidateDoc(doc, base); err != nil {
			return fmt.Errorf("invalid config override: %w", err)
		}
		return nil
	})
}

// readModifyWrite runs modify against the document at path with the lock held
// from the load through the atomic write. A modify error leaves the file
// untouched and comes back unchanged.
//
// An empty path is refused before the lock: locking it would create .lock in
// the working directory, and only the final rename would fail.
func readModifyWrite(path string, modify func(*Doc) error) error {
	if path == "" {
		return errNoOverrideDocument
	}
	unlock, err := LockOverride(path)
	if err != nil {
		return &overrideIOError{op: "lock", cause: err}
	}
	defer unlock()

	doc, err := Load(path)
	if err != nil {
		return &overrideIOError{op: "load", cause: err}
	}
	if err := modify(doc); err != nil {
		return err
	}
	if err := WriteAtomic(path, doc); err != nil {
		return &overrideIOError{op: "write", cause: err}
	}
	return nil
}

// ValidateDoc runs the schema merge for the shared bucket and every per-device
// bucket, so a bad value anywhere fails the caller.
func ValidateDoc(doc *Doc, base *engine.DeviceConfig) error {
	if doc.All != nil {
		if err := Validate(base, doc.All); err != nil {
			return fmt.Errorf("all: %w", err)
		}
	}
	for idx, patch := range doc.Devices {
		if err := Validate(base, patch); err != nil {
			return fmt.Errorf("device %s: %w", idx, err)
		}
	}
	return nil
}

// LoadConfig loads the pristine profile at path, so a target can resolve UUIDs
// and the index bounds check knows the real device count. NumDevices is
// resolved the way the engine resolves it: the device-list length, unless
// system.num_devices (which the node agent stamps from GPU_COUNT) overrides it,
// so the bounds check matches the count the running engine actually serves even
// when gpu.count differs from the profile's device list.
//
// The error is LoadYAMLConfig's, which already names the step that failed.
// Whether a profile that does not load is fatal is the caller's decision.
func LoadConfig(path string) (*engine.Config, error) {
	yc, err := engine.LoadYAMLConfig(path)
	if err != nil {
		return nil, err
	}
	numDevices := len(yc.Devices)
	if numDevices == 0 {
		numDevices = 8 // engine default when no device list is present
	}
	if yc.System.NumDevices > 0 {
		numDevices = yc.System.NumDevices // system.num_devices wins, matching the engine
	}
	return &engine.Config{YAMLConfig: yc, NumDevices: numDevices, DriverVersion: yc.System.DriverVersion}, nil
}

// DeviceDefaults returns the profile's device_defaults block, the base a change
// is validated against, or an empty config when no profile is loaded.
func DeviceDefaults(cfg *engine.Config) *engine.DeviceConfig {
	if cfg == nil || cfg.YAMLConfig == nil {
		return &engine.DeviceConfig{}
	}
	dd := cfg.YAMLConfig.DeviceDefaults
	return &dd
}
