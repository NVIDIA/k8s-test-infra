//go:build e2e

// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Package assets embeds the Kubernetes manifests the scenarios need, so the
// harness binary is cwd-independent (removes a local/CI drift source). Kind
// cluster configs used to be embedded here too but are no longer used — the
// external owner (Tilt / `make cluster-create`) provisions the cluster.
package assets

import (
	_ "embed"
	"os"
)

// DevicePluginManifest is the embedded device-plugin manifest used by the standalone scenario.
//
//go:embed device-plugin-mock.yaml
var DevicePluginManifest []byte

// DevicePluginMIGManifest is the embedded device-plugin manifest for the MIG
// scenario: the same DaemonSet configured with --mig-strategy=single.
//
//go:embed device-plugin-mock-mig.yaml
var DevicePluginMIGManifest []byte

// NRIGpuAgentManifest is the embedded NRI plugin manifest that injects nvml-mock.
//
//go:embed nri-gpu-agent.yaml
var NRIGpuAgentManifest []byte

// WriteTemp writes content to a temp file with the given pattern and returns
// the path. Used for `helm install -f <values>` which needs a file path.
func WriteTemp(pattern string, content []byte) (string, error) {
	f, err := os.CreateTemp("", pattern)
	if err != nil {
		return "", err
	}
	if _, err := f.Write(content); err != nil {
		_ = f.Close()
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	return f.Name(), nil
}

// NUMAValues enables the two-zone fixture's real kubelet managers.
//
//go:embed numa-values.yaml
var NUMAValues []byte

// NUMANFDValues deploys the real topology updater without container injection.
//
//go:embed numa-nfd-values.yaml
var NUMANFDValues []byte

// DranetValues are the values the gpu-nic scenario installs dranet's
// released chart with: the merged /sys for its pods, on Mokka's nodes.
//
//go:embed dranet-values.yaml
var DranetValues []byte

// FakeHostNICsScript lays a generated sysfs tree of ConnectX NICs over a Kind
// node's /sys, for the host-nics scenario.
//
//go:embed fake-host-nics.sh
var FakeHostNICsScript []byte
