// Copyright (c) 2025, NVIDIA CORPORATION.  All rights reserved.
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

package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/NVIDIA/go-nvml/pkg/nvml/mock/dgxa100"
	mockserver "github.com/NVIDIA/go-nvml/pkg/nvml/mock/server"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

func loadConfig(t *testing.T) *Config {
	t.Helper()
	config, err := LoadConfig()
	require.NoError(t, err)
	require.NotNil(t, config, "LoadConfig returned nil")
	return config
}

func TestDefaultConfig(t *testing.T) {
	config := DefaultConfig()
	require.NotNil(t, config, "DefaultConfig returned nil")
	require.Equal(t, 8, config.NumDevices, "Expected default NumDevices 8")
	require.Equal(t, "550.163.01", config.DriverVersion, "Expected default DriverVersion 550.163.01")
}

func TestLoadConfig_Defaults(t *testing.T) {
	// Clear config cache to ensure clean state
	ClearConfigCache()

	config := loadConfig(t)
	require.NotNil(t, config, "LoadConfig returned nil")
	require.Equal(t, 8, config.NumDevices, "Expected default NumDevices 8")
	require.Equal(t, "550.163.01", config.DriverVersion, "Expected default DriverVersion")
}

func TestLoadConfig_NumDevices(t *testing.T) {
	tests := []struct {
		name     string
		envValue string
		setEnv   bool
		expected int
	}{
		{"Valid number", "4", true, 4},
		{"Zero devices", "0", true, 0},
		{"Max devices", "8", true, 8},
		{"Invalid string", "abc", true, 8}, // Should use default
		{"Negative number", "-1", true, 8}, // Should use default
		{"Empty string", "", false, 8},     // Should use default
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Clear config cache to ensure env vars take effect
			ClearConfigCache()

			if tt.setEnv {
				t.Setenv("MOCK_NVML_NUM_DEVICES", tt.envValue)
			}

			config := loadConfig(t)
			require.Equal(t, tt.expected, config.NumDevices, "Expected NumDevices %d", tt.expected)
		})
	}
}

func TestLoadConfig_DriverVersion(t *testing.T) {
	// Clear config cache to ensure env vars take effect
	ClearConfigCache()

	customVersion := "999.99.99"
	t.Setenv("MOCK_NVML_DRIVER_VERSION", customVersion)

	config := loadConfig(t)
	require.Equal(t, customVersion, config.DriverVersion, "Expected DriverVersion %s", customVersion)
}

func TestLoadConfig_AllEnvVars(t *testing.T) {
	// Clear config cache to ensure env vars take effect
	ClearConfigCache()

	t.Setenv("MOCK_NVML_NUM_DEVICES", "6")
	t.Setenv("MOCK_NVML_DRIVER_VERSION", "600.00.00")

	config := loadConfig(t)
	require.Equal(t, 6, config.NumDevices, "NumDevices not set correctly")
	require.Equal(t, "600.00.00", config.DriverVersion, "DriverVersion not set correctly")
}

func TestLoadConfig_EmptyEnvVars(t *testing.T) {
	// Clear config cache to ensure env vars take effect
	ClearConfigCache()

	t.Setenv("MOCK_NVML_NUM_DEVICES", "")
	t.Setenv("MOCK_NVML_DRIVER_VERSION", "")

	config := loadConfig(t)
	// Empty strings should result in defaults
	require.Equal(t, 8, config.NumDevices, "Expected default NumDevices 8")
	require.Equal(t, "550.163.01", config.DriverVersion, "Expected default DriverVersion")
}

func TestLoadConfig_YAMLNumDevices(t *testing.T) {
	// Create a temp config YAML with system.num_devices set
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.yaml")

	// Config has 2 devices listed but system.num_devices=4
	yamlContent := `version: "1.0"
system:
  driver_version: "550.163.01"
  num_devices: 4
device_defaults:
  name: "NVIDIA A100-SXM4-40GB"
devices:
  - index: 0
    uuid: "GPU-aaaa"
  - index: 1
    uuid: "GPU-bbbb"
`
	require.NoError(t, os.WriteFile(configPath, []byte(yamlContent), 0o644), "Failed to write config file")

	ClearConfigCache()
	t.Setenv("MOCK_NVML_CONFIG", configPath)

	config := loadConfig(t)
	require.Equal(t, 4, config.NumDevices, "Expected NumDevices=4 from system.num_devices")
}

func TestLoadConfig_YAMLNumDevicesZero(t *testing.T) {
	// When system.num_devices is 0 (or unset), fall back to device list count
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.yaml")

	yamlContent := `version: "1.0"
system:
  driver_version: "550.163.01"
device_defaults:
  name: "NVIDIA A100-SXM4-40GB"
devices:
  - index: 0
    uuid: "GPU-aaaa"
  - index: 1
    uuid: "GPU-bbbb"
  - index: 2
    uuid: "GPU-cccc"
`
	require.NoError(t, os.WriteFile(configPath, []byte(yamlContent), 0o644), "Failed to write config file")

	ClearConfigCache()
	t.Setenv("MOCK_NVML_CONFIG", configPath)

	config := loadConfig(t)
	require.Equal(t, 3, config.NumDevices, "Expected NumDevices=3 from device list")
}

func TestDiscoverConfigPath_NonLinux(t *testing.T) {
	if runtime.GOOS == "linux" {
		t.Skip("Test only applies to non-Linux platforms")
	}
	result := discoverConfigPath()
	require.Empty(t, result, "Expected empty string on non-Linux")
}

func TestDiscoverConfigPath_Linux(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Test only applies to Linux")
	}
	// On Linux without a mock .so loaded, should return empty
	result := discoverConfigPath()
	require.Empty(t, result, "Expected empty string when no libnvidia-ml.so is mapped")
}

func TestLoadConfig_AutoDiscoverFallback(t *testing.T) {
	// When MOCK_NVML_CONFIG is not set and auto-discovery fails,
	// should fall back to env vars / defaults
	ClearConfigCache()

	config := loadConfig(t)
	require.NotNil(t, config, "LoadConfig returned nil")
	require.Equal(t, 8, config.NumDevices, "Expected default NumDevices 8")
}

// withCDIConfigPath points the CDI mount fallback at a test-owned file.
func withCDIConfigPath(t *testing.T, path string) {
	t.Helper()
	previous := cdiConfigPath
	cdiConfigPath = path
	ClearConfigCache()
	t.Cleanup(func() {
		cdiConfigPath = previous
		ClearConfigCache()
	})
}

func writeTwoDeviceConfig(t *testing.T, path string) {
	t.Helper()
	const yamlContent = `version: "1.0"
system:
  driver_version: "570.00.00"
device_defaults:
  name: "NVIDIA B200"
devices:
  - index: 0
    uuid: "GPU-b200-0"
  - index: 1
    uuid: "GPU-b200-1"
`
	require.NoError(t, os.WriteFile(path, []byte(yamlContent), 0o644))
}

// A container served through the nvidia.com/gpu CDI spec gets the node's
// config directory at /etc/nvml-mock but not the spec's env (#747), and the
// library it loads sits at /usr/lib64, where maps discovery finds nothing.
// Without this fallback the pod sees the built-in A100s instead of the node's
// profile (#947).
func TestLoadConfig_FallsBackToCDIConfigPath(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	writeTwoDeviceConfig(t, configPath)
	withCDIConfigPath(t, configPath)
	t.Setenv("MOCK_NVML_CONFIG", "")

	config := loadConfig(t)
	require.NotNil(t, config.YAMLConfig, "expected the CDI-mounted profile to load")
	require.Equal(t, 2, config.NumDevices)
	require.Equal(t, "570.00.00", config.DriverVersion)
}

// withNRIConfigPath points the NRI mount fallback at a test-owned file.
func withNRIConfigPath(t *testing.T, path string) {
	t.Helper()
	previous := nriConfigPath
	nriConfigPath = path
	ClearConfigCache()
	t.Cleanup(func() {
		nriConfigPath = previous
		ClearConfigCache()
	})
}

// The NRI plugin mounts the node's overlay into a served container and names
// the config in MOCK_NVML_CONFIG, but a process whose launcher rebuilds the
// environment loses it: a Slurm job gets the env of whoever ran srun, not of
// the slurmd it runs under. The mount is still there, so the profile must
// load from it rather than the built-in A100s.
func TestLoadConfig_FallsBackToNRIConfigPath(t *testing.T) {
	withCDIConfigPath(t, filepath.Join(t.TempDir(), "absent.yaml"))
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	writeTwoDeviceConfig(t, configPath)
	withNRIConfigPath(t, configPath)
	t.Setenv("MOCK_NVML_CONFIG", "")
	t.Setenv("MOCK_NVML_OVERRIDES", "")

	config := loadConfig(t)
	require.NotNil(t, config.YAMLConfig, "expected the NRI-mounted profile to load")
	require.Equal(t, 2, config.NumDevices)
	require.Equal(t, filepath.Join(dir, "overrides.yaml"), ConfigOverridePath(),
		"overrides resolve beside the config NRI names, so resets and faults reach the job")
}

