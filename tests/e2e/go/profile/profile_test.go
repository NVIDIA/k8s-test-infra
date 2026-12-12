// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package profile

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/NVIDIA/k8s-test-infra/internal/gpuarch"
)

// profilesDir is the chart profiles directory relative to this test package
// (tests/e2e/go/profile -> repo root -> deployments/...). `go test` runs with the
// package directory as the working directory.
const profilesDir = "../../../../deployments/nvml-mock/helm/nvml-mock/profiles"

// TestDerivations cross-checks the values derived from the real chart profile
// YAML against an authoritative table. The NV# column matches the engine
// oracle constants in
// pkg/gpu/mocknvml/engine/topology_test.go:TestNodeFabric_BuiltinProfiles
// (a100 NV12; h100/gb200/gb300 NV18; vrnvl72 NV36; b200 NV0). Keeping this table in lockstep
// with that oracle is the guard that stops the chart profiles/ and engine
// configs/ copies from drifting in a way the e2e would not catch.
func TestDerivations(t *testing.T) {
	cases := []struct {
		name        string
		displayName string
		gpus        int
		hcas        int
		nv          int
		fabricMgr   bool
		hasFabric   bool
		ibEnabled   bool
		pciRoots    int
		// pciBridges is how many NVSwitches the profile puts on the node's own
		// PCIe bus, i.e. how many bridge-class entries `lspci` must list beside
		// the GPUs. Non-zero only for the HGX baseboard profiles: on NVL72 the
		// switches are in their own trays, so gb200/gb300/vrnvl72 declare
		// NVSwitches (NV18/NV36 above) and render no bridges.
		pciBridges    int
		reportsTLimit bool
		c2c           bool
		shutdownC     int
		slowdownC     int
		maxOperatingC int
		maxLinkGen    int
		// graphicsMaxMHz is clocks.graphics_max, which the mock also reports as
		// the OEM ceiling in Max Customer Boost Clocks (#712). Every value here
		// is the max_clocks/graphics_clock its board reports in
		// tests/e2e/go/assertions/nvidiasmi/testdata/hardware, so a profile
		// edited away from its capture fails here.
		graphicsMaxMHz int
	}{
		{"a100", "NVIDIA A100-SXM4-40GB", 8, 8, 12, true, false, true, 2, 6, false, false, 92, 87, 83, 4, 1410}, // NVSwitch (FabricMgr) but no ComputeDomain fabric block
		{"h100", "NVIDIA H100 80GB HBM3", 8, 8, 18, true, true, true, 2, 4, true, false, 92, 87, 83, 5, 1980},
		{"b200", "NVIDIA B200", 8, 8, 0, false, false, true, 2, 0, true, false, 95, 90, 85, 5, 1965},     // NVLink negative control, IB enabled
		{"gb200", "NVIDIA GB200", 4, 4, 18, true, true, true, 2, 0, true, true, 95, 90, 85, 5, 2062},     // one NVL72 compute tray: 2 superchips, 4 GPUs
		{"gb300", "NVIDIA GB300 NVL", 4, 4, 18, true, true, true, 4, 0, true, true, 95, 90, 85, 6, 2070}, // a host bridge per GPU, as captured
		{"l40s", "NVIDIA L40S", 8, 0, 0, false, false, false, 2, 0, true, false, 96, 93, 89, 4, 2520},    // IB + NVLink negative control
		{"t4", "NVIDIA T4", 4, 0, 0, false, false, false, 1, 0, false, false, 96, 93, 89, 3, 1590},
		{"vrnvl72", "NVIDIA Graphics Device", 4, 12, 36, true, true, true, 4, 0, true, true, 93, 88, 90, 6, 2424}, // one Vera Rubin tray: three RoCE NICs per GPU, a host bridge per GPU
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p, err := Load(profilesDir, c.name)
			require.NoError(t, err, "Load(%q)", c.name)
			// One named subtest per derivation so the test output lists every
			// check explicitly (e.g. TestDerivations/a100/ExpectedNV), instead
			// of hiding them inside a single per-profile pass/fail.
			checks := []struct {
				name string
				got  any
				want any
			}{
				{"DisplayName", p.DisplayName, c.displayName},
				{"ExpectedGPUs", p.ExpectedGPUs(), c.gpus},
				{"ExpectedHCAs", p.ExpectedHCAs(), c.hcas},
				{"ExpectedNV", p.ExpectedNV(), c.nv},
				{"FabricMgr", p.FabricMgr(), c.fabricMgr},
				{"HasFabric", p.HasFabric(), c.hasFabric},
				{"IBEnabled", p.IBEnabled(), c.ibEnabled},
				{"ExpectedPCIRoots", p.ExpectedPCIRoots(), c.pciRoots},
				{"ExpectedPCIBridges", p.ExpectedPCIBridges(), c.pciBridges},
				{"ExpectedPCIFunctions", p.ExpectedPCIFunctions(), c.gpus + c.pciBridges},
				{"ReportsTLimitTemp", p.ReportsTLimitTemp(), c.reportsTLimit},
				{"C2CEnabled", p.C2CEnabled(), c.c2c},
				{"ShutdownThresholdC", p.ShutdownThresholdC(), c.shutdownC},
				{"SlowdownThresholdC", p.SlowdownThresholdC(), c.slowdownC},
				{"MaxOperatingC", p.MaxOperatingC(), c.maxOperatingC},
				{"MaxPCIeLinkGen", p.MaxPCIeLinkGen(), c.maxLinkGen},
				{"GraphicsMaxClockMHz", p.GraphicsMaxClockMHz(), c.graphicsMaxMHz},
			}
			for _, ck := range checks {
				t.Run(ck.name, func(t *testing.T) {
					require.Equal(t, ck.want, ck.got, "%s()", ck.name)
				})
			}
		})
	}
}

