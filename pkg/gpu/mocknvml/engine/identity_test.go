// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package engine

import (
	"fmt"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

func loadProfile(t *testing.T, name string) *YAMLConfig {
	t.Helper()
	data, err := os.ReadFile("../../../../deployments/nvml-mock/helm/nvml-mock/profiles/" + name + ".yaml")
	require.NoError(t, err)
	var cfg YAMLConfig
	require.NoError(t, yaml.Unmarshal(data, &cfg))
	return &cfg
}

func TestApplyNodeIdentity_NodesDiffer(t *testing.T) {
	t.Parallel()

	a, b := loadProfile(t, "h100"), loadProfile(t, "h100")
	require.NoError(t, ApplyNodeIdentity(a, "worker-1", nil))
	require.NoError(t, ApplyNodeIdentity(b, "worker-2", nil))

	seen := map[string]string{}
	for node, cfg := range map[string]*YAMLConfig{"worker-1": a, "worker-2": b} {
		for _, dev := range cfg.Devices {
			require.Regexp(t, `^GPU-[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`, dev.UUID)
			owner, dup := seen[dev.UUID]
			require.False(t, dup, "%s and %s report %s", owner, node, dev.UUID)
			seen[dev.UUID] = node
		}
	}
	require.NotEqual(t, a.Devices[0].Serial, b.Devices[0].Serial)
}

func TestApplyNodeIdentity_Deterministic(t *testing.T) {
	t.Parallel()

	a, b := loadProfile(t, "gb200"), loadProfile(t, "gb200")
	require.NoError(t, ApplyNodeIdentity(a, "worker-7", nil))
	require.NoError(t, ApplyNodeIdentity(b, "worker-7", nil))
	require.Equal(t, a, b)

	// Pinned, so a change to how identities are derived is a decision, not an
	// accident: a restart, a rollout and the next release must all agree. The
	// first two GPUs of the gb200 profile are one board, so they share a serial.
	require.Equal(t, "GPU-aaf6e471-030f-53bf-8d70-d0a1365bc256", a.Devices[0].UUID)
	require.Equal(t, "GPU-08c44f86-3798-5eb5-a54d-336afd50e166", a.Devices[1].UUID)
	require.Equal(t, "1562956526781", a.Devices[0].Serial)
	require.Equal(t, "1562956526781", a.Devices[1].Serial)
}

func TestApplyNodeIdentity_KeepsProfileStructure(t *testing.T) {
	t.Parallel()

	orig, cfg := loadProfile(t, "gb200"), loadProfile(t, "gb200")
	require.NoError(t, ApplyNodeIdentity(cfg, "worker-1", nil))

	// GPUs 0 and 1 are one superchip board in the profile, and still are.
	require.Equal(t, orig.Devices[0].Serial, orig.Devices[1].Serial)
	require.Equal(t, cfg.Devices[0].Serial, cfg.Devices[1].Serial)
	require.NotEqual(t, cfg.Devices[0].Serial, cfg.Devices[2].Serial)
	require.NotEqual(t, cfg.Devices[0].UUID, cfg.Devices[1].UUID)
	require.Len(t, cfg.Devices[0].Serial, len(orig.Devices[0].Serial))
	// Without a topology the node's rack position is not known.
	require.Equal(t, orig.DeviceDefaults.Platform, cfg.DeviceDefaults.Platform)
}

func TestApplyNodeIdentity_NoNodeName(t *testing.T) {
	t.Parallel()
	require.Error(t, ApplyNodeIdentity(loadProfile(t, "h100"), "", nil))
}

func TestApplyNodeIdentity_RackPosition(t *testing.T) {
	t.Parallel()

	nodes := make([]string, 18)
	for i := range nodes {
		nodes[i] = fmt.Sprintf("n%d", i+1)
	}
	topo := &TopologyDocument{Domains: []TopologyDomain{{
		Name: "rack-1", UUID: "00000000-0000-0000-0000-000000000001",
		Cliques: []TopologyClique{{ID: 0, Nodes: nodes[:10]}, {ID: 1, Nodes: nodes[10:]}},
	}}}

	chassis := map[string]bool{}
	slots := map[uint8]bool{}
	for i, node := range nodes {
		cfg := loadProfile(t, "gb200")
		require.NoError(t, ApplyNodeIdentity(cfg, node, topo))
		p := cfg.DeviceDefaults.Platform
		require.EqualValues(t, i+1, p.TrayIndex, node)
		slots[p.SlotNumber] = true
		chassis[p.ChassisSerialNumber] = true
	}
	require.Len(t, chassis, 1, "one rack, one chassis")
	require.Len(t, slots, 18, "no two trays share a slot")

	// The gb200 profile was captured at tray 11, slot 21: that node reports
	// exactly that, and the others keep the profile's offset from it.
	cfg := loadProfile(t, "gb200")
	require.NoError(t, ApplyNodeIdentity(cfg, "n11", topo))
	require.EqualValues(t, 11, cfg.DeviceDefaults.Platform.TrayIndex)
	require.EqualValues(t, 21, cfg.DeviceDefaults.Platform.SlotNumber)
}

func TestApplyNodeIdentity_RackPositionKeepsCapturedOffset(t *testing.T) {
	t.Parallel()

	// The vrnvl72 profile is a real capture: tray 3 sits in slot 4.
	topo := &TopologyDocument{Domains: []TopologyDomain{{
		UUID: "d", Cliques: []TopologyClique{{Nodes: []string{"a", "b", "c"}}},
	}}}
	cfg := loadProfile(t, "vrnvl72")
	require.NoError(t, ApplyNodeIdentity(cfg, "c", topo))
	require.EqualValues(t, 3, cfg.DeviceDefaults.Platform.TrayIndex)
	require.EqualValues(t, 4, cfg.DeviceDefaults.Platform.SlotNumber)

	cfg = loadProfile(t, "vrnvl72")
	require.NoError(t, ApplyNodeIdentity(cfg, "a", topo))
	require.EqualValues(t, 1, cfg.DeviceDefaults.Platform.TrayIndex)
	require.EqualValues(t, 2, cfg.DeviceDefaults.Platform.SlotNumber)
}

func TestApplyNodeIdentity_NodeOutsideTopologyKeepsPosition(t *testing.T) {
	t.Parallel()

	orig, cfg := loadProfile(t, "gb200"), loadProfile(t, "gb200")
	topo := &TopologyDocument{Domains: []TopologyDomain{{UUID: "d", Cliques: []TopologyClique{{Nodes: []string{"other"}}}}}}
	require.NoError(t, ApplyNodeIdentity(cfg, "worker-1", topo))
	require.Equal(t, orig.DeviceDefaults.Platform, cfg.DeviceDefaults.Platform)
}

func TestApplyNodeIdentity_ProfileStillValid(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"a100", "h100", "b200", "gb200", "gb300", "l40s", "t4", "vrnvl72"} {
		orig, cfg := loadProfile(t, name), loadProfile(t, name)
		require.NoError(t, ApplyNodeIdentity(cfg, "worker-1", nil), name)
		// Valid is not enough: an implementation that changes nothing is valid.
		require.NotEqual(t, orig.Devices[0].UUID, cfg.Devices[0].UUID, name)
		require.NotEqual(t, orig.Devices[0].Serial, cfg.Devices[0].Serial, name)
		require.NoError(t, ValidateConfig(cfg), name)
	}
}