func TestLoadConfig_ExplicitConfigWinsOverCDIConfigPath(t *testing.T) {
	withCDIConfigPath(t, filepath.Join(t.TempDir(), "config.yaml"))
	writeTwoDeviceConfig(t, cdiConfigPath)

	explicit := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(explicit, []byte(`version: "1.0"
system:
  driver_version: "550.163.01"
devices:
  - index: 0
    uuid: "GPU-explicit"
`), 0o644))
	t.Setenv("MOCK_NVML_CONFIG", explicit)

	config := loadConfig(t)
	require.Equal(t, 1, config.NumDevices)
	require.Equal(t, "550.163.01", config.DriverVersion)
}

// GPU reset writes through ConfigOverridePath, so it must resolve beside the
// same config LoadConfig read, or a reset clears a file no reader consults.
func TestConfigOverridePath_FollowsCDIConfigPath(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	writeTwoDeviceConfig(t, configPath)
	withCDIConfigPath(t, configPath)
	t.Setenv("MOCK_NVML_CONFIG", "")
	t.Setenv("MOCK_NVML_OVERRIDES", "")

	require.Equal(t, filepath.Join(dir, "overrides.yaml"), ConfigOverridePath())
}

func TestLoadConfig_MissingCDIConfigPathUsesDefaults(t *testing.T) {
	withCDIConfigPath(t, filepath.Join(t.TempDir(), "absent", "config.yaml"))
	t.Setenv("MOCK_NVML_CONFIG", "")

	config := loadConfig(t)
	require.Nil(t, config.YAMLConfig)
	require.Equal(t, 8, config.NumDevices)
}

// isolateConfigLookup points the CDI and NRI fallbacks at files that do not
// exist, so a resolved-path test cannot pick up a host mount.
func isolateConfigLookup(t *testing.T) {
	t.Helper()
	withCDIConfigPath(t, filepath.Join(t.TempDir(), "absent-cdi.yaml"))
	withNRIConfigPath(t, filepath.Join(t.TempDir(), "absent-nri.yaml"))
	t.Setenv("MOCK_NVML_CONFIG", "")
}

func writeInvalidYAML(t *testing.T, path string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte("version: \"1.0\"\nsystem:\n  driver_version: [\n"), 0o644))
}

func writeCollidingBDFConfig(t *testing.T, path, gpuBusID string) {
	t.Helper()
	content := fmt.Sprintf(`version: "1.0"
system:
  driver_version: "580.65.06"
devices:
  - index: 0
    uuid: "GPU-collide-0"
    pci:
      bus_id: %q
nvlink:
  switches:
    - bdf: "0000:c1:00.0"
`, gpuBusID)
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
}

// A resolved profile that cannot be loaded must not become the built-in
// 8-GPU default: a consumer that only checks nvidia-smi's exit status would
// otherwise report success on the wrong hardware (#1624).
func TestEngineInit_FailsWhenResolvedConfigCannotLoad(t *testing.T) {
	shippedGB200 := filepath.Join("..", "configs", "mock-nvml-config-gb200.yaml")

	for _, tc := range []struct {
		name  string
		setup func(t *testing.T)
	}{
		{
			name: "explicit path does not exist",
			setup: func(t *testing.T) {
				t.Setenv("MOCK_NVML_CONFIG", filepath.Join(t.TempDir(), "nope.yaml"))
			},
		},
		{
			name: "explicit path is invalid YAML",
			setup: func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "bad.yaml")
				writeInvalidYAML(t, path)
				t.Setenv("MOCK_NVML_CONFIG", path)
			},
		},
		{
			name: "explicit path fails validation",
			setup: func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "collide.yaml")
				writeCollidingBDFConfig(t, path, "0000:c1:00.0")
				t.Setenv("MOCK_NVML_CONFIG", path)
			},
		},
		{
			name: "eight-digit domain collision fails validation",
			setup: func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "collide-8digit.yaml")
				writeCollidingBDFConfig(t, path, "00000000:c1:00.0")
				t.Setenv("MOCK_NVML_CONFIG", path)
			},
		},
		{
			name: "CDI mount exists but is invalid",
			setup: func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "config.yaml")
				writeInvalidYAML(t, path)
				withCDIConfigPath(t, path)
			},
		},
		{
			name: "NRI mount exists but is invalid",
			setup: func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "config.yaml")
				writeInvalidYAML(t, path)
				withNRIConfigPath(t, path)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateConfigLookup(t)
			tc.setup(t)
			ClearConfigCache()

			e := NewEngine(nil)
			require.NotEqual(t, nvml.SUCCESS, e.Init(),
				"nvmlInit must fail when a resolved profile cannot be loaded")
		})
	}

	t.Run("no config path uses defaults", func(t *testing.T) {
		isolateConfigLookup(t)
		ClearConfigCache()

		e := NewEngine(nil)
		require.Equal(t, nvml.SUCCESS, e.Init())
		t.Cleanup(func() { require.Equal(t, nvml.SUCCESS, e.Shutdown()) })
		require.Equal(t, 8, e.config.NumDevices)
		require.Equal(t, "550.163.01", e.config.DriverVersion)
		require.Nil(t, e.config.YAMLConfig)
	})

	t.Run("shipped profile loads", func(t *testing.T) {
		isolateConfigLookup(t)
		t.Setenv("MOCK_NVML_CONFIG", shippedGB200)
		ClearConfigCache()

		e := NewEngine(nil)
		require.Equal(t, nvml.SUCCESS, e.Init())
		t.Cleanup(func() { require.Equal(t, nvml.SUCCESS, e.Shutdown()) })
		require.NotNil(t, e.config.YAMLConfig)
		require.Equal(t, 4, e.config.NumDevices)
		require.Equal(t, "580.65.06", e.config.DriverVersion)
	})
}

// Per-device processes, decoded from real YAML through the inline-embedded
// DeviceConfig and merged: covers override (d0), explicit-clear (d1), inherit (d2).
func TestYAMLConfig_PerDeviceProcesses(t *testing.T) {
	const y = `
device_defaults:
  processes:
    - {pid: 1, type: "C"}
devices:
  - index: 0
    processes:
      - {pid: 4242, type: "C", sm_util: 75}
  - index: 1
    processes: []
`
	var yc YAMLConfig
	require.NoError(t, yaml.Unmarshal([]byte(y), &yc), "yaml decode")
	c := &Config{YAMLConfig: &yc}

	d0 := c.GetDeviceConfig(0)
	require.Len(t, d0.Processes, 1, "device 0 (override) len")
	require.Equal(t, uint32(4242), d0.Processes[0].PID, "device 0 (override) PID")
	require.Equal(t, uint32(75), d0.Processes[0].SmUtil, "device 0 (override) SmUtil")

	d1 := c.GetDeviceConfig(1) // processes: [] clears the default
	require.Empty(t, d1.Processes, "device 1 (explicit clear)")

	d2 := c.GetDeviceConfig(2) // no override -> inherit
	require.Len(t, d2.Processes, 1, "device 2 (inherit) len")
	require.Equal(t, uint32(1), d2.Processes[0].PID, "device 2 (inherit) PID")
}

// Per-device memory limits merge per cgroup over the defaults, and a null entry
// clears a default one. The merge must not write into the defaults' map, or one
// device's limits would leak into every device resolved after it.
func TestYAMLConfig_PerDeviceMemoryLimits(t *testing.T) {
	const y = `
device_defaults:
  memory_limits:
    /sys/fs/cgroup/shared: {soft_limit_bytes: 1, hard_limit_bytes: 2}
devices:
  - index: 0
    memory_limits:
      /sys/fs/cgroup/own: {soft_limit_bytes: 3}
  - index: 1
    memory_limits:
      /sys/fs/cgroup/shared: null
`
	var yc YAMLConfig
	require.NoError(t, yaml.Unmarshal([]byte(y), &yc), "yaml decode")
	c := &Config{YAMLConfig: &yc}
	hard := uint64(2)
	shared := &MemoryLimitConfig{SoftLimitBytes: 1, HardLimitBytes: &hard}

	require.Equal(t, map[string]*MemoryLimitConfig{
		"/sys/fs/cgroup/shared": shared,
		"/sys/fs/cgroup/own":    {SoftLimitBytes: 3},
	}, c.GetDeviceConfig(0).MemoryLimits, "device 0 adds a cgroup to the defaults")
	require.Equal(t, map[string]*MemoryLimitConfig{"/sys/fs/cgroup/shared": nil},
		c.GetDeviceConfig(1).MemoryLimits, "device 1 clears the default")
	require.Equal(t, map[string]*MemoryLimitConfig{"/sys/fs/cgroup/shared": shared},
		c.GetDeviceConfig(2).MemoryLimits, "device 2 inherits the defaults untouched")
}