// TestNegativeControlsAreIndependent pins the binding invariant that IB-disabled
// and NVLink-disabled are independent axes: b200 must report HCAs (IB enabled)
// while asserting NV0; l40s/t4 must report 0 HCAs AND NV0.
func TestNegativeControlsAreIndependent(t *testing.T) {
	b200, err := Load(profilesDir, "b200")
	require.NoError(t, err, "Load(b200)")
	require.Zero(t, b200.ExpectedNV(), "b200 ExpectedNV() want 0 (standalone, no NVSwitch)")
	require.NotZero(t, b200.ExpectedHCAs(), "b200 ExpectedHCAs() want > 0 (IB is enabled on b200)")

	for _, name := range []string{"l40s", "t4"} {
		p, err := Load(profilesDir, name)
		require.NoError(t, err, "Load(%s)", name)
		assert.Zero(t, p.ExpectedHCAs(), "%s ExpectedHCAs() want 0 (IB disabled)", name)
		assert.Zero(t, p.ExpectedNV(), "%s ExpectedNV() want 0 (no NVSwitch)", name)
	}
}

func TestHostMaxPCIeLinkGenUsesProfileSpecificValues(t *testing.T) {
	for _, tc := range []struct {
		name string
		want int
	}{
		{"a100", 0},
		{"h100", 0},
		{"l40s", 0},
		{"t4", 0},
		{"gb200", 0},
		{"gb300", 4},
		{"vrnvl72", 6},
		{"b200", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := Load(profilesDir, tc.name)
			require.NoError(t, err)
			require.Equal(t, tc.want, p.HostMaxPCIeLinkGen())
		})
	}
}

func TestPCIeGenerations(t *testing.T) {
	for _, name := range KnownProfiles {
		t.Run(name, func(t *testing.T) {
			p, err := Load(profilesDir, name)
			require.NoError(t, err, "Load(%s)", name)

			if name == "gb200" {
				assert.Equal(t, 5, p.MaxPCIeLinkGen())
				assert.Equal(t, 6, p.MaxPCIeDeviceLinkGen())
				assert.Equal(t, 5, p.CurrentPCIeLinkGen())
				return
			}

			assert.Equal(t, p.MaxPCIeLinkGen(), p.MaxPCIeDeviceLinkGen(),
				"profiles without max_device_link_gen retain the previous device maximum")
		})
	}
}

// TestSwitchesAndPCIBridgesAreIndependent pins the third axis the table above
// covers only by value: having NVSwitches and enumerating them over PCIe are
// separate facts. gb200 has the switches and no bridges because NVL72 keeps
// them in their own trays, while h100's baseboard switches are PCIe endpoints.
// An accessor that keyed bridges off the switch list would pass the table for
// a100/h100 and put four phantom bridges on every GB200 node.
func TestSwitchesAndPCIBridgesAreIndependent(t *testing.T) {
	gb200, err := Load(profilesDir, "gb200")
	require.NoError(t, err, "Load(gb200)")
	require.NotZero(t, gb200.ExpectedNV(), "gb200 ExpectedNV() want > 0 (switches are declared)")
	require.Zero(t, gb200.ExpectedPCIBridges(), "gb200 ExpectedPCIBridges() want 0 (switch trays)")
	require.Equal(t, gb200.ExpectedGPUs(), gb200.ExpectedPCIFunctions(),
		"gb200 renders its GPUs and nothing else")

	h100, err := Load(profilesDir, "h100")
	require.NoError(t, err, "Load(h100)")
	require.Equal(t, h100.ExpectedGPUs()+h100.ExpectedPCIBridges(), h100.ExpectedPCIFunctions())
}

