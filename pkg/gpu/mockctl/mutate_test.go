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

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/pkg/gpu/mocknvml/engine"
)

// TestMutateSerializesConcurrentWriters is why Mutate holds the lock across the
// whole read-modify-write: nvml-mock-ctl and the fault API write one document,
// and two unserialized writers would each load the same base, so one update
// would be lost.
func TestMutateSerializesConcurrentWriters(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "overrides.yaml")

	// Released together rather than as they are spawned, so the writers really
	// contend instead of happening to serialize behind the loop.
	start := make(chan struct{})
	var ready, wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		ready.Add(1)
		wg.Go(func() {
			ready.Done()
			<-start
			errs[i] = Mutate(path, &engine.DeviceConfig{}, Target{Index: i},
				func(doc *Doc, target Target, _ *engine.DeviceConfig) error {
					return doc.Fail(target, engine.FailureModeLost, 0, 0)
				})
		})
	}
	ready.Wait()
	close(start)
	wg.Wait()
	for i, err := range errs {
		require.NoError(t, err, "writer %d", i)
	}

	doc, err := Load(path)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"0", "1", "2", "3", "4", "5", "6", "7"},
		slices.Collect(maps.Keys(doc.Devices)), "a missing index means one writer's update was lost")
}

// TestMutateLeavesFileOnApplyError pins that a change its mutation refuses is
// never published, and comes back as the caller's own error: tagged as an I/O
// failure, it would change the exit code nvml-mock-ctl reports.
func TestMutateLeavesFileOnApplyError(t *testing.T) {
	t.Parallel()
	path := writeOverridesFile(t, "version: 1\ndevices:\n  \"0\":\n    performance_state: P0\n")
	before, err := os.ReadFile(path)
	require.NoError(t, err)

	errBoom := errors.New("boom")
	err = Mutate(path, &engine.DeviceConfig{}, Target{Index: 0},
		func(doc *Doc, target Target, _ *engine.DeviceConfig) error {
			doc.SetFields(target, PStatePatch(8)) // what a write despite the error would publish
			return errBoom
		})

	require.ErrorIs(t, err, errBoom)
	require.EqualError(t, err, "boom", "an apply error must come back unchanged")
	require.NotErrorIs(t, err, ErrOverrideIO)
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, before, after, "a refused change must not rewrite the document")
}

// TestMutateRejectsInvalidDoc pins that the document is validated before it is
// published, so a bad value fails the writer instead of reaching a consumer.
func TestMutateRejectsInvalidDoc(t *testing.T) {
	t.Parallel()
	path := writeOverridesFile(t, "version: 1\ndevices:\n  \"0\":\n    performance_state: P0\n")
	before, err := os.ReadFile(path)
	require.NoError(t, err)

	err = Mutate(path, &engine.DeviceConfig{}, Target{Index: 0},
		func(doc *Doc, target Target, _ *engine.DeviceConfig) error {
			doc.SetFields(target, map[string]any{"temperature": "hot"})
			return nil
		})

	require.EqualError(t, err,
		`invalid config override: device 0: decoding merged config: json: unknown field "temperature"`)
	require.NotErrorIs(t, err, ErrOverrideIO)
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, before, after, "a rejected document must not be published")
}