// A device that does not declare minor_number takes the index, which is what
// the driver assigns when probe order follows PCI enumeration order. Treating
// an omitted key as minor 0 would point every such device at /dev/nvidia0.
func TestGetDeviceMinorNumber_DefaultsToIndex(t *testing.T) {
	t.Parallel()

	y := `
version: "1.0"
system:
  driver_version: "550.163.01"
devices:
  - index: 0
    uuid: "GPU-aaa"
  - index: 1
    uuid: "GPU-bbb"
`
	var yc YAMLConfig
	require.NoError(t, yaml.Unmarshal([]byte(y), &yc), "yaml decode")
	c := &Config{YAMLConfig: &yc}

	require.Equal(t, 0, c.GetDeviceMinorNumber(0))
	require.Equal(t, 1, c.GetDeviceMinorNumber(1))
	require.Equal(t, 2, c.GetDeviceMinorNumber(2), "device without an override entry")
}

// Nodes whose driver probe order does not follow PCI enumeration order report
// minor numbers that do not match the NVML index, so the profile must be able
// to say so — including minor 0 on a device that is not index 0.
func TestGetDeviceMinorNumber_HonorsExplicitValue(t *testing.T) {
	t.Parallel()

	y := `
version: "1.0"
system:
  driver_version: "550.163.01"
devices:
  - index: 0
    minor_number: 2
  - index: 1
    minor_number: 0
`
	var yc YAMLConfig
	require.NoError(t, yaml.Unmarshal([]byte(y), &yc), "yaml decode")
	c := &Config{YAMLConfig: &yc}

	require.Equal(t, 2, c.GetDeviceMinorNumber(0))
	require.Equal(t, 0, c.GetDeviceMinorNumber(1))
}

// Two devices claiming one minor number would collapse onto a single
// /dev/nvidia<N>, silently handing both GPUs the same character device.
func TestValidateYAMLConfig_RejectsDuplicateMinorNumbers(t *testing.T) {
	t.Parallel()

	y := `
version: "1.0"
system:
  driver_version: "550.163.01"
devices:
  - index: 0
    minor_number: 3
  - index: 1
    minor_number: 3
`
	var yc YAMLConfig
	require.NoError(t, yaml.Unmarshal([]byte(y), &yc), "yaml decode")

	require.ErrorContains(t, validateYAMLConfig(&yc), "duplicate device minor number: 3")
}

// A device that omits minor_number still occupies its index as a minor, so an
// explicit value elsewhere can collide with it. Checking only the values that
// were spelled out would let both devices reach the same /dev/nvidia<N>.
func TestValidateYAMLConfig_RejectsCollisionWithADefaultedMinorNumber(t *testing.T) {
	t.Parallel()

	y := `
version: "1.0"
system:
  driver_version: "550.163.01"
devices:
  - index: 0
    minor_number: 1
  - index: 1
`
	var yc YAMLConfig
	require.NoError(t, yaml.Unmarshal([]byte(y), &yc), "yaml decode")

	require.ErrorContains(t, validateYAMLConfig(&yc), "duplicate device minor number: 1")
}

// An implicit device — one the count covers but no entry describes — takes its
// index as a minor and can be collided with just the same.
func TestValidateYAMLConfig_RejectsCollisionWithAnUndeclaredDevice(t *testing.T) {
	t.Parallel()

	y := `
version: "1.0"
system:
  driver_version: "550.163.01"
  num_devices: 4
devices:
  - index: 0
    minor_number: 3
`
	var yc YAMLConfig
	require.NoError(t, yaml.Unmarshal([]byte(y), &yc), "yaml decode")

	require.ErrorContains(t, validateYAMLConfig(&yc), "duplicate device minor number: 3")
}

// A MIG device's UUID is its parent's with the instance ids spliced into the
// fourth group, so two parents that differ only there name the same partition.
// The UUID is how a consumer asks for a specific partition, and how the device
// plugin identifies the one it allocated.
func TestValidateYAMLConfig_RejectsUUIDsThatCollapseOntoOneMIGDevice(t *testing.T) {
	t.Parallel()

	y := `
version: "1.0"
system:
  driver_version: "550.163.01"
devices:
  - index: 0
    uuid: "GPU-01000100-0000-0000-0001-000000000000"
  - index: 1
    uuid: "GPU-01000100-0000-0000-0002-000000000000"
`
	var yc YAMLConfig
	require.NoError(t, yaml.Unmarshal([]byte(y), &yc), "yaml decode")

	require.ErrorContains(t, validateYAMLConfig(&yc),
		"devices 0 and 1 would derive the same MIG device UUIDs")
}

// The same check catches the blunter mistake it generalizes: two devices given
// one UUID collide as full GPUs, before MIG enters into it.
func TestValidateYAMLConfig_RejectsTwoDevicesSharingAUUID(t *testing.T) {
	t.Parallel()

	y := `
version: "1.0"
system:
  driver_version: "550.163.01"
devices:
  - index: 0
    uuid: "GPU-01000100-0000-0000-0000-000000000000"
  - index: 1
    uuid: "GPU-01000100-0000-0000-0000-000000000000"
`
	var yc YAMLConfig
	require.NoError(t, yaml.Unmarshal([]byte(y), &yc), "yaml decode")

	require.ErrorContains(t, validateYAMLConfig(&yc), "duplicate device uuid")
}

// Distinguishing parents must stay accepted: the shipped profiles vary the last
// group, which the derivation preserves.
func TestValidateYAMLConfig_AcceptsUUIDsThatDifferOutsideTheSplicedGroup(t *testing.T) {
	t.Parallel()

	y := `
version: "1.0"
system:
  driver_version: "550.163.01"
devices:
  - index: 0
    uuid: "GPU-01000100-0000-0000-0001-000000000000"
  - index: 1
    uuid: "GPU-01000100-0000-0000-0002-000000000001"
`
	var yc YAMLConfig
	require.NoError(t, yaml.Unmarshal([]byte(y), &yc), "yaml decode")

	require.NoError(t, validateYAMLConfig(&yc))
}

// Every profile the project ships has to survive its own validation. The
// checks here reject a config on properties derived from what it declares —
// minor numbers, MIG UUID stems — so tightening one can turn a shipped profile
// into a pod that will not start, with nothing between the change and a
// cluster to say so.
func TestValidateYAMLConfig_AcceptsEveryShippedProfile(t *testing.T) {
	t.Parallel()

	globs := []string{
		"../../../../deployments/nvml-mock/helm/nvml-mock/profiles/*.yaml",
		"../configs/*.yaml",
	}
	for _, glob := range globs {
		paths, err := filepath.Glob(glob)
		require.NoError(t, err)
		require.NotEmptyf(t, paths, "no profiles matched %q", glob)

		for _, path := range paths {
			// A board's MIG table is a sibling document rather than a
			// profile, and validates only once attached to the board it
			// partitions. TestLoadYAMLConfig_ShippedConfigsResolveTheirMIGTable
			// is where that happens.
			if strings.HasSuffix(path, ".mig.yaml") {
				continue
			}
			t.Run(filepath.Base(path), func(t *testing.T) {
				t.Parallel()

				data, err := os.ReadFile(path)
				require.NoError(t, err)

				var yc YAMLConfig
				require.NoError(t, yaml.Unmarshal(data, &yc), "yaml decode")
				require.NoError(t, validateYAMLConfig(&yc))
			})
		}
	}
}

// Of the shipped profiles, gb200, gb300 and vrnvl72 span nodes with NVLink;
// NVL576 profiles would join them. HGX boards also declare an NVLink
// fabric, so the flag, not the presence of a fabric, is what tells the two
// apart; a profile that gained or lost it would change which nodes simulate
// IMEX.
func TestShippedProfiles_MultiNodeNVLink(t *testing.T) {
	t.Parallel()

	globs := []string{
		"../../../../deployments/nvml-mock/helm/nvml-mock/profiles/*.yaml",
		"../configs/*.yaml",
	}
	for _, glob := range globs {
		paths, err := filepath.Glob(glob)
		require.NoError(t, err)
		require.NotEmptyf(t, paths, "no profiles matched %q", glob)

		for _, path := range paths {
			if strings.HasSuffix(path, ".mig.yaml") {
				continue
			}
			t.Run(filepath.Base(path), func(t *testing.T) {
				t.Parallel()

				data, err := os.ReadFile(path)
				require.NoError(t, err)

				var yc YAMLConfig
				require.NoError(t, yaml.Unmarshal(data, &yc), "yaml decode")

				base := filepath.Base(path)
				want := strings.Contains(base, "gb200") || strings.Contains(base, "gb300") ||
					strings.Contains(base, "vrnvl72")
				got := yc.NVLink != nil && yc.NVLink.MultiNode
				require.Equal(t, want, got, "nvlink.multi_node")
			})
		}
	}
}

