// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package nri

import "github.com/NVIDIA/k8s-test-infra/internal/nri/inject"

const (
	defaultSocketPath = "/var/run/nri/nri.sock"
	// defaultPluginName is the identity containerd registers this plugin under;
	// it names the socket the runtime creates and is not the binary's name.
	defaultPluginName = "mokka-nri-plugin"
	// defaultPluginIndex orders this plugin against the others the runtime has
	// registered. Later indices adjust a container after earlier ones.
	defaultPluginIndex = "10"
)

// Config is what the plugin needs to register with the runtime, plus the
// injection decision it applies to every container it is asked about.
type Config struct {
	SocketPath      string
	PluginName      string
	PluginIndex     string
	AgentStagedURL  string
	StagingLockPath string
	// AgentRDMAPlaceholdersURL is the node agent's RDMA placeholder
	// endpoint, on the pod's loopback (package rdmadev); empty asks for
	// none.
	AgentRDMAPlaceholdersURL string
	// MemoryNodes maps simulated kubelet memory affinity onto kernel-allowed nodes.
	// Empty preserves ordinary runtime memory binding.
	MemoryNodes string
	// StalePortsPath is where the plugin lists the running containers that
	// need a restart to see their re-created ports, for the node agent; empty
	// lists none.
	StalePortsPath string
	Inject         inject.Config
	// InvalidHostSysPodSelectors names the configured host /sys pod
	// selectors that were ignored; nil when there are none. NewPlugin shows
	// it as a /readyz component that never fails the probe.
	InvalidHostSysPodSelectors error
}

// DefaultConfig returns the registration identity used when no flag overrides
// it. The chart sets --plugin-name from nri.pluginName, so only a standalone
// run registers under defaultPluginName.
func DefaultConfig() Config {
	return Config{
		SocketPath:  defaultSocketPath,
		PluginName:  defaultPluginName,
		PluginIndex: defaultPluginIndex,
		Inject:      inject.DefaultConfig(),
	}
}