func TestDerivedSerial_ShortSerialKeepsLength(t *testing.T) {
	t.Parallel()
	require.Len(t, derivedSerial("n", "12345"), 5)
	require.Regexp(t, `^1234[0-9]{9}$`, derivedSerial("n", "1234567890123"))
}

func TestApplyNodeIdentity_UUIDIsAUUIDv5(t *testing.T) {
	t.Parallel()

	cfg := loadProfile(t, "h100")
	require.NoError(t, ApplyNodeIdentity(cfg, "worker-1", nil))
	// Version 5 in the third group, RFC 4122 variant in the fourth.
	require.Regexp(t, `^GPU-[0-9a-f]{8}-[0-9a-f]{4}-5[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`, cfg.Devices[0].UUID)
}

func TestApplyNodeIdentity_PerDeviceRackFields(t *testing.T) {
	t.Parallel()

	topo := &TopologyDocument{Domains: []TopologyDomain{{
		UUID: "d", Cliques: []TopologyClique{{Nodes: []string{"a", "b", "c"}}},
	}}}
	// A custom profile that locates each GPU in its devices entry: those
	// fields replace the defaults when the config is merged, so they move too.
	derive := func(node string) *YAMLConfig {
		cfg := &YAMLConfig{
			DeviceDefaults: DeviceConfig{Platform: &PlatformConfig{ChassisSerialNumber: "1822725100200", SlotNumber: 21, TrayIndex: 11}},
			Devices: []DeviceOverride{
				{Index: 0, DeviceConfig: DeviceConfig{Platform: &PlatformConfig{ModuleID: 1}}},
				{Index: 1, DeviceConfig: DeviceConfig{Platform: &PlatformConfig{ChassisSerialNumber: "9999999999999", SlotNumber: 25, TrayIndex: 15}}},
			},
		}
		require.NoError(t, ApplyNodeIdentity(cfg, node, topo))
		return cfg
	}

	a, c := derive("a"), derive("c")
	require.NotEqual(t, "9999999999999", a.Devices[1].Platform.ChassisSerialNumber)
	require.Equal(t, a.Devices[1].Platform.ChassisSerialNumber, c.Devices[1].Platform.ChassisSerialNumber, "one rack, one chassis")
	require.EqualValues(t, 1, a.Devices[1].Platform.TrayIndex)
	require.EqualValues(t, 3, c.Devices[1].Platform.TrayIndex)
	require.EqualValues(t, 11, a.Devices[1].Platform.SlotNumber, "the device keeps its own slot-minus-tray offset of 10")
	require.EqualValues(t, 13, c.Devices[1].Platform.SlotNumber)
	// A device that sets none of these fields is left to the defaults.
	require.Zero(t, c.Devices[0].Platform.SlotNumber)
	require.Zero(t, c.Devices[0].Platform.TrayIndex)
	require.EqualValues(t, 3, c.DeviceDefaults.Platform.TrayIndex)
}