// A switch in its own tray is not on the compute tray's PCIe bus, so its
// address is arbitrary, and a low one is where the GPUs of a node with a small
// bus numbering sit: a VM puts them on 0000:01 and up. A profile adapted to
// such a node keeps the switches and rewrites the GPU addresses, and a switch
// left on a low bus then collides with a GPU and the profile is rejected.
// Switches with a device_id are PCIe endpoints of an HGX baseboard and keep
// the addresses that board gives them.
func TestShippedProfiles_OffTraySwitchesStayClearOfLowBuses(t *testing.T) {
	t.Parallel()

	globs := []string{
		"../../../../deployments/nvml-mock/helm/nvml-mock/profiles/*.yaml",
		"../configs/*.yaml",
	}
	for _, glob := range globs {
		paths, err := filepath.Glob(glob)
		require.NoError(t, err)
		require.NotEmptyf(t, paths, "no profiles matched %q", glob)

		for _, path := range paths {
			if strings.HasSuffix(path, ".mig.yaml") {
				continue
			}
			t.Run(filepath.Base(path), func(t *testing.T) {
				t.Parallel()

				data, err := os.ReadFile(path)
				require.NoError(t, err)

				var yc YAMLConfig
				require.NoError(t, yaml.Unmarshal(data, &yc), "yaml decode")
				if yc.NVLink == nil {
					return
				}
				for _, sw := range yc.NVLink.Switches {
					if sw.DeviceID != 0 {
						return
					}
				}

				// The GPUs of a VM: one per bus, from 0000:01.
				for i := range yc.Devices {
					if yc.Devices[i].PCI == nil {
						yc.Devices[i].PCI = &PCIConfig{}
					}
					yc.Devices[i].PCI.BusID = fmt.Sprintf("0000:%02x:00.0", i+1)
				}
				require.NoError(t, ValidateUniqueBDFs(&yc))
			})
		}
	}
}

// TestLoadYAMLConfig_ShippedConfigsResolveTheirMIGTable is the end-to-end
// check that the split arrives: each standalone config finds its own
// mock-nvml-config-<board>.mig.yaml with no environment set, and comes out
// MIG-capable. A board whose table failed to resolve is silently not
// MIG-capable, so nothing else in the tree would report a table that went
// missing or was named wrong.
func TestLoadYAMLConfig_ShippedConfigsResolveTheirMIGTable(t *testing.T) {
	t.Setenv(EnvMIGProfilesConfig, "")

	tables, err := filepath.Glob("../configs/*.mig.yaml")
	require.NoError(t, err)
	require.NotEmpty(t, tables, "no MIG tables ship alongside the standalone configs")

	for _, table := range tables {
		configPath := strings.TrimSuffix(table, ".mig.yaml") + ".yaml"

		cfg, err := LoadYAMLConfig(configPath)
		require.NoError(t, err, configPath)
		require.NotNil(t, cfg.DeviceDefaults.MIG, configPath)
		require.NotEmpty(t, cfg.DeviceDefaults.MIG.SupportedProfiles,
			"%s resolved no MIG profile table from %s", configPath, table)
	}
}

// stageCharDevs formats the node name from the minor and casts it to uint32.
// A negative value names a node the GPU-node pattern cannot match, so it
// survives pruning, and 255 is nvidiactl's.
func TestValidateYAMLConfig_RejectsMinorNumbersOutsideTheDeviceRange(t *testing.T) {
	t.Parallel()

	for name, minor := range map[string]int{"negative": -1, "nvidiactl": 255} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			y := fmt.Sprintf(`
version: "1.0"
system:
  driver_version: "550.163.01"
devices:
  - index: 0
    minor_number: %d
`, minor)
			var yc YAMLConfig
			require.NoError(t, yaml.Unmarshal([]byte(y), &yc), "yaml decode")

			require.ErrorContains(t, validateYAMLConfig(&yc), "device minor number out of range")
		})
	}
}

// The address the node agent announces in a kernel log has to be the one the
// running device serves, so the fallback here must track the base mock the
// engine builds devices from rather than a formula that happens to match today.
func TestBaseDevicePCIBusID_TracksTheBaseMock(t *testing.T) {
	t.Parallel()

	base := dgxa100.New()

	for i := range base.Devices {
		dev, ok := base.Devices[i].(*mockserver.Device)
		require.Truef(t, ok, "base device %d is not a mockserver.Device", i)
		require.Equalf(t, dev.PciBusID, BaseDevicePCIBusID(i),
			"device %d must report the address the base mock carries", i)
	}

	require.Empty(t, BaseDevicePCIBusID(MaxDevices), "no device exists past the base mock")
	require.Empty(t, BaseDevicePCIBusID(-1))
}

// A BDF is a hardware address, so no two functions can claim the same one.
// Rendering is where a collision does its damage quietly: the sysfs tree holds
// one entry per address, so a switch that lands on a GPU's BDF takes over the
// GPU's node and turns it into a bridge, leaving sysfs and NVML describing
// different hardware at the same address.
func TestValidateYAMLConfig_RejectsBDFClaimedTwice(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, yaml, wantErr string
	}{
		{
			name: "switch collides with gpu",
			yaml: `
devices:
  - index: 0
    pci:
      bus_id: "0000:0a:00.0"
nvlink:
  switches:
    - bdf: "0000:0a:00.0"
      device_id: 0x22A310DE
`,
			wantErr: `duplicate pci bus id: 0000:0a:00.0 (device 0 and nvlink.switches[0])`,
		},
		{
			// Profiles write BDFs in both cases, and the renderer lowercases
			// before it uses one as a path component, so the check has to too.
			name: "case does not make a second address",
			yaml: `
devices:
  - index: 0
    pci:
      bus_id: "0000:0A:00.0"
nvlink:
  switches:
    - bdf: "0000:0a:00.0"
      device_id: 0x22A310DE
`,
			wantErr: `duplicate pci bus id: 0000:0a:00.0 (device 0 and nvlink.switches[0])`,
		},
		{
			name: "two gpus collide",
			yaml: `
devices:
  - index: 0
    pci:
      bus_id: "0000:0a:00.0"
  - index: 1
    pci:
      bus_id: "0000:0a:00.0"
`,
			wantErr: `duplicate pci bus id: 0000:0a:00.0 (device 0 and device 1)`,
		},
		{
			// An NVLink-only switch is absent from the rendered tree, but an
			// address is no more shareable for that: adding device_id later
			// must not be what turns a latent collision into a wrong class.
			name: "pcie invisible switch collides with gpu",
			yaml: `
devices:
  - index: 0
    pci:
      bus_id: "0000:0a:00.0"
nvlink:
  switches:
    - bdf: "0000:0A:00.0"
`,
			wantErr: `duplicate pci bus id: 0000:0a:00.0 (device 0 and nvlink.switches[0])`,
		},
		{
			// nvidia-smi prints the 8-digit domain. The same function written
			// that way is still one address, not a second claim.
			name: "eight-digit domain does not make a second address",
			yaml: `
devices:
  - index: 0
    pci:
      bus_id: "00000000:0a:00.0"
nvlink:
  switches:
    - bdf: "0000:0a:00.0"
`,
			wantErr: `duplicate pci bus id:`,
		},
		{
			name: "short form does not make a second address",
			yaml: `
devices:
  - index: 0
    pci:
      bus_id: "0a:00.0"
nvlink:
  switches:
    - bdf: "0000:0a:00.0"
`,
			wantErr: `duplicate pci bus id:`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var yc YAMLConfig
			require.NoError(t, yaml.Unmarshal([]byte(preamble+tc.yaml), &yc), "yaml decode")
			require.ErrorContains(t, validateYAMLConfig(&yc), tc.wantErr)
		})
	}
}

// Negative control: distinct addresses pass, switches included, so the check
// cannot be the reason a well-formed profile is rejected.
func TestValidateYAMLConfig_AcceptsDistinctBDFs(t *testing.T) {
	t.Parallel()

	y := preamble + `
devices:
  - index: 0
    pci:
      bus_id: "0000:0A:00.0"
  - index: 1
    pci:
      bus_id: "0000:0b:00.0"
nvlink:
  switches:
    - bdf: "0000:01:00.0"
      device_id: 0x22A310DE
    - bdf: "0000:02:00.0"
`
	var yc YAMLConfig
	require.NoError(t, yaml.Unmarshal([]byte(y), &yc), "yaml decode")
	require.NoError(t, validateYAMLConfig(&yc))
}

const preamble = `
version: "1.0"
system:
  driver_version: "550.163.01"
`

