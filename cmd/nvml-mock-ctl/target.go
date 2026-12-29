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

package main

import (
	"errors"
	"fmt"
	"strings"

	"github.com/urfave/cli/v3"

	"github.com/NVIDIA/k8s-test-infra/pkg/gpu/mockctl"
	"github.com/NVIDIA/k8s-test-infra/pkg/gpu/mocknvml/engine"
)

// gpuFlag declares the device selector every mutating command needs.
//
// Required only rejects an absent flag, not an empty one, and mutate reads an
// empty target as the shared "all" bucket — so without the validator a
// mistyped `--gpu ""` would quietly mutate every device on the node.
func gpuFlag() cli.Flag {
	return &cli.StringFlag{
		Name:     "gpu",
		Usage:    "target device: an index, 'all', a GPU UUID, serial:<serial> or bdf:<bus id>",
		Required: true,
		Validator: func(spec string) error {
			if strings.TrimSpace(spec) == "" {
				return errors.New("--gpu needs a target: an index, 'all', a GPU UUID, serial:<serial> or bdf:<bus id>")
			}
			return nil
		},
	}
}

// optionalGPUFlag is gpuFlag for reset, where omitting the target clears every
// bucket rather than being a usage error.
func optionalGPUFlag() cli.Flag {
	return &cli.StringFlag{
		Name:  "gpu",
		Usage: "target device: an index, 'all', a GPU UUID, serial:<serial> or bdf:<bus id> (default: every device)",
	}
}

// configOverridePath and configPath keep the CLI's "set but empty means unset"
// rule: an exported-and-empty MOCK_NVML_OVERRIDES or MOCK_NVML_CONFIG must fall
// back to the default rather than resolve to the empty path.
func configOverridePath(cmd *cli.Command) string {
	return pathOr(cmd.String("file"), defaultConfigOverride)
}

func configPath(cmd *cli.Command) string {
	return pathOr(cmd.String("config"), defaultConfig)
}

func pathOr(path, def string) string {
	if path == "" {
		return def
	}
	return path
}

// mutate is the read-modify-write every mutating command shares. It resolves
// the target and leaves the locked cycle to mockctl.Mutate, which validates the
// whole resulting document, not just the patch, so a bad value in any bucket
// fails the command instead of reaching a consumer process.
func mutate(cmd *cli.Command, apply mockctl.Mutation) error {
	path := configOverridePath(cmd)
	cfg := loadConfig(cmd)
	base := mockctl.DeviceDefaults(cfg)

	spec := cmd.String("gpu")
	target := mockctl.Target{All: true} // no --gpu (reset only) means everything
	if spec != "" {
		var err error
		if target, err = mockctl.ResolveTarget(spec, cfg); err != nil {
			return err
		}
	}

	if err := mockctl.Mutate(path, base, target, apply); err != nil {
		if errors.Is(err, mockctl.ErrOverrideIO) {
			return failf("%v", err)
		}
		return err
	}

	fprintf(cmd.Root().Writer, "ok: %s applied to %s\n", cmd.Name, gpuLabel(spec))
	return nil
}

// applyPatch is mutate for a command whose patch depends on the pristine
// profile: it validates the patch against the device schema before merging it
// into the target bucket.
func applyPatch(cmd *cli.Command, build func(base *engine.DeviceConfig) map[string]any) error {
	return mutate(cmd, func(doc *mockctl.Doc, target mockctl.Target, base *engine.DeviceConfig) error {
		patch := build(base)
		if err := mockctl.Validate(base, patch); err != nil {
			return fmt.Errorf("invalid: %w", err)
		}
		doc.SetFields(target, patch)
		return nil
	})
}

// setPatch is applyPatch for a patch the command already holds.
func setPatch(cmd *cli.Command, patch map[string]any) error {
	return applyPatch(cmd, func(*engine.DeviceConfig) map[string]any { return patch })
}

// loadConfig loads the pristine profile so `--gpu` can resolve UUIDs, serials
// and bus IDs, and the bounds check knows the GPUs served (see
// mockctl.LoadConfig). A load failure is non-fatal (an index or all still
// works, unchecked, while UUID, serial: and bdf: targets fail) but is surfaced
// as a warning instead of being swallowed silently.
func loadConfig(cmd *cli.Command) *engine.Config {
	path := configPath(cmd)
	cfg, err := mockctl.LoadConfig(path)
	if err != nil {
		fprintf(cmd.Root().ErrWriter,
			"warning: could not load config %q: %v; UUID, serial: and bdf: targets cannot resolve, and --gpu indexes go unchecked\n",
			path, err)
		return nil
	}
	return cfg
}

func gpuLabel(spec string) string {
	if spec == "" {
		return "all"
	}
	return spec
}