// TestUtilizationPercentagesComeFromTheProfile pins which config keys the JPEG
// and OFA accessors read. The shipped profiles all configure 0 % for both, so a
// table over them would agree with an accessor reading the wrong key, or none
// at all — hence a fixture with distinct non-zero values (#637).
func TestUtilizationPercentagesComeFromTheProfile(t *testing.T) {
	dir := t.TempDir()
	// Load requires device_defaults.architecture, so every fixture in this
	// file declares one. Where the test is architecture-agnostic, as here, the
	// value is incidental and carries no meaning for what is being checked.
	yaml := `
device_defaults:
  name: "NVIDIA TEST-GPU"
  architecture: "hopper"
  utilization:
    gpu: 21
    memory: 22
    jpeg: 35
    ofa: 12
devices:
  - index: 0
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "fixture.yaml"), []byte(yaml), 0o600))

	p, err := Load(dir, "fixture")
	require.NoError(t, err, "Load(fixture)")
	require.Equal(t, 35, p.JPEGUtilizationPct(), "JPEGUtilizationPct() must read utilization.jpeg")
	require.Equal(t, 12, p.OFAUtilizationPct(), "OFAUtilizationPct() must read utilization.ofa")
}

// A profile with no utilization block must report 0 rather than failing to load.
func TestUtilizationPercentagesDefaultToZero(t *testing.T) {
	dir := t.TempDir()
	yaml := `
device_defaults:
  name: "NVIDIA TEST-GPU"
  architecture: "hopper"
devices:
  - index: 0
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "fixture.yaml"), []byte(yaml), 0o600))

	p, err := Load(dir, "fixture")
	require.NoError(t, err, "Load(fixture)")
	assert.Zero(t, p.JPEGUtilizationPct(), "JPEGUtilizationPct()")
	assert.Zero(t, p.OFAUtilizationPct(), "OFAUtilizationPct()")
}

// TestAll ensures every shipped profile loads cleanly.
func TestAll(t *testing.T) {
	ps, err := All(profilesDir)
	require.NoError(t, err, "All()")
	require.Len(t, ps, len(KnownProfiles), "All() returned wrong count")
}

// TestC2CIsSuperchipOnly pins C2C as a superchip axis: the link exists only
// where a CPU sits on the other end of it, which is Grace on gb200/gb300 and
// Vera on vrnvl72. Every other shipped profile must report false, including b200,
// which is Blackwell but has no host CPU on NVLink. Without this, a
// profile-derived e2e expectation could quietly become "always Enabled". See
// issue #639.
//
// Driven from KnownProfiles so a newly added profile has to declare which side
// it belongs on rather than defaulting into the untested one.
func TestC2CIsSuperchipOnly(t *testing.T) {
	superchipProfiles := map[string]bool{"gb200": true, "gb300": true, "vrnvl72": true}
	for _, name := range KnownProfiles {
		p, err := Load(profilesDir, name)
		require.NoError(t, err, "Load(%q)", name)
		require.Equal(t, superchipProfiles[name], p.C2CEnabled(),
			"%s: nvlink.c2c_enabled should be %v", name, superchipProfiles[name])
	}
}

// TestMultiNodeNVLinkProfiles pins which profiles simulate IMEX. h100 also
// declares an NVLink fabric, so a test that keyed IMEX on the fabric would run
// against a board whose NVLink never leaves the node.
func TestMultiNodeNVLinkProfiles(t *testing.T) {
	multiNode := map[string]bool{"gb200": true, "gb300": true, "vrnvl72": true}
	for _, name := range KnownProfiles {
		p, err := Load(profilesDir, name)
		require.NoError(t, err, "Load(%q)", name)
		require.Equal(t, multiNode[name], p.MultiNodeNVLink(),
			"%s: nvlink.multi_node should be %v", name, multiNode[name])
	}
}

// TestWorkloadPowerProfilesAreBlackwellOnDriver570 pins both axes the e2e
// expectation is derived from, so "lists its profiles" cannot quietly become
// "always lists them". b200 is the interesting case: Blackwell silicon, but the
// profile pins driver 560, which predates the API — so it must be declined even
// though the architecture supports the feature.
func TestWorkloadPowerProfilesAreBlackwellOnDriver570(t *testing.T) {
	wantSupported := map[string]bool{"gb200": true, "gb300": true}
	for _, name := range KnownProfiles {
		p, err := Load(profilesDir, name)
		require.NoError(t, err, "Load(%q)", name)

		require.Equal(t, wantSupported[name], p.SupportsWorkloadPowerProfiles(),
			"%s: power-profiles support should be %v (driver %d.x)",
			name, wantSupported[name], p.DriverMajor())

		profiles, declared := p.WorkloadPowerProfiles()
		if !wantSupported[name] {
			require.False(t, declared,
				"%s: declares workload profiles its driver cannot expose", name)
			continue
		}
		require.NotEmpty(t, profiles, "%s: declared the feature but lists no profile", name)
		require.Empty(t, p.RequestedWorkloadPowerProfiles(),
			"%s: every hardware capture reports no requested profile", name)

		// Ascending and unique: the ids double as bit positions in NVML's
		// 255-bit mask, so a duplicate would silently collapse.
		seen := map[int]bool{}
		for i, wp := range profiles {
			require.False(t, seen[wp.ID], "%s: duplicate profile id %d", name, wp.ID)
			seen[wp.ID] = true
			require.Less(t, wp.ID, 255, "%s: profile id %d has no bit in a 255-bit mask", name, wp.ID)
			if i > 0 {
				require.Greater(t, wp.ID, profiles[i-1].ID, "%s: profiles should ascend by id", name)
			}
		}
	}
}