func TestValidateMIGConfig_ExplicitInstances(t *testing.T) {
	t.Parallel()

	start := 0
	tests := []struct {
		name    string
		mig     *MIGConfig
		wantErr string
	}{
		{
			name: "valid explicit layout",
			mig: &MIGConfig{
				ModeCurrent: "enabled",
				Instances: &[]MIGGPUInstanceRecord{
					{ID: 0, Profile: "1g.5gb", PlacementStart: &start},
					{ID: 2, Profile: "1g.5gb"},
				},
			},
		},
		{
			name: "empty list is valid and means no partitions",
			mig:  &MIGConfig{ModeCurrent: "enabled", Instances: &[]MIGGPUInstanceRecord{}},
		},
		{
			name: "duplicate instance ids",
			mig: &MIGConfig{
				ModeCurrent: "enabled",
				Instances: &[]MIGGPUInstanceRecord{
					{ID: 1, Profile: "1g.5gb"},
					{ID: 1, Profile: "1g.5gb"},
				},
			},
			wantErr: "duplicate GPU instance id 1",
		},
		{
			name: "neither profile nor profile_id",
			mig: &MIGConfig{
				ModeCurrent: "enabled",
				Instances:   &[]MIGGPUInstanceRecord{{ID: 0}},
			},
			wantErr: "must set either profile or profile_id",
		},
		{
			name: "duplicate compute instance ids",
			mig: &MIGConfig{
				ModeCurrent: "enabled",
				Instances: &[]MIGGPUInstanceRecord{{
					ID: 0, Profile: "1g.5gb",
					ComputeInstances: &[]MIGComputeInstanceRecord{{ID: 0, Profile: "1c"}, {ID: 0, Profile: "1c"}},
				}},
			},
			wantErr: "duplicate compute instance id 0",
		},
		{
			name: "empty compute instance list is valid and means none exist",
			mig: &MIGConfig{
				ModeCurrent: "enabled",
				Instances: &[]MIGGPUInstanceRecord{{
					ID: 0, Profile: "1g.5gb",
					ComputeInstances: &[]MIGComputeInstanceRecord{},
				}},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := validateMIGConfig(tt.mig)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

// The distinction the pointer exists for: absent means "no explicit layout",
// present-and-empty means "an explicit layout with nothing in it".
func TestMIGConfig_EmptyInstancesRoundTripsDistinctFromAbsent(t *testing.T) {
	t.Parallel()

	var absent MIGConfig
	require.NoError(t, yaml.Unmarshal([]byte("mode_current: enabled\n"), &absent))
	require.Nil(t, absent.Instances)

	var empty MIGConfig
	require.NoError(t, yaml.Unmarshal([]byte("mode_current: enabled\ninstances: []\n"), &empty))
	require.NotNil(t, empty.Instances)
	require.Empty(t, *empty.Instances)
}

// declaredRows completes each row with the placements and compute-instance
// listing a row is now required to declare, for the tests below whose subject
// is some other field. A row is given one slot at offset 0 wide enough for the
// whole partition and one compute instance spanning it, which is the least a
// row can say and still describe a partition.
//
// Rows that already declare either are left alone, so a test whose subject is
// the geometry still states it. A row NVML has no profile for is left alone
// too — there is no width to complete it from, and that row's own rejection is
// what its test is asserting.
func declaredRows(specs ...MIGProfileSpec) []MIGProfileSpec {
	rows := make([]MIGProfileSpec, 0, len(specs))
	for _, spec := range specs {
		profileEnum, known := gpuInstanceProfileEnum(spec.NVMLProfile)
		span, sized := gpuInstanceSliceCount(profileEnum)
		if known && sized {
			if spec.ProfileID == 0 {
				// The enum, which is distinct per row because a row is keyed
				// on it — so the ids stay unique without a test having to
				// invent numbers for them.
				spec.ProfileID = profileEnum
			}
			if len(spec.Placements) == 0 {
				spec.Placements = []MIGPlacementSpec{
					{Start: 0, Size: uint32(nextPowerOfTwo(span))},
				}
			}
			if len(spec.ComputeInstances) == 0 {
				spec.ComputeInstances = []MIGComputeInstanceSpec{
					{NVMLProfile: strconv.Itoa(span) + "_SLICE", Slices: span, Instances: 1},
				}
			}
		}
		rows = append(rows, spec)
	}
	return rows
}

func TestValidateMIGConfig_RejectsAnUnknownNVMLProfile(t *testing.T) {
	t.Parallel()

	err := validateMIGConfig(&MIGConfig{
		MaxGPUInstances: 7,
		SupportedProfiles: declaredRows(
			MIGProfileSpec{Name: "1g.10gb", NVMLProfile: "1_SLICE", Instances: 7, MemoryMB: 10240},
			MIGProfileSpec{Name: "9g.99gb", NVMLProfile: "9_SLICE", Instances: 1, MemoryMB: 99999},
		),
	})

	require.Error(t, err)
	// The offending value has to appear; validateMIGSupportedProfiles explains
	// why the document is refused rather than the row dropped.
	require.Contains(t, err.Error(), "9_SLICE")
}

func TestValidateMIGConfig_RejectsADuplicateNVMLProfile(t *testing.T) {
	t.Parallel()

	err := validateMIGConfig(&MIGConfig{
		MaxGPUInstances: 7,
		SupportedProfiles: declaredRows(
			MIGProfileSpec{Name: "1g.10gb", NVMLProfile: "1_SLICE", Instances: 7, MemoryMB: 10240},
			MIGProfileSpec{Name: "1g.10gb duplicate", NVMLProfile: "1_SLICE", Instances: 7, MemoryMB: 10240},
		),
	})

	require.Error(t, err)
	require.Contains(t, err.Error(), "1_SLICE")
}

func TestValidateMIGConfig_RejectsADuplicateProfileName(t *testing.T) {
	t.Parallel()

	// Distinct profiles, one display name. go-nvlib turns that name into the
	// nvidia.com/mig-<name> resource the cluster schedules on, so the two rows
	// would publish one ambiguous resource.
	err := validateMIGConfig(&MIGConfig{
		MaxGPUInstances: 7,
		SupportedProfiles: declaredRows(
			MIGProfileSpec{Name: "1g.10gb", NVMLProfile: "1_SLICE", Instances: 7, MemoryMB: 10240},
			MIGProfileSpec{Name: "1g.10gb", NVMLProfile: "1_SLICE_REV1", Instances: 7, MemoryMB: 10240},
		),
	})

	require.ErrorContains(t, err, `name "1g.10gb" is declared twice`)
}

func TestValidateMIGConfig_RejectsAProfileWithNoName(t *testing.T) {
	t.Parallel()

	err := validateMIGConfig(&MIGConfig{
		MaxGPUInstances: 7,
		SupportedProfiles: []MIGProfileSpec{
			{NVMLProfile: "1_SLICE", Instances: 7, MemoryMB: 10240},
		},
	})

	require.Error(t, err)
	require.Contains(t, err.Error(), "name")
}

// TestValidateMIGConfig_RejectsARowThatDeclaresNoGeometry covers the two keys
// a row used to be allowed to omit, when the placements and the
// compute-instance listing were computed from its slice count.
//
// Nothing computes them now, so an omission is a partition with nowhere to sit
// or a GPU instance nothing can run inside — and every NVML call on such a
// board still succeeds, answering with an empty listing. The message names the
// missing key because nothing else leads a contributor from that behaviour
// back to the row.
func TestValidateMIGConfig_RejectsARowThatDeclaresNoGeometry(t *testing.T) {
	t.Parallel()

	row := MIGProfileSpec{Name: "1g.10gb", NVMLProfile: "1_SLICE", Instances: 7, MemoryMB: 10240}

	err := validateMIGConfig(&MIGConfig{
		MaxGPUInstances:   7,
		SupportedProfiles: []MIGProfileSpec{row},
	})
	require.ErrorContains(t, err, "placements is required")
	require.ErrorContains(t, err, row.Name)

	withPlacements := row
	withPlacements.Placements = []MIGPlacementSpec{{Start: 0, Size: 1}}
	err = validateMIGConfig(&MIGConfig{
		MaxGPUInstances:   7,
		SupportedProfiles: []MIGProfileSpec{withPlacements},
	})
	require.ErrorContains(t, err, "compute_instances is required")
	require.ErrorContains(t, err, row.Name)
}

// TestValidateMIGConfig_RejectsADuplicateProfileID refuses two rows publishing
// one reported id. The id is what `nvidia-smi mig -cgi <id>` names, so a board
// declaring it twice leaves that command creating whichever partition the
// table resolves first.
//
// It could not happen while the ids came from a table per published listing,
// which was keyed on the profile enum. Each row states its own now, and the id
// a row that forgets the key publishes — 0 — is one a real full-board profile
// publishes too.
func TestValidateMIGConfig_RejectsADuplicateProfileID(t *testing.T) {
	t.Parallel()

	err := validateMIGConfig(&MIGConfig{
		MaxGPUInstances: 7,
		SupportedProfiles: declaredRows(
			MIGProfileSpec{Name: "1g.10gb", NVMLProfile: "1_SLICE", ProfileID: 19, Instances: 7, MemoryMB: 10240},
			MIGProfileSpec{Name: "2g.20gb", NVMLProfile: "2_SLICE", ProfileID: 19, Instances: 3, MemoryMB: 20480},
		),
	})

	require.ErrorContains(t, err, `profile_id 19 is already declared by "1g.10gb"`)
}

func TestValidateMIGConfig_AcceptsABoardThatDeclaresNoProfiles(t *testing.T) {
	t.Parallel()

	// t4 and l40s: not MIG-capable, and that is expressed by declaring nothing.
	require.NoError(t, validateMIGConfig(&MIGConfig{}))
}

func TestValidateMIGConfig_RejectsABoardWiderThanNVMLCanAddress(t *testing.T) {
	t.Parallel()

	// Nine slices is past NVML's widest profile, so the rows below cannot be
	// bounded against a width like this; validateMIGSupportedProfiles refuses
	// it before reading them.
	err := validateMIGConfig(&MIGConfig{
		MaxGPUInstances: 9,
		SupportedProfiles: []MIGProfileSpec{
			{Name: "1g.10gb", NVMLProfile: "1_SLICE", Instances: 7, MemoryMB: 10240},
		},
	})

	require.Error(t, err)
	require.Contains(t, err.Error(), "max_gpu_instances")
}

// The json tags are the contract with every shipped profile YAML, and a
// misspelled one drops its column silently — a decode short of a field is the
// one malformed table validateMIGSupportedProfiles cannot see.
//
// Every value below is deliberately nonzero and distinct from the others. A
// field asserted as zero would pass with its tag deleted, and two fields
// sharing a value would pass with their tags transposed, which would make the
// assertion cover the field in name only.
func TestMIGConfig_SupportedProfilesDecodeFromYAML(t *testing.T) {
	t.Parallel()

	var mig MIGConfig
	require.NoError(t, yaml.Unmarshal([]byte(`
max_gpu_instances: 7
supported_profiles:
  - name: 1g.10gb
    nvml_profile: 1_SLICE
    instances: 7
    memory_mb: 10240
    multiprocessors: 16
    copy_engines: 3
    decoders: 4
    encoders: 2
    jpeg: 5
    ofa: 6
`), &mig))

	require.Equal(t, []MIGProfileSpec{{
		Name:            "1g.10gb",
		NVMLProfile:     "1_SLICE",
		Instances:       7,
		MemoryMB:        10240,
		Multiprocessors: 16,
		CopyEngines:     3,
		Decoders:        4,
		Encoders:        2,
		JPEG:            5,
		OFA:             6,
	}}, mig.SupportedProfiles)

	// The row above states no geometry, which is a document validation
	// refuses; the tags of the fields that carry it are covered by the decode
	// test below. Completing the row is what leaves this one asserting that
	// the engine counts above are otherwise a valid document.
	mig.SupportedProfiles = declaredRows(mig.SupportedProfiles...)
	require.NoError(t, validateMIGConfig(&mig))
}

// A partition spanning its whole board is the one every MIG board ships: 7g on
// an A100 or H100, 4g on an A30. It is also the boundary the board-fit check
// sits on, and the rejecting cases below only reach that check from above the
// boundary, so a check written as >= would leave every one of them green while
// refusing the full-board profile of every MIG board.
func TestValidateMIGConfig_AcceptsAProfileSpanningTheWholeBoard(t *testing.T) {
	t.Parallel()

	require.NoError(t, validateMIGConfig(&MIGConfig{
		MaxGPUInstances: 7,
		SupportedProfiles: declaredRows(
			MIGProfileSpec{Name: "7g.40gb", NVMLProfile: "7_SLICE", Instances: 1, MemoryMB: 40960},
		),
	}))
}

// TestValidateMIGConfig_AcceptsTheRoundingRealBoardsShow guards the loose end
// of the name/memory cross-check. Real allocations fall short of the size
// their name advertises, by a margin that grows with the partition: an A100's
// 1g.5gb holds 4864 MiB and an A30's 4g.24gb holds 23344, 1.2 GiB short. A
// check tight enough to be exact would refuse both.
func TestValidateMIGConfig_AcceptsTheRoundingRealBoardsShow(t *testing.T) {
	t.Parallel()

	require.NoError(t, validateMIGConfig(&MIGConfig{
		MaxGPUInstances: 7,
		SupportedProfiles: declaredRows(
			MIGProfileSpec{Name: "1g.5gb", NVMLProfile: "1_SLICE", Instances: 7, MemoryMB: 4864},
			MIGProfileSpec{Name: "1g.23gb", NVMLProfile: "1_SLICE_REV2", Instances: 4, MemoryMB: 23040},
			MIGProfileSpec{Name: "7g.40gb", NVMLProfile: "7_SLICE", Instances: 1, MemoryMB: 40192},
		),
	}))

	require.NoError(t, validateMIGConfig(&MIGConfig{
		MaxGPUInstances: 4,
		SupportedProfiles: declaredRows(
			MIGProfileSpec{Name: "4g.24gb", NVMLProfile: "4_SLICE", Instances: 1, MemoryMB: 23344},
		),
	}))
}

// Every row here decodes cleanly and was accepted before validateMIGProfileSpec
// existed, which would have put it in the table `nvidia-smi mig -lgip` prints.
// See that function for what makes each of them impossible.
func TestValidateMIGConfig_RejectsAProfileThatCannotBeCreated(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		boardSlices int
		spec        MIGProfileSpec
		wantErr     string
	}{
		"wider than its own board": {
			boardSlices: 4,
			spec:        MIGProfileSpec{Name: "7g.40gb", NVMLProfile: "7_SLICE", Instances: 1, MemoryMB: 40960},
			wantErr:     `nvml_profile "7_SLICE" spans 7 slices, more than the 4 max_gpu_instances this board is wide`,
		},
		"no memory": {
			boardSlices: 7,
			spec:        MIGProfileSpec{Name: "1g.0gb", NVMLProfile: "1_SLICE", Instances: 7},
			wantErr:     "memory_mb must be greater than 0",
		},
		"no instances": {
			boardSlices: 7,
			spec:        MIGProfileSpec{Name: "1g.10gb", NVMLProfile: "1_SLICE", Instances: 0, MemoryMB: 10240},
			wantErr:     "instances must be between 1 and 7 for a 1-slice profile on a 7-slice board, got 0",
		},
		"more instances than fit the board": {
			boardSlices: 7,
			spec:        MIGProfileSpec{Name: "2g.20gb", NVMLProfile: "2_SLICE", Instances: 7, MemoryMB: 20480},
			wantErr:     "instances must be between 1 and 3 for a 2-slice profile on a 7-slice board, got 7",
		},
		// The shape the gb300 memory defect had: a row advertising one size
		// in its name and holding another. Name and memory are independent
		// literals, so nothing else in the row contradicts it.
		"memory that contradicts its own name": {
			boardSlices: 7,
			spec:        MIGProfileSpec{Name: "3g.139gb", NVMLProfile: "3_SLICE", Instances: 2, MemoryMB: 92160},
			wantErr:     `memory_mb 92160 does not hold the 139 GB the name "3g.139gb" advertises`,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			err := validateMIGConfig(&MIGConfig{
				MaxGPUInstances:   tt.boardSlices,
				SupportedProfiles: declaredRows(tt.spec),
			})

			require.ErrorContains(t, err, tt.wantErr)
			// The row has to be locatable from the message alone.
			require.ErrorContains(t, err, tt.spec.Name)
		})
	}
}

// The declared geometry carries four facts the Go code used to derive, and its
// json tags are the contract with every shipped profile YAML on the same terms
// as TestMIGConfig_SupportedProfilesDecodeFromYAML: a misspelled tag drops a
// column silently.
//
// Every numeric value below is nonzero and distinct within its struct, so a
// transposed pair of tags cannot pass either. The row is a 2-slice profile
// because that is the narrowest shape whose placements have a nonzero start —
// a full-board row places only at 0, where a dropped `start` would decode to
// the value the assertion expects.
func TestMIGConfig_DeclaredGeometryDecodesFromYAML(t *testing.T) {
	t.Parallel()

	var mig MIGConfig
	require.NoError(t, yaml.Unmarshal([]byte(`
max_gpu_instances: 7
supported_profiles:
  - name: 2g.20gb
    nvml_profile: 2_SLICE
    slices: 2
    profile_id: 21
    instances: 3
    memory_mb: 20480
    multiprocessors: 42
    copy_engines: 12
    decoders: 13
    encoders: 14
    jpeg: 15
    ofa: 16
    placements:
      - {start: 0, size: 2}
      - {start: 4, size: 2}
    compute_instances:
      - nvml_profile: 1_SLICE
        slices: 1
        instances: 2
        multiprocessors: 21
        shared_copy_engines: 3
        decoders: 4
        encoders: 5
        jpeg: 6
        ofa: 7
      - nvml_profile: 2_SLICE
        slices: 2
        instances: 1
        multiprocessors: 42
        shared_copy_engines: 8
        decoders: 9
        encoders: 10
        jpeg: 11
        ofa: 17
`), &mig))

	require.Equal(t, []MIGProfileSpec{{
		Name:            "2g.20gb",
		NVMLProfile:     "2_SLICE",
		Slices:          2,
		ProfileID:       21,
		Instances:       3,
		MemoryMB:        20480,
		Multiprocessors: 42,
		CopyEngines:     12,
		Decoders:        13,
		Encoders:        14,
		JPEG:            15,
		OFA:             16,
		Placements: []MIGPlacementSpec{
			{Start: 0, Size: 2},
			{Start: 4, Size: 2},
		},
		ComputeInstances: []MIGComputeInstanceSpec{
			{
				NVMLProfile:       "1_SLICE",
				Slices:            1,
				Instances:         2,
				Multiprocessors:   21,
				SharedCopyEngines: 3,
				Decoders:          4,
				Encoders:          5,
				JPEG:              6,
				OFA:               7,
			},
			{
				NVMLProfile:       "2_SLICE",
				Slices:            2,
				Instances:         1,
				Multiprocessors:   42,
				SharedCopyEngines: 8,
				Decoders:          9,
				Encoders:          10,
				JPEG:              11,
				OFA:               17,
			},
		},
	}}, mig.SupportedProfiles)
	require.NoError(t, validateMIGConfig(&mig))
}

// Every row here decodes cleanly and describes a board that would partition
// wrongly: a placement the board has no room for, a compute instance that
// cannot sit inside its GPU instance, or a declared width contradicting the
// one its own NVML enum carries.
//
// The width cases are why declaring `slices` is safe rather than a return to
// two sources for one fact: the enum still knows its own span, so the declared
// count is cross-checked against it instead of either being trusted alone.
func TestValidateMIGConfig_RejectsDeclaredGeometryThatCannotPartitionTheBoard(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		boardSlices int
		spec        MIGProfileSpec
		wantErr     string
	}{
		"a placement running past the board's memory units": {
			boardSlices: 7,
			spec: MIGProfileSpec{
				Name: "1g.10gb", NVMLProfile: "1_SLICE", Instances: 7, MemoryMB: 10240,
				Placements: []MIGPlacementSpec{{Start: 6, Size: 4}},
			},
			wantErr: "placements[0]: start 6 plus size 4 runs past the 8 memory units a 7-slice board has",
		},
		"a placement size that is not a power of two": {
			boardSlices: 7,
			spec: MIGProfileSpec{
				Name: "3g.20gb", NVMLProfile: "3_SLICE", Instances: 2, MemoryMB: 20480,
				Placements: []MIGPlacementSpec{{Start: 0, Size: 3}},
			},
			wantErr: "placements[0]: size 3 is not a power of two",
		},
		"a placement of no size": {
			boardSlices: 7,
			spec: MIGProfileSpec{
				Name: "1g.10gb", NVMLProfile: "1_SLICE", Instances: 7, MemoryMB: 10240,
				Placements: []MIGPlacementSpec{{Start: 2}},
			},
			wantErr: "placements[0]: size 0 is not a power of two",
		},
		"two placements at one offset": {
			boardSlices: 7,
			spec: MIGProfileSpec{
				Name: "2g.20gb", NVMLProfile: "2_SLICE", Instances: 3, MemoryMB: 20480,
				Placements: []MIGPlacementSpec{{Start: 2, Size: 2}, {Start: 2, Size: 2}},
			},
			wantErr: "placements[1]: start 2 is declared twice",
		},
		// Distinct starts are not enough to keep two placements apart: every
		// row of one profile is the same size, so an unaligned start overlaps
		// its neighbour without ever repeating an offset. Slots 1-2 and 2-3
		// below share unit 2, and a consumer enumerating them would see room
		// for two instances that cannot both exist.
		"a placement start not aligned to its own size": {
			boardSlices: 7,
			spec: MIGProfileSpec{
				Name: "2g.20gb", NVMLProfile: "2_SLICE", Instances: 3, MemoryMB: 20480,
				Placements: []MIGPlacementSpec{{Start: 1, Size: 2}, {Start: 2, Size: 2}},
			},
			wantErr: "placements[0]: start 1 is not aligned to size 2",
		},
		"a declared width that disagrees with its own enum": {
			boardSlices: 7,
			spec: MIGProfileSpec{
				Name: "1g.10gb", NVMLProfile: "1_SLICE", Slices: 2, Instances: 7, MemoryMB: 10240,
			},
			wantErr: `slices 2 disagrees with the 1 slices nvml_profile "1_SLICE" spans`,
		},
		"a compute instance naming an enum NVML does not have": {
			boardSlices: 7,
			spec: MIGProfileSpec{
				Name: "2g.20gb", NVMLProfile: "2_SLICE", Instances: 3, MemoryMB: 20480,
				ComputeInstances: []MIGComputeInstanceSpec{
					{NVMLProfile: "9_SLICE", Slices: 9, Instances: 1},
				},
			},
			wantErr: `compute_instances[0]: unknown nvml_profile "9_SLICE"`,
		},
		"a compute instance wider than its GPU instance": {
			boardSlices: 7,
			spec: MIGProfileSpec{
				Name: "2g.20gb", NVMLProfile: "2_SLICE", Instances: 3, MemoryMB: 20480,
				ComputeInstances: []MIGComputeInstanceSpec{
					{NVMLProfile: "4_SLICE", Slices: 4, Instances: 1},
				},
			},
			wantErr: `compute_instances[0]: nvml_profile "4_SLICE" spans 4 slices, more than the 2 its GPU instance spans`,
		},
		"a compute instance width that disagrees with its own enum": {
			boardSlices: 7,
			spec: MIGProfileSpec{
				Name: "2g.20gb", NVMLProfile: "2_SLICE", Instances: 3, MemoryMB: 20480,
				ComputeInstances: []MIGComputeInstanceSpec{
					{NVMLProfile: "2_SLICE", Slices: 1, Instances: 1},
				},
			},
			wantErr: `compute_instances[0]: slices 1 disagrees with the 2 slices nvml_profile "2_SLICE" spans`,
		},
		"more compute instances than fit the GPU instance": {
			boardSlices: 7,
			spec: MIGProfileSpec{
				Name: "2g.20gb", NVMLProfile: "2_SLICE", Instances: 3, MemoryMB: 20480,
				ComputeInstances: []MIGComputeInstanceSpec{
					{NVMLProfile: "1_SLICE", Slices: 1, Instances: 3},
				},
			},
			wantErr: "compute_instances[0]: instances must be between 1 and 2 for a 1-slice compute instance in a 2-slice GPU instance, got 3",
		},
		// The compute-instance table is keyed on the enum, so two rows naming
		// one profile collapse into a single entry rather than being reported.
		"a compute instance declared twice": {
			boardSlices: 7,
			spec: MIGProfileSpec{
				Name: "2g.20gb", NVMLProfile: "2_SLICE", Instances: 3, MemoryMB: 20480,
				ComputeInstances: []MIGComputeInstanceSpec{
					{NVMLProfile: "1_SLICE", Slices: 1, Instances: 2},
					{NVMLProfile: "1_SLICE", Slices: 1, Instances: 2},
				},
			},
			wantErr: `compute_instances[1]: nvml_profile "1_SLICE" is declared twice`,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			err := validateMIGConfig(&MIGConfig{
				MaxGPUInstances:   tt.boardSlices,
				SupportedProfiles: declaredRows(tt.spec),
			})

			require.ErrorContains(t, err, tt.wantErr)
			// The row has to be locatable from the message alone.
			require.ErrorContains(t, err, tt.spec.Name)
		})
	}
}