// TestMutateTagsIOErrors pins the split nvml-mock-ctl's exit code rests on: a
// document that cannot be locked, loaded or written is an infrastructure
// failure, told apart from a refused change by ErrOverrideIO, and its message
// keeps the text the CLI has always printed.
func TestMutateTagsIOErrors(t *testing.T) {
	t.Parallel()
	keep := func(*Doc, Target, *engine.DeviceConfig) error { return nil }

	t.Run("lock: the parent is a regular file", func(t *testing.T) {
		t.Parallel()
		parent := filepath.Join(t.TempDir(), "not-a-dir")
		require.NoError(t, os.WriteFile(parent, nil, 0o600))

		err := Mutate(filepath.Join(parent, "overrides.yaml"), &engine.DeviceConfig{}, Target{Index: 0}, keep)

		require.ErrorIs(t, err, ErrOverrideIO)
		require.EqualError(t, err, "lock: mkdir "+parent+": not a directory")
	})

	t.Run("load: the document is a directory", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "overrides.yaml")
		require.NoError(t, os.Mkdir(path, 0o755))

		err := Mutate(path, &engine.DeviceConfig{}, Target{Index: 0}, keep)

		require.ErrorIs(t, err, ErrOverrideIO)
		require.EqualError(t, err, "load: read "+path+": is a directory")
	})

	// Once the lock and the load have succeeded, the write fails only when the
	// directory goes away underneath it, so the mutation replaces it with a file.
	t.Run("write: the directory is replaced by a file", func(t *testing.T) {
		t.Parallel()
		dir := filepath.Join(t.TempDir(), "config")

		err := Mutate(filepath.Join(dir, "overrides.yaml"), &engine.DeviceConfig{}, Target{Index: 0},
			func(*Doc, Target, *engine.DeviceConfig) error {
				if err := os.RemoveAll(dir); err != nil {
					return err
				}
				return os.WriteFile(dir, nil, 0o600)
			})

		require.ErrorIs(t, err, ErrOverrideIO)
		require.EqualError(t, err, "write: mkdir "+dir+": not a directory")
	})
}

// TestMutateRefusesAnEmptyPath pins that an empty path is refused before the
// document is touched. Locking it would create .lock in the working directory,
// which is / for a systemd service, and only the final rename would fail, as an
// I/O error that names neither.
func TestMutateRefusesAnEmptyPath(t *testing.T) {
	// Not parallel: the test changes the working directory.
	t.Chdir(t.TempDir())

	applied := false
	err := Mutate("", &engine.DeviceConfig{}, Target{Index: 0},
		func(*Doc, Target, *engine.DeviceConfig) error {
			applied = true
			return nil
		})

	require.EqualError(t, err, "no override document configured")
	require.NotErrorIs(t, err, ErrOverrideIO)
	require.False(t, applied, "a mutation must not run against a document without a path")
	left, err := os.ReadDir(".")
	require.NoError(t, err)
	require.Empty(t, left, "an empty path must leave nothing in the working directory")
}

// TestNVMLSettersTagIOErrors pins that the NVML setters run Mutate's locked
// cycle rather than a copy of it: a document they cannot lock or read fails the
// same way, tagged ErrOverrideIO, with the failed step in front of the cause.
func TestNVMLSettersTagIOErrors(t *testing.T) {
	t.Parallel()

	t.Run("lock: the parent is a regular file", func(t *testing.T) {
		t.Parallel()
		parent := filepath.Join(t.TempDir(), "not-a-dir")
		require.NoError(t, os.WriteFile(parent, nil, 0o600))

		err := SetPersistenceMode(filepath.Join(parent, "overrides.yaml"), 0, true)

		require.ErrorIs(t, err, ErrOverrideIO)
		require.EqualError(t, err, "lock: mkdir "+parent+": not a directory")
	})

	t.Run("load: the document is a directory", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "overrides.yaml")
		require.NoError(t, os.Mkdir(path, 0o755))

		err := SetPersistenceMode(path, 0, true)

		require.ErrorIs(t, err, ErrOverrideIO)
		require.EqualError(t, err, "load: read "+path+": is a directory")
	})
}

// TestLoadConfigNumDevices pins the device count a target's bounds check uses:
// the count the running engine serves, which system.num_devices overrides.
func TestLoadConfigNumDevices(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		profile string
		want    int
	}{
		{
			name: "the device list sets the count",
			profile: `version: "1.0"
system:
  driver_version: "550.163.01"
devices:
  - index: 0
  - index: 1
  - index: 2
  - index: 3
`,
			want: 4,
		},
		{
			name: "system.num_devices wins over the device list",
			profile: `version: "1.0"
system:
  driver_version: "550.163.01"
  num_devices: 2
devices:
  - index: 0
  - index: 1
  - index: 2
  - index: 3
`,
			want: 2,
		},
		{
			name: "no device list means the engine default of eight",
			profile: `version: "1.0"
system:
  driver_version: "550.163.01"
`,
			want: 8,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "config.yaml")
			require.NoError(t, os.WriteFile(path, []byte(tc.profile), 0o600))

			cfg, err := LoadConfig(path)

			require.NoError(t, err)
			require.Equal(t, tc.want, cfg.NumDevices)
		})
	}
}