// TestPowerSmoothingIsBlackwellOnDriver570 pins which shipped profiles the
// power smoothing e2e treats as supporting the feature, so the positive and
// negative specs cannot quietly swap. Every shipped profile also starts with
// smoothing off on preset 0, which is what the setter spec writes away from.
func TestPowerSmoothingIsBlackwellOnDriver570(t *testing.T) {
	wantSupported := map[string]bool{"b200": true, "gb200": true, "gb300": true, "vrnvl72": true}
	for _, name := range KnownProfiles {
		p, err := Load(profilesDir, name)
		require.NoError(t, err, "Load(%q)", name)
		require.Equal(t, wantSupported[name], p.SupportsPowerSmoothing(),
			"%s: power smoothing support should be %v (%s, driver %d.x)",
			name, wantSupported[name], p.Architecture(), p.DriverMajor())
		require.False(t, p.PowerSmoothingEnabled(), "%s: ships with power smoothing enabled", name)
		require.Zero(t, p.PowerSmoothingActiveProfile(), "%s: ships with a non-zero active preset", name)
	}
}

// TestWorkloadProfilePairsBackTheSetterAssertions checks every profile that
// supports the feature offers both pairs the `-sr` / `-cr` e2e needs. Without
// them those assertions skip silently, so a profile that lost its conflicts
// would quietly stop exercising arbitration.
func TestWorkloadProfilePairsBackTheSetterAssertions(t *testing.T) {
	for _, name := range KnownProfiles {
		p, err := Load(profilesDir, name)
		require.NoError(t, err, "Load(%q)", name)
		if !p.SupportsWorkloadPowerProfiles() {
			continue
		}

		first, second, ok := p.IndependentWorkloadProfilePair()
		require.True(t, ok, "%s: no two profiles that can be enforced together", name)
		require.NotEqual(t, first, second, "%s: independent pair is one profile twice", name)

		winner, loser, ok := p.ConflictingWorkloadProfilePair()
		require.True(t, ok, "%s: no two conflicting profiles with distinct priorities", name)

		profiles, _ := p.WorkloadPowerProfiles()
		byID := make(map[int]WorkloadPowerProfile, len(profiles))
		for _, wp := range profiles {
			byID[wp.ID] = wp
		}

		// Lower priority value wins, matching NVML's arbitration.
		require.Less(t, byID[winner].Priority, byID[loser].Priority,
			"%s: %d should outrank %d", name, winner, loser)
		require.True(t,
			slices.Contains(byID[winner].Conflicts, loser) ||
				slices.Contains(byID[loser].Conflicts, winner),
			"%s: %d and %d are not declared as conflicting", name, winner, loser)
		require.False(t,
			slices.Contains(byID[first].Conflicts, second) ||
				slices.Contains(byID[second].Conflicts, first),
			"%s: %d and %d conflict, so both cannot be enforced", name, first, second)
	}
}

// TestAddressingModeMatchesHardwareCaptures pins each profile's addressing_mode
// to the mode its captured node reports (assertions/nvidiasmi/testdata/hardware).
// The mode belongs to the host rather than the board, so nothing else in a
// profile implies it: a profile that dropped the key would quietly move the e2e
// expectation to N/A. See issue #1042.
func TestAddressingModeMatchesHardwareCaptures(t *testing.T) {
	t.Parallel()
	captured := map[string]string{
		"a100": "hmm", "h100": "hmm", "l40s": "hmm", "t4": "hmm",
		"b200":  "none",
		"gb200": "ats", "gb300": "ats", "vrnvl72": "ats",
	}
	for _, name := range KnownProfiles {
		p, err := Load(profilesDir, name)
		require.NoError(t, err, "Load(%q)", name)
		require.Equal(t, captured[name], p.AddressingMode(), "%s: device_defaults.addressing_mode", name)
	}
}