// TestValidateMIGConfig_AcceptsTheGeometryItReports feeds each shipped board's
// assembled tables back into the config as declared geometry and asserts
// validation accepts it.
//
// It closes the loop between the two halves: what a board reports has to be
// something a board may declare. A validation rule that refuses geometry the
// transcription hands out would refuse a board the mock already supports, and
// the spelling of every compute-instance enum has to survive the round trip
// for a contributor to be able to write the row at all.
func TestValidateMIGConfig_AcceptsTheGeometryItReports(t *testing.T) {
	t.Parallel()

	ciProfileNames := make(map[int]string, len(computeInstanceProfileEnums))
	for name, ciEnum := range computeInstanceProfileEnums {
		ciProfileNames[ciEnum] = name
	}

	for _, board := range migGoldenBoards {
		t.Run(board.profile, func(t *testing.T) {
			t.Parallel()

			migCfg := migConfigOfShippedProfile(t, board.profile)
			profiles, ids, supported := migProfilesFromConfig(migCfg, board.memoryBytes)
			require.True(t, supported, "%s must declare a MIG profile table", board.profile)

			declared := *migCfg
			declared.SupportedProfiles = nil
			for _, spec := range migCfg.SupportedProfiles {
				profileEnum, ok := gpuInstanceProfileEnum(spec.NVMLProfile)
				require.True(t, ok)
				sliceCount, ok := gpuInstanceSliceCount(profileEnum)
				require.True(t, ok)

				spec.Slices = sliceCount
				spec.ProfileID = ids.reported(profileEnum)
				// The row it came from declares this geometry too, so the
				// reported values replace what is there rather than adding to
				// it.
				spec.Placements = nil
				spec.ComputeInstances = nil
				for _, p := range profiles.GpuInstancePlacements[profileEnum] {
					spec.Placements = append(spec.Placements,
						MIGPlacementSpec{Start: p.Start, Size: p.Size})
				}
				for ciEnum, ci := range profiles.ComputeInstanceProfiles[profileEnum] {
					name, named := ciProfileNames[ciEnum]
					require.True(t, named,
						"compute instance profile %d has no YAML spelling", ciEnum)
					spec.ComputeInstances = append(spec.ComputeInstances, MIGComputeInstanceSpec{
						NVMLProfile:       name,
						Slices:            int(ci.SliceCount),
						Instances:         int(ci.InstanceCount),
						Multiprocessors:   int(ci.MultiprocessorCount),
						SharedCopyEngines: int(ci.SharedCopyEngineCount),
						Decoders:          int(ci.SharedDecoderCount),
						Encoders:          int(ci.SharedEncoderCount),
						JPEG:              int(ci.SharedJpegCount),
						OFA:               int(ci.SharedOfaCount),
					})
				}
				declared.SupportedProfiles = append(declared.SupportedProfiles, spec)
			}

			require.NoError(t, validateMIGConfig(&declared))
		})
	}
}

// migBoardDeclaringNoProfiles is a board whose mig: block carries the
// properties of the silicon and leaves the profile table to be resolved from
// elsewhere — the shape every shipped profile takes once its table has moved
// out.
const migBoardDeclaringNoProfiles = `
version: "1.0"
system:
  driver_version: "550.163.01"
device_defaults:
  mig:
    mode_current: enabled
    max_gpu_instances: 7
`

const migExternalTable1g = `
version: 1
supported_profiles:
  - name: 1g.5gb
    nvml_profile: 1_SLICE
    profile_id: 19
    instances: 7
    memory_mb: 4864
    placements:
      - start: 0
        size: 1
    compute_instances:
      - nvml_profile: 1_SLICE
        instances: 1
`

const migExternalTable7g = `
version: 1
supported_profiles:
  - name: 7g.40gb
    nvml_profile: 7_SLICE
    profile_id: 0
    instances: 1
    memory_mb: 40192
    placements:
      - start: 0
        size: 8
    compute_instances:
      - nvml_profile: 7_SLICE
        instances: 1
`

// stageMIGProfileFixtures writes a config, and optionally a sibling table
// beside it, into a fresh directory and returns the config path.
func stageMIGProfileFixtures(t *testing.T, config, sibling string) string {
	t.Helper()
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(configPath, []byte(config), 0o600))
	if sibling != "" {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "config.mig.yaml"), []byte(sibling), 0o600))
	}
	return configPath
}