// The identity rows arrived in two drivers, and nvidia-smi renders each side of
// each gate differently, so the e2e expectation has to switch at exactly these
// versions: capabilities (EGM) in 560, addressing mode and PDI in 580.
func TestDeviceIdentityQueriesGateOnDriver(t *testing.T) {
	t.Parallel()
	for driver, want := range map[string]struct{ capabilities, identity bool }{
		"550.163.01": {false, false},
		"560.35.03":  {true, false},
		"580.65.06":  {true, true},
		"":           {false, false},
	} {
		t.Run(driver, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			yaml := "device_defaults:\n  name: \"NVIDIA TEST-GPU\"\n  architecture: \"hopper\"\n" +
				"devices:\n  - index: 0\nsystem:\n  driver_version: \"" + driver + "\"\n"
			require.NoError(t, os.WriteFile(filepath.Join(dir, "fixture.yaml"), []byte(yaml), 0o600))

			p, err := Load(dir, "fixture")
			require.NoError(t, err, "Load(fixture)")
			require.Equal(t, want.capabilities, p.ReportsCapabilities(), "ReportsCapabilities()")
			require.Equal(t, want.identity, p.ReportsAddressingModeAndPDI(), "ReportsAddressingModeAndPDI()")
		})
	}
}

// TestPlatformIdentityIsRackScaleOnly pins platform identity as a rack-scale
// axis, for the same reason as the C2C one: an e2e expectation derived from the
// profiles must keep a negative control, or "reports a location" could quietly
// become "always reports one". b200 is the interesting case — Blackwell, but a
// board in no rack. See issue #642.
func TestPlatformIdentityIsRackScaleOnly(t *testing.T) {
	rackProfiles := map[string]bool{"gb200": true, "gb300": true, "vrnvl72": true}
	for _, name := range KnownProfiles {
		p, err := Load(profilesDir, name)
		require.NoError(t, err, "Load(%q)", name)
		identity, declared := p.PlatformIdentity()
		require.Equal(t, rackProfiles[name], declared,
			"%s: device_defaults.platform should be declared=%v", name, rackProfiles[name])
		if !declared {
			require.Empty(t, identity.ModuleIDs, "%s: module ids without a platform block", name)
			continue
		}
		require.Len(t, identity.ModuleIDs, p.ExpectedGPUs(), "%s: a module id per GPU", name)
		require.NotEmpty(t, identity.ChassisSerialNumber, "%s: chassis_serial_number", name)
	}
}

// The GB200 and GB300 captures report each GPU's PDI as its fabric GUID, while
// the B200 and Vera Rubin captures report a value of their own, so only the
// Grace-Blackwell profiles may ask the e2e check to expect the PDI there.
func TestFabricGUIDIsPDIOnGraceBlackwellOnly(t *testing.T) {
	want := map[string]bool{"gb200": true, "gb300": true}
	for _, name := range KnownProfiles {
		p, err := Load(profilesDir, name)
		require.NoError(t, err, "Load(%q)", name)
		identity, _ := p.PlatformIdentity()
		require.Equal(t, want[name], identity.FabricGUIDIsPDI, "%s: gpu_fabric_guid is \"pdi\"", name)
	}
}

// The per-device module ids must survive the profile decode distinctly: they are
// the only field that tells one of a node's GPUs from another, and a decode that
// read them from device_defaults alone would hand every GPU the same one.
func TestPlatformIdentityModuleIDsAreDistinct(t *testing.T) {
	for _, name := range []string{"gb200", "gb300", "vrnvl72"} {
		t.Run(name, func(t *testing.T) {
			p, err := Load(profilesDir, name)
			require.NoError(t, err, "Load(%q)", name)
			identity, declared := p.PlatformIdentity()
			require.True(t, declared, "declares a platform block")

			seen := map[int]int{}
			for i, id := range identity.ModuleIDs {
				require.NotZero(t, id, "device %d module id", i)
				prev, dup := seen[id]
				require.False(t, dup, "device %d shares module id %d with device %d", i, id, prev)
				seen[id] = i
			}
		})
	}
}

// TestRowRemapHistogramIsAmpereAndLater pins the histogram to the same
// architecture axis nvidia-smi uses for the SRAM layout: row remapping arrived
// with Ampere, so t4 must leave remapped_rows.availability_histogram unset and
// report unsupported, while every later profile configures it. Requiring the two
// accessors to agree is what stops a profile from configuring capacity for a
// generation whose driver output has no place to report it. Driven from
// KnownProfiles so a newly added profile has to declare which side it belongs on
// (#641).
func TestRowRemapHistogramIsAmpereAndLater(t *testing.T) {
	for _, name := range KnownProfiles {
		p, err := Load(profilesDir, name)
		require.NoError(t, err, "Load(%q)", name)
		want := p.ReportsDetailedSramECC()
		require.Equal(t, want, p.ReportsRowRemapHistogram(),
			"%s (%s): remapped_rows.availability_histogram configured should be %v",
			name, p.Architecture(), want)
		if want {
			require.Positive(t, p.RowRemapHistogramBanks(),
				"%s: availability_histogram.max must be a real bank count", name)
		}
	}
}