// writeMIGProfileTable stages a table on its own, away from any config, so a
// test can point MOCK_MIG_PROFILES_CONFIG at a path the sibling rule would
// never reach.
func writeMIGProfileTable(t *testing.T, table string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "mig-table.yaml")
	require.NoError(t, os.WriteFile(path, []byte(table), 0o600))
	return path
}

// The tests below set MOCK_MIG_PROFILES_CONFIG — to "" where they mean "no
// env var" — so an inherited value cannot decide the outcome. t.Setenv rules
// out t.Parallel for them.

func TestLoadYAMLConfig_AttachesAnExternalMIGProfileTable(t *testing.T) {
	t.Setenv(EnvMIGProfilesConfig, "")

	cfg, err := LoadYAMLConfig(stageMIGProfileFixtures(t, migBoardDeclaringNoProfiles, migExternalTable1g))

	require.NoError(t, err)
	require.Len(t, cfg.DeviceDefaults.MIG.SupportedProfiles, 1)
	require.Equal(t, "1g.5gb", cfg.DeviceDefaults.MIG.SupportedProfiles[0].Name)
	require.Equal(t, 19, cfg.DeviceDefaults.MIG.SupportedProfiles[0].ProfileID)
}

func TestLoadYAMLConfig_MIGProfilesEnvVarWinsOverTheSibling(t *testing.T) {
	configPath := stageMIGProfileFixtures(t, migBoardDeclaringNoProfiles, migExternalTable1g)
	t.Setenv(EnvMIGProfilesConfig, writeMIGProfileTable(t, migExternalTable7g))

	cfg, err := LoadYAMLConfig(configPath)

	require.NoError(t, err)
	require.Len(t, cfg.DeviceDefaults.MIG.SupportedProfiles, 1)
	require.Equal(t, "7g.40gb", cfg.DeviceDefaults.MIG.SupportedProfiles[0].Name)
}

// A board with no table anywhere is not MIG-capable, which is what a board
// declaring no profiles has always meant. It is not a load error: the mount
// the chart provides is the thing that can be absent, and refusing the config
// would take the whole board down with it.
func TestLoadYAMLConfig_NoMIGProfileTableLeavesTheBoardNotMIGCapable(t *testing.T) {
	t.Setenv(EnvMIGProfilesConfig, "")

	cfg, err := LoadYAMLConfig(stageMIGProfileFixtures(t, migBoardDeclaringNoProfiles, ""))

	require.NoError(t, err)
	require.Empty(t, cfg.DeviceDefaults.MIG.SupportedProfiles)
}

// Absent and unreachable are different failures too, and this is the more
// dangerous confusion of the two: a table that cannot be reached used to read
// as a board that has none, so a ConfigMap mid-remount or a permission fault
// presented as a board deliberately without MIG. The node agent withdraws the
// staged table when it compiles a board without one, so answering "no table"
// to an I/O error takes the partitions off a board that has them.
func TestLoadYAMLConfig_RefusesAnUnreachableExternalMIGProfileTable(t *testing.T) {
	// A path whose parent is a regular file, so the lookup fails with ENOTDIR
	// rather than "not found". Deterministic, and unlike an unreadable
	// directory it does not depend on the uid the tests run as.
	notADir := writeMIGProfileTable(t, migExternalTable1g)
	t.Setenv(EnvMIGProfilesConfig, filepath.Join(notADir, "table.yaml"))

	_, err := LoadYAMLConfig(stageMIGProfileFixtures(t, migBoardDeclaringNoProfiles, ""))

	require.ErrorContains(t, err, "MIG profiles")
}

// Absent and present-but-wrong are different failures. A table that does not
// parse is an operator mistake, and dropping it would present as the board
// above — deliberately non-MIG — when it is in fact broken.
func TestLoadYAMLConfig_RefusesAMalformedExternalMIGProfileTable(t *testing.T) {
	t.Setenv(EnvMIGProfilesConfig, "")

	_, err := LoadYAMLConfig(stageMIGProfileFixtures(t, migBoardDeclaringNoProfiles, "supported_profiles: [oh: dear\n"))

	require.Error(t, err)
	require.Contains(t, err.Error(), "config.mig.yaml")
}

// Splitting the file must not split the guarantees: a table validated as
// inline data is validated identically once it arrives from its own file.
func TestLoadYAMLConfig_ExternalMIGProfileTableFacesTheSameValidation(t *testing.T) {
	t.Setenv(EnvMIGProfilesConfig, "")
	narrowBoard := `
version: "1.0"
system:
  driver_version: "550.163.01"
device_defaults:
  mig:
    max_gpu_instances: 4
`

	_, err := LoadYAMLConfig(stageMIGProfileFixtures(t, narrowBoard, migExternalTable7g))

	require.Error(t, err)
	require.Contains(t, err.Error(), "spans 7 slices, more than the 4 max_gpu_instances this board is wide")
}

// Two authoritative tables for one board is an ambiguity, not a precedence
// question: whichever source loses is a table an operator wrote and the mock
// silently ignored. The config refuses to load and names both, the way
// validateMIGProfileRef already refuses a profile named two ways.
func TestLoadYAMLConfig_RefusesAMIGProfileTableDeclaredInlineAndExternally(t *testing.T) {
	t.Setenv(EnvMIGProfilesConfig, "")
	inline := migBoardDeclaringNoProfiles + `    supported_profiles:
      - name: 1g.5gb
        nvml_profile: 1_SLICE
        profile_id: 19
        instances: 7
        memory_mb: 4864
        placements:
          - start: 0
            size: 1
        compute_instances:
          - nvml_profile: 1_SLICE
            instances: 1
`

	_, err := LoadYAMLConfig(stageMIGProfileFixtures(t, inline, migExternalTable7g))

	require.Error(t, err)
	require.Contains(t, err.Error(), "supported_profiles")
	require.Contains(t, err.Error(), "config.mig.yaml")
}