// The SRAM layout is keyed on the architecture nvidia-smi reads, so t4 is the
// only shipped profile on the combined side. Pinning it by name as well as by
// architecture catches a profile that changes its architecture without the
// expectation following.
func TestDetailedSramECCIsAmpereAndLater(t *testing.T) {
	for _, name := range KnownProfiles {
		p, err := Load(profilesDir, name)
		require.NoError(t, err, "Load(%q)", name)
		require.Equal(t, name != "t4", p.ReportsDetailedSramECC(),
			"%s (%s): detailed SRAM ECC rendering", name, p.Architecture())
	}
}

// The two NVLink predicates answer on different axes, and pinning both per
// profile is what keeps one from collapsing into the other: the bandwidth mode
// is node-wide and answers on Hopper alone, so only h100 reports it, while the
// NVLE row needs a 580 driver and NVLink links, which a100, h100, gb200,
// gb300 and vrnvl72 declare. a100 and the superchip boards report NVLE without the bandwidth mode,
// and a100 prints NVLE yet refuses the Hopper-and-later low-power threshold.
// Driven from KnownProfiles so a newly added profile has to declare which side
// it belongs on.
func TestNvlinkDerivations(t *testing.T) {
	want := map[string]struct{ bwMode, nvle, lowPower bool }{
		"t4":      {false, false, false},
		"l40s":    {false, false, false},
		"a100":    {false, true, false},
		"h100":    {true, true, true},
		"b200":    {false, false, false},
		"gb200":   {false, true, true},
		"gb300":   {false, true, true},
		"vrnvl72": {false, true, true},
	}
	for _, name := range KnownProfiles {
		w, ok := want[name]
		require.True(t, ok, "profile %q declares no NVLink expectation", name)
		p, err := Load(profilesDir, name)
		require.NoError(t, err, "Load(%q)", name)
		require.Equal(t, w.bwMode, p.ReportsNvlinkBwMode(),
			"%s (%s): nvlink bandwidth mode", name, p.Architecture())
		require.Equal(t, w.nvle, p.ReportsNvlinkEncryption(),
			"%s (%s, driver %d.x, %d links): NVLE row",
			name, p.Architecture(), p.DriverMajor(), p.ExpectedNV())
		require.Equal(t, w.lowPower, p.ReportsNvlinkLowPowerThreshold(),
			"%s (%s, %d links): low-power threshold", name, p.Architecture(), p.ExpectedNV())
	}
}

// The bandwidth-mode expectation follows the profile's nvlink.bw_mode.scope
// alone: the architecture is deliberately contradicted here, so a derivation
// that fell back to it would fail one of the two cases.
func TestNvlinkBwModeFollowsDeclaredScope(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		arch, nvlink string
		want         bool
	}{
		"hopper without bw_mode":   {"hopper", "nvlink:\n  links_per_gpu: 18\n", false},
		"blackwell on system pair": {"blackwell", "nvlink:\n  bw_mode:\n    scope: system\n", true},
		"blackwell on device trio": {"blackwell", "nvlink:\n  bw_mode:\n    scope: device\n", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			yaml := "device_defaults:\n  name: \"NVIDIA TEST-GPU\"\n  architecture: \"" + tc.arch +
				"\"\ndevices:\n  - index: 0\n" + tc.nvlink
			require.NoError(t, os.WriteFile(filepath.Join(dir, "fixture.yaml"), []byte(yaml), 0o600))

			p, err := Load(dir, "fixture")
			require.NoError(t, err, "Load(fixture)")
			require.Equal(t, tc.want, p.ReportsNvlinkBwMode(), "ReportsNvlinkBwMode()")
		})
	}
}

// A profile with no remapped_rows block must load and report the histogram
// unsupported rather than failing.
func TestRowRemapHistogramDefaultsToUnsupported(t *testing.T) {
	dir := t.TempDir()
	yaml := `
device_defaults:
  name: "NVIDIA TEST-GPU"
  architecture: "hopper"
devices:
  - index: 0
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "fixture.yaml"), []byte(yaml), 0o600))

	p, err := Load(dir, "fixture")
	require.NoError(t, err, "Load(fixture)")
	assert.False(t, p.ReportsRowRemapHistogram(), "ReportsRowRemapHistogram()")
}

// TestExpectedPCIRootsFallsBackToOneRoot pins the assumption Load makes for a
// profile with no pcie_topology block: the pcibus simulator synthesizes one flat
// root complex (internal/agent/pcibus flatTopology), so PCISysfs must expect
// exactly one. No shipped profile omits the block, so nothing else covers this.
func TestExpectedPCIRootsFallsBackToOneRoot(t *testing.T) {
	dir := t.TempDir()
	const raw = `
device_defaults:
  name: "NVIDIA Mock GPU"
  architecture: "hopper"
devices:
  - index: 0
    pci:
      bus_id: "0000:1A:00.0"
  - index: 1
    pci:
      bus_id: "0000:1B:00.0"
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "flat.yaml"), []byte(raw), 0o600))

	p, err := Load(dir, "flat")
	require.NoError(t, err)
	require.Equal(t, 1, p.ExpectedPCIRoots(), "topology-less profile spans one synthesized root")
	require.Equal(t, 2, p.ExpectedGPUs())
	require.Equal(t, []int{0}, p.GPUNUMANodes(), "the synthesized root is NUMA node 0")
}

// A NIC is placed by the NUMA node of the GPU it pairs with and must avoid
// every PCI address the profile already declares, switches included.
func TestPCILocalityComesFromTheTopology(t *testing.T) {
	t.Parallel()
	a100, err := Load(profilesDir, "a100")
	require.NoError(t, err)

	require.Equal(t, []int{0, 1}, a100.GPUNUMANodes())
	require.Contains(t, a100.PCIAddresses(), "0000:0f:00.0", "GPU, lowercased")
	require.Contains(t, a100.PCIAddresses(), "0000:01:00.0", "NVSwitch")
}

// The agent cannot place a GPU it has no address for, and gives a GPU no
// declared root lists a root of unknown locality, so the NICs beside them
// report numa_node -1. No shipped profile hits either case.
func TestGPUNUMANodesAreUnknownWhereTheAgentCannotPlaceAGPU(t *testing.T) {
	t.Parallel()
	const header = `
device_defaults:
  name: "NVIDIA Mock GPU"
  architecture: "hopper"
`
	for name, tc := range map[string]struct {
		devices string
		want    []int
	}{
		"no bus IDs": {
			devices: `
devices:
  - index: 0
  - index: 1
`,
			want: []int{-1},
		},
		"a GPU outside the declared roots": {
			devices: `
devices:
  - index: 0
    pci:
      bus_id: "0000:1A:00.0"
  - index: 1
    pci:
      bus_id: "0000:9A:00.0"
pcie_topology:
  root_complexes:
    - numa_node: 1
      devices: ["0000:1a:00.0"]
`,
			want: []int{-1, 1},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "p.yaml"), []byte(header+tc.devices), 0o600))

			p, err := Load(dir, "p")
			require.NoError(t, err)
			require.Equal(t, tc.want, p.GPUNUMANodes())
		})
	}
}

// A RoCE profile renders one netdev per HCA under sys/class/net; an InfiniBand
// one renders none. Every shipped profile is InfiniBand, so the RoCE branch is
// only reachable through a hand-written profile.
func TestExpectedNetdevsFollowLinkLayer(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	const raw = `
device_defaults:
  name: "NVIDIA Mock GPU"
  architecture: "hopper"
devices:
  - index: 0
  - index: 1
infiniband:
  enabled: true
  link_layer: "Ethernet"
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "roce.yaml"), []byte(raw), 0o600))

	roce, err := Load(dir, "roce")
	require.NoError(t, err)
	require.Equal(t, 2, roce.ExpectedNetdevs())

	a100, err := Load(profilesDir, "a100")
	require.NoError(t, err)
	require.NotZero(t, a100.ExpectedHCAs())
	require.Zero(t, a100.ExpectedNetdevs(), "an InfiniBand profile renders no netdevs")
}

// TestProfileArchitectures pins each shipped profile to its generation. Every
// "this generation and newer" expectation in the harness keys off
// Architecture(), so a profile silently retagged would otherwise flip those
// assertions to their negative branch and still pass.
func TestProfileArchitectures(t *testing.T) {
	t.Parallel()
	want := map[string]gpuarch.Arch{
		"a100":    gpuarch.Ampere,
		"h100":    gpuarch.Hopper,
		"b200":    gpuarch.Blackwell,
		"gb200":   gpuarch.Blackwell,
		"gb300":   gpuarch.Blackwell,
		"l40s":    gpuarch.Ada,
		"t4":      gpuarch.Turing,
		"vrnvl72": gpuarch.Rubin,
	}
	for _, name := range KnownProfiles {
		p, err := Load(profilesDir, name)
		require.NoError(t, err, "Load(%q)", name)
		require.Equal(t, want[name], p.Architecture(), "%s architecture", name)
	}
}

// TestLoadRejectsUnknownArchitecture covers the strictness the harness needs
// and the engine does not: these are our own chart profiles, so an
// unrecognized spelling is a typo in the repository. Accepting it would leave
// every architecture gate answering its negative branch with the suite green.
func TestLoadRejectsUnknownArchitecture(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// The positive control shares everything with the negative one but the
	// architecture, so a failure cannot be blamed on the stub profile.
	const template = `device_defaults:
  name: "NVIDIA TEST"
  architecture: %q
devices:
  - index: 0
`
	write := func(t *testing.T, name, architecture string) {
		t.Helper()
		body := fmt.Sprintf(template, architecture)
		require.NoError(t, os.WriteFile(filepath.Join(dir, name+".yaml"), []byte(body), 0o600))
	}

	write(t, "good", "hopper")
	p, err := Load(dir, "good")
	require.NoError(t, err)
	require.Equal(t, gpuarch.Hopper, p.Architecture())

	write(t, "typo", "hopperr")
	_, err = Load(dir, "typo")
	require.ErrorContains(t, err, "hopperr")

	// An omitted key reports as an omission, not as a misspelling of "".
	write(t, "absent", "")
	_, err = Load(dir, "absent")
	require.ErrorContains(t, err, "device_defaults.architecture is empty")
}

// MIG capability is a property of the board, so it is read from
// max_gpu_instances. Inferring it from a declared layout is what once reported
// the Blackwell boards as non-MIG hardware and silently excused them from the
// MIG suite.
func TestMIGCapabilityComesFromMaxGPUInstances(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		capable bool
	}{
		{"a100", true},
		{"h100", true},
		{"b200", true},
		{"gb200", true},
		{"gb300", true},
		// The negative control: these carry no mig block at all, so a profile
		// without one must read as non-MIG rather than as a zero-valued board.
		{"l40s", false},
		{"t4", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p, err := Load(profilesDir, tc.name)
			require.NoError(t, err)
			require.Equal(t, tc.capable, p.MIGCapable())
		})
	}
}

// No shipped profile declares a partitioning: how a board is carved is a
// deployment choice, named at install through gpu.mig.gpuInstances. A profile
// that reintroduced one would go back to partitioning a board on the strength
// of which image it is, which is what this asserts against.
func TestNoProfileDeclaresAMIGLayout(t *testing.T) {
	t.Parallel()
	for _, name := range KnownProfiles {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			data, err := os.ReadFile(filepath.Join(profilesDir, name+".yaml"))
			require.NoError(t, err)
			var doc struct {
				DeviceDefaults struct {
					MIG map[string]any `json:"mig"`
				} `json:"device_defaults"`
			}
			require.NoError(t, yaml.Unmarshal(data, &doc))
			require.NotContains(t, doc.DeviceDefaults.MIG, "gpu_instances",
				"profile %s declares a MIG layout; a layout belongs in gpu.mig.gpuInstances at install", name)
		})
	}
}

// Only a profile on a 615 driver has applications clocks deprecated.
func TestApplicationsClocksDeprecated(t *testing.T) {
	t.Parallel()
	for _, name := range KnownProfiles {
		p, err := Load(profilesDir, name)
		require.NoError(t, err, "Load(%q)", name)
		require.Equal(t, name == "vrnvl72", p.ApplicationsClocksDeprecated(), name)
	}
}

func TestTLimit(t *testing.T) {
	// vrnvl72 states the T.Limit view its capture reports; the other profiles
	// leave it to the engine's derivation.
	vr, err := Load(profilesDir, "vrnvl72")
	require.NoError(t, err, "Load(vrnvl72)")
	tl, ok := vr.TLimit()
	require.True(t, ok, "vrnvl72 states thermal.tlimit")
	require.Equal(t, TLimit{ReferenceC: 88, ShutdownC: -5, SlowdownC: -2, MaxOperatingC: 0}, tl)

	gb300, err := Load(profilesDir, "gb300")
	require.NoError(t, err, "Load(gb300)")
	_, ok = gb300.TLimit()
	require.False(t, ok, "gb300 states no thermal.tlimit")

	// The margin's reference: stated on vrnvl72, the slowdown threshold where a
	// profile states none, and none before Ada.
	ref, ok := vr.TLimitReferenceC()
	require.True(t, ok)
	require.Equal(t, 88, ref)
	ref, ok = gb300.TLimitReferenceC()
	require.True(t, ok)
	require.Equal(t, gb300.SlowdownThresholdC(), ref)
	a100, err := Load(profilesDir, "a100")
	require.NoError(t, err, "Load(a100)")
	_, ok = a100.TLimitReferenceC()
	require.False(t, ok, "a100 predates the T.Limit view")
}

// A node on its NIC slots expects what its declaration resolves, whatever
// the infiniband block says.
func TestWithNICsReplacesTheInfinibandBlock(t *testing.T) {
	p, err := Load(profilesDir, "gb300")
	require.NoError(t, err)
	n := p.WithNICs(NICs{HCAs: []string{"mlx5_0", "mlx5_1"}, Ports: 2, IBPorts: 1, Netdevs: 2})
	require.Equal(t, 2, n.ExpectedHCAs())
	require.Equal(t, 2, n.ExpectedActivePorts())
	require.Equal(t, 2, n.ExpectedNetdevs())
	require.True(t, n.IBEnabled())
	require.Equal(t, []string{"mlx5_0", "mlx5_1"}, n.HCANames())
	require.Nil(t, p.HCANames(), "the profile itself is unchanged")
	require.False(t, p.WithNICs(NICs{HCAs: []string{"mlx5_0"}, Ports: 1}).IBEnabled(), "RoCE only")
}
