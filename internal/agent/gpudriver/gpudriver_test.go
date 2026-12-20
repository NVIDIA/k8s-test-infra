// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package gpudriver

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/NVIDIA/k8s-test-infra/internal/fsutil"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/host"
	"github.com/NVIDIA/k8s-test-infra/internal/kmod"
	"github.com/NVIDIA/k8s-test-infra/pkg/gpu/mocknvml/engine"
)

// testState returns a minimal State for gpudriver tests with a real engine YAML.
func testState(t *testing.T) *agent.State {
	t.Helper()
	cfgPath := filepath.Join("..", "..", "..", "pkg", "gpu", "mocknvml", "configs", "mock-nvml-config-a100.yaml")
	data, err := os.ReadFile(cfgPath)
	require.NoError(t, err)
	return &agent.State{
		Software:  agent.SoftwareVersions{DriverVersion: "550.163.01"},
		Devices:   []agent.DeviceSpec{{Index: 0, MinorNumber: 0}},
		ConfigRaw: data,
	}
}

func testHost(t *testing.T) *host.Host {
	t.Helper()
	return host.New(t.TempDir())
}

// skipUnlessRootLinux skips the test on any platform where mknod requires root.
func skipUnlessRootLinux(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" || os.Getuid() != 0 {
		t.Skip("requires root on Linux (mknod)")
	}
}

// skipUnlessNVMLLib skips the test when the NVML shim .so is not installed.
func skipUnlessNVMLLib(t *testing.T) {
	t.Helper()
	matches, _ := filepath.Glob("/usr/local/lib/libnvidia-ml.so.*.*.*")
	if len(matches) == 0 {
		t.Skip("libnvidia-ml.so not installed")
	}
}

// ─── individual surface tests ────────────────────────────────────────────────

func TestWriteProcFS_WritesVersionAndParams(t *testing.T) {
	h := testHost(t)
	state := testState(t)

	require.NoError(t, writeProcFS(t.Context(), h, state))

	versionPath := h.RootPath("driver/proc/driver/nvidia/version")
	content, err := os.ReadFile(versionPath)
	require.NoError(t, err)
	require.Contains(t, string(content), state.Software.DriverVersion,
		"version file must contain DriverVersion")

	paramsPath := h.RootPath("driver/proc/driver/nvidia/params")
	_, err = os.Stat(paramsPath)
	require.NoError(t, err, "params file must exist")
}

// The driver prints params from its registry table as "%s: %u\n" on the bare
// key name; NVreg_ is the module-parameter spelling (modprobe nvidia
// NVreg_...) and never appears in this file. Consumers match
// whole lines: nvidia-cdi-hook's disable-device-node-modification rewrites
// exactly "ModifyDeviceFiles: 1". An agent killed before Discard runs leaves
// the staged tree on the host, so the test starts from the file it left behind.
func TestWriteProcFS_ParamsUseDriverKeyNames(t *testing.T) {
	t.Parallel()

	h := testHost(t)
	paramsPath := h.RootPath("driver/proc/driver/nvidia/params")
	require.NoError(t, os.MkdirAll(filepath.Dir(paramsPath), 0o755))
	require.NoError(t, os.WriteFile(paramsPath, []byte("EnableMSI: 1\nNVreg_ModifyDeviceFiles: 1\n"), 0o644))

	require.NoError(t, writeProcFS(t.Context(), h, testState(t)))

	content, err := os.ReadFile(paramsPath)
	require.NoError(t, err)

	lines := strings.Split(strings.TrimSuffix(string(content), "\n"), "\n")
	for _, line := range lines {
		require.False(t, strings.HasPrefix(line, "NVreg_"),
			"params line %q uses the module-parameter spelling", line)
		// The driver's two forms: "%s: %u" for table entries, "%s: \"%s\"" for strings.
		require.Regexp(t, `^[A-Za-z][A-Za-z0-9]*: ([0-9]+|"[^"]*")$`, line,
			"params line %q is not \"<Key>: <value>\"", line)
	}
	require.Contains(t, lines, "ModifyDeviceFiles: 1")
	require.Contains(t, lines, `RegistryDwords: ""`)
}

func TestWriteProcFS_Idempotent(t *testing.T) {
	h := testHost(t)
	state := testState(t)
	ctx := t.Context()

	require.NoError(t, writeProcFS(ctx, h, state))
	require.NoError(t, writeProcFS(ctx, h, state), "second call must not error")
}

// Slurm's gres AutoDetect=nvidia enumerates /proc/driver/nvidia/gpus/<bdf> and
// reads the model, UUID and minor number from each GPU's information file.
func TestWriteProcFS_DescribesEachGPU(t *testing.T) {
	t.Parallel()

	h := testHost(t)
	state := testState(t)
	state.Devices = []agent.DeviceSpec{
		{Index: 0, MinorNumber: 0, PCIBusID: "0000:07:00.0", Name: "NVIDIA A100-SXM4-40GB", UUID: "GPU-aaaa"},
		{Index: 1, MinorNumber: 3, PCIBusID: "0000:0F:00.0", Name: "NVIDIA A100-SXM4-40GB", UUID: "GPU-bbbb"},
		{Index: 2, MinorNumber: 4, PCIBusID: ""},
	}

	require.NoError(t, writeProcFS(t.Context(), h, state))

	entries, err := os.ReadDir(h.RootPath("driver/proc/driver/nvidia/gpus"))
	require.NoError(t, err)
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	require.Equal(t, []string{"0000:07:00.0", "0000:0f:00.0"}, names,
		"one lowercased directory per GPU with an address")

	got, err := os.ReadFile(h.RootPath("driver/proc/driver/nvidia/gpus/0000:0f:00.0/information"))
	require.NoError(t, err)
	require.Equal(t, "Model: \t\t NVIDIA A100-SXM4-40GB\n"+
		"GPU UUID: \t GPU-bbbb\n"+
		"Bus Type: \t PCIe\n"+
		"Bus Location: \t 0000:0f:00.0\n"+
		"Device Minor: \t 3\n"+
		"GPU Excluded:\t No\n", string(got))
}

func TestWriteProcFS_PrunesRemovedGPUs(t *testing.T) {
	t.Parallel()

	h := testHost(t)
	state := testState(t)
	state.Devices = []agent.DeviceSpec{
		{Index: 0, PCIBusID: "0000:07:00.0"},
		{Index: 1, MinorNumber: 1, PCIBusID: "0000:0f:00.0"},
	}
	require.NoError(t, writeProcFS(t.Context(), h, state))

	state.Devices = state.Devices[:1]
	require.NoError(t, writeProcFS(t.Context(), h, state))

	entries, err := os.ReadDir(h.RootPath("driver/proc/driver/nvidia/gpus"))
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, "0000:07:00.0", entries[0].Name())
}

// libmockfs serves /proc/driver/nvidia from <root>/proc/driver/nvidia, beside
// the /proc/modules it already serves from there.
func TestWriteProcFS_ServedWhereLibmockfsLooks(t *testing.T) {
	t.Parallel()

	h := testHost(t)
	state := testState(t)
	state.Devices = []agent.DeviceSpec{{Index: 0, PCIBusID: "0000:07:00.0", UUID: "GPU-aaaa"}}

	require.NoError(t, writeProcFS(t.Context(), h, state))
	require.NoError(t, writeProcFS(t.Context(), h, state), "re-staging replaces the link")

	got, err := os.ReadFile(h.RootPath("proc/driver/nvidia/gpus/0000:07:00.0/information"))
	require.NoError(t, err)
	require.Contains(t, string(got), "GPU-aaaa")

	require.NoError(t, New(h).Discard(t.Context()))
	_, err = os.Lstat(h.RootPath("proc/driver/nvidia"))
	require.True(t, os.IsNotExist(err), "Discard removes the link")
}

func TestWriteProcFS_NVSwitchInformationAndPrune(t *testing.T) {
	t.Parallel()

	h := testHost(t)
	state := testState(t)
	state.Switches = []agent.SwitchSpec{
		{PCIBusID: "0000:CF:00.0", UUID: "SWX-aaaa", PCIDeviceID: 0x22A310DE},
		{PCIBusID: "0000:D0:00.0", UUID: "SWX-bbbb", PCIDeviceID: 0x22A310DE},
	}
	require.NoError(t, writeProcFS(t.Context(), h, state))

	got, err := os.ReadFile(h.RootPath("proc/driver/nvidia-nvswitch/devices/0000:cf:00.0/information"))
	require.NoError(t, err)
	require.Equal(t, "UUID: SWX-aaaa\n", string(got))

	// Removing one switch prunes only that directory.
	state.Switches = state.Switches[:1]
	require.NoError(t, writeProcFS(t.Context(), h, state))
	entries, err := os.ReadDir(h.RootPath("driver/proc/driver/nvidia-nvswitch/devices"))
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, "0000:cf:00.0", entries[0].Name())

	// Switching to a profile with no PCIe switches removes the directory and link.
	state.Switches = nil
	require.NoError(t, writeProcFS(t.Context(), h, state))
	_, err = os.Stat(h.RootPath("driver/proc/driver/nvidia-nvswitch"))
	require.True(t, os.IsNotExist(err))
	_, err = os.Lstat(h.RootPath("proc/driver/nvidia-nvswitch"))
	require.True(t, os.IsNotExist(err))

	// Discard also removes both the link and the driver tree behind it.
	state.Switches = []agent.SwitchSpec{{PCIBusID: "0000:CF:00.0", UUID: "SWX-aaaa", PCIDeviceID: 0x22A310DE}}
	require.NoError(t, writeProcFS(t.Context(), h, state))
	require.NoError(t, New(h).Discard(t.Context()))
	_, err = os.Lstat(h.RootPath("proc/driver/nvidia-nvswitch"))
	require.True(t, os.IsNotExist(err), "Discard removes the link")
	_, err = os.Stat(h.RootPath("driver/proc/driver/nvidia-nvswitch"))
	require.True(t, os.IsNotExist(err), "Discard removes the tree")
}

func TestWriteEngineConfig_WritesBothLocations(t *testing.T) {
	h := testHost(t)
	state := testState(t)

	require.NoError(t, writeEngineConfig(t.Context(), h, state))

	for _, rel := range []string{"config/config.yaml", "driver/config/config.yaml"} {
		_, err := os.Stat(h.RootPath(rel))
		require.NoError(t, err, "%s must exist", rel)
	}
}

// NVML's CPU affinity and the driver's local_cpulist are read by different
// consumers (Slurm's AutoDetect=nvml and AutoDetect=nvidia) for the same fact,
// so the staged config carries the same host-limited CPU set the PCI stager
// serves; see TestBuildTopology_CPUListKeepsOnlyTheHostsCPUs.
func TestWriteEngineConfig_LimitsCPUAffinityToTheHostsCPUs(t *testing.T) {
	t.Parallel()

	stagedAffinity := func(t *testing.T, online string, layout *agent.NUMATopology) []string {
		t.Helper()
		h := testHost(t)
		if online != "" {
			path := h.SysPath("devices/system/cpu/online")
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
			require.NoError(t, os.WriteFile(path, []byte(online+"\n"), 0o644))
		}
		data, err := os.ReadFile(filepath.Join("..", "..", "..", "pkg", "gpu", "mocknvml", "configs", "mock-nvml-config-gb300.yaml"))
		require.NoError(t, err)
		state := &agent.State{Devices: []agent.DeviceSpec{{Index: 0}}, ConfigRaw: data}
		state.NodeShape.NUMA = layout

		require.NoError(t, writeEngineConfig(t.Context(), h, state))

		staged, err := os.ReadFile(h.RootPath("config/config.yaml"))
		require.NoError(t, err)
		var cfg engine.YAMLConfig
		require.NoError(t, yaml.Unmarshal(staged, &cfg))
		got := make([]string, 0, len(cfg.PCIeTopology.RootComplexes))
		for _, rc := range cfg.PCIeTopology.RootComplexes {
			got = append(got, rc.CPUAffinity)
		}
		return got
	}

	require.Equal(t, []string{"0-13", "0-13"}, stagedAffinity(t, "0-13", nil),
		"no NUMA 1 CPU exists, so every CPU is local")
	require.Equal(t, []string{"0-63", "64-99"}, stagedAffinity(t, "0-99", nil))
	require.Equal(t, []string{"", ""}, stagedAffinity(t, "", nil),
		"unknown host CPUs leave the profile's synthesized set to the engine")
	layout := &agent.NUMATopology{Zones: []agent.NUMAZone{{ID: 0, CPUs: []int{0, 1, 4, 5}}, {ID: 1, CPUs: []int{2, 3, 6, 7}}}}
	require.Equal(t, []string{"0-1,4-5", "2-3,6-7"}, stagedAffinity(t, "", layout),
		"the NUMA layout decides, so NVML agrees with the zones kubelet sees")
}

// `events: []` on a device opts it out of the defaults' events, while a device
// with no events key inherits them. The agent decodes and re-encodes the
// profile before staging it, so the empty list has to survive that, or the GPU
// a test kept quiet raises the defaults' Xid as well.
func TestWriteEngineConfig_KeepsADevicesEmptyEventList(t *testing.T) {
	t.Parallel()

	var profile map[string]any
	require.NoError(t, yaml.Unmarshal(testState(t).ConfigRaw, &profile))
	defaults, ok := profile["device_defaults"].(map[string]any)
	require.True(t, ok, "the a100 profile has device_defaults")
	defaults["events"] = []any{map[string]any{"id": "xid-79", "type": "xid_critical_error", "data": 79}}
	devices, ok := profile["devices"].([]any)
	require.True(t, ok, "the a100 profile lists devices")
	gpu0, ok := devices[0].(map[string]any)
	require.True(t, ok)
	require.EqualValues(t, 0, gpu0["index"])
	gpu0["events"] = []any{}
	raw, err := yaml.Marshal(profile)
	require.NoError(t, err)
	var unstaged engine.YAMLConfig
	require.NoError(t, yaml.Unmarshal(raw, &unstaged))
	require.Empty(t, (&engine.Config{YAMLConfig: &unstaged}).GetDeviceConfig(0).Events,
		"before staging, GPU 0 is opted out")

	h := testHost(t)
	state := &agent.State{
		Devices:   []agent.DeviceSpec{{Index: 0, MinorNumber: 0}, {Index: 1, MinorNumber: 1}},
		ConfigRaw: raw,
	}
	require.NoError(t, writeEngineConfig(t.Context(), h, state))

	for _, rel := range []string{"config/config.yaml", "driver/config/config.yaml"} {
		staged, err := os.ReadFile(h.RootPath(rel))
		require.NoError(t, err)
		var yc engine.YAMLConfig
		require.NoError(t, yaml.Unmarshal(staged, &yc), rel)
		cfg := &engine.Config{YAMLConfig: &yc}

		require.Empty(t, cfg.GetDeviceConfig(0).Events, "%s: GPU 0 opted out of the defaults' events", rel)
		require.Equal(t, engine.NVMLEventList{{ID: "xid-79", Type: engine.NVMLEventTypeXidCriticalError, Data: 79}},
			cfg.GetDeviceConfig(1).Events, "%s: GPU 1 keeps the defaults' events", rel)
	}
}

func TestWriteEngineConfig_EmptyConfigRawErrors(t *testing.T) {
	h := testHost(t)
	state := &agent.State{}

	err := writeEngineConfig(t.Context(), h, state)
	require.Error(t, err)
}

// migProfileTable is the partition table shipped beside a board's config.
func migProfileTable(t *testing.T, board string) []byte {
	t.Helper()

	data, err := os.ReadFile(filepath.Join("..", "..", "..", "pkg", "gpu", "mocknvml",
		"configs", "mock-nvml-config-"+board+".mig.yaml"))
	require.NoError(t, err)
	return data
}

// A consumer process reads the config the agent stages with no environment of
// its own to name the partition table, so the table has to be staged beside it.
// Staging the config alone leaves that process seeing a board that cannot
// partition — the device plugin then publishes whole GPUs while NVML inside the
// mock reports partitions, and the two disagree with no error anywhere.
func TestWriteEngineConfig_StagesThePartitionTableBesideTheConfig(t *testing.T) {
	// The sibling rule is all a consumer has; an explicit path would mask it.
	t.Setenv(engine.EnvMIGProfilesConfig, "")

	h := testHost(t)
	state := testState(t)
	state.MIGProfilesRaw = migProfileTable(t, "a100")

	require.NoError(t, writeEngineConfig(t.Context(), h, state))

	for _, rel := range []string{"config/config.yaml", "driver/config/config.yaml"} {
		staged, err := engine.LoadYAMLConfig(h.RootPath(rel))
		require.NoError(t, err, "%s must load the way a consumer loads it", rel)
		require.NotNil(t, staged.DeviceDefaults.MIG, "%s: board should be MIG-capable", rel)
		require.NotEmpty(t, staged.DeviceDefaults.MIG.SupportedProfiles,
			"a consumer loading %s must resolve the board's partition table", rel)
	}
}

// Withdrawal matters as much as writing. A node reconfigured onto a board that
// cannot partition keeps the previous board's table beside the new config
// otherwise, and the sibling rule would then hand a board that has no
// partitions at all someone else's.
func TestWriteEngineConfig_WithdrawsAStalePartitionTable(t *testing.T) {
	t.Setenv(engine.EnvMIGProfilesConfig, "")

	h := testHost(t)
	state := testState(t)
	state.MIGProfilesRaw = migProfileTable(t, "a100")
	require.NoError(t, writeEngineConfig(t.Context(), h, state))

	state.MIGProfilesRaw = nil
	require.NoError(t, writeEngineConfig(t.Context(), h, state))

	for _, rel := range []string{"config/config.mig.yaml", "driver/config/config.mig.yaml"} {
		require.NoFileExists(t, h.RootPath(rel),
			"a board with no table must not keep the previous one")
	}
}

// GFD reads its machine type from a file, so the mock has to serve one: under
// kind the DMI path it defaults to is either absent or owned by the node image.
func TestWriteMachineType_ServesTheProductName(t *testing.T) {
	h := testHost(t)
	state := testState(t)
	state.Devices[0].Name = "NVIDIA GB300 NVL"

	require.NoError(t, writeMachineType(t.Context(), h, state))

	data, err := os.ReadFile(filepath.Join(h.Root, machineTypeRel))
	require.NoError(t, err)
	require.Equal(t, "NVIDIA GB300 NVL\n", string(data),
		"trailing newline mirrors how the kernel renders product_name")
}

// A profile that names its system serves that name, as the real node's DMI
// product name does, rather than the GPU's.
func TestWriteMachineType_PrefersTheSystemProductName(t *testing.T) {
	h := testHost(t)
	state := testState(t)
	state.Devices[0].Name = "NVIDIA Graphics Device"
	state.NodeShape.ProductName = "VR NVL72"

	require.NoError(t, writeMachineType(t.Context(), h, state))

	data, err := os.ReadFile(filepath.Join(h.Root, machineTypeRel))
	require.NoError(t, err)
	require.Equal(t, "VR NVL72\n", string(data))
}

// A missing file leaves GFD on its own default, which is the better failure:
// an empty one would label the node with the empty string.
func TestWriteMachineType_NoFileWithoutAProductName(t *testing.T) {
	h := testHost(t)
	state := testState(t)
	state.Devices[0].Name = ""

	require.NoError(t, writeMachineType(t.Context(), h, state))

	_, err := os.Stat(filepath.Join(h.Root, machineTypeRel))
	require.True(t, os.IsNotExist(err), "no product name means no file")
}

func TestWriteMachineType_NoFileWithoutDevices(t *testing.T) {
	h := testHost(t)
	state := testState(t)
	state.Devices = nil

	require.NoError(t, writeMachineType(t.Context(), h, state))

	_, err := os.Stat(filepath.Join(h.Root, machineTypeRel))
	require.True(t, os.IsNotExist(err))
}

// The file is served through the same mount as config.yaml, so it has to sit
// beside it — a path outside driver/config would never reach a container.
func TestWriteMachineType_LandsInTheServedConfigDir(t *testing.T) {
	require.Equal(t, "driver/config", filepath.Dir(machineTypeRel))
}

func TestStageNvidiaSMI_WritesSMIScript(t *testing.T) {
	h := testHost(t)
	state := testState(t)

	require.NoError(t, stageNvidiaSMI(t.Context(), h, state))

	script := h.RootPath("driver/usr/bin/nvidia-smi.sh")
	content, err := os.ReadFile(script)
	require.NoError(t, err)
	require.Contains(t, string(content), state.Software.DriverVersion)

	// Whether nvidia-smi is the ELF or a symlink, it must exist.
	_, err = os.Lstat(h.RootPath("driver/usr/bin/nvidia-smi"))
	require.NoError(t, err, "nvidia-smi must exist (ELF or symlink)")
}

func TestStageCUDAShim_NopWhenNoLib(t *testing.T) {
	matches, _ := filepath.Glob("/usr/local/lib/libcuda.so.*.*.*")
	if len(matches) > 0 {
		t.Skip("libcuda.so is present; this test covers the no-lib path")
	}
	h := testHost(t)
	state := testState(t)

	require.NoError(t, stageCUDAShim(t.Context(), h, state),
		"stageCUDAShim must not error when libcuda.so is absent")
}

func TestStageNVMLShim_CopiesLibAndCreatesLinks(t *testing.T) {
	skipUnlessNVMLLib(t)

	h := testHost(t)
	state := testState(t)

	require.NoError(t, stageNVMLShim(t.Context(), h, state))

	lib64 := h.RootPath("driver/usr/lib64")
	versioned := "libnvidia-ml.so." + state.Software.DriverVersion
	for _, name := range []string{versioned, "libnvidia-ml.so.1", "libnvidia-ml.so"} {
		_, err := os.Lstat(filepath.Join(lib64, name))
		require.NoError(t, err, "%s must exist", name)
	}
}

func TestCharDevsForDevices_UsesConfiguredMinorNumbers(t *testing.T) {
	t.Parallel()

	devices := []agent.DeviceSpec{
		{Index: 0, MinorNumber: 3},
		{Index: 1, MinorNumber: 0},
	}
	require.Equal(t, []charDev{
		{"nvidia3", 195, 3},
		{"nvidia0", 195, 0},
		{"nvidiactl", 195, 255},
		{"nvidia-uvm", 510, 0},
		{"nvidia-uvm-tools", 510, 1},
	}, charDevsForDevices(devices))
}

func TestStageCharDevs_CreatesDeviceNodes(t *testing.T) {
	skipUnlessRootLinux(t)

	h := testHost(t)
	state := testState(t)

	require.NoError(t, stageCharDevs(t.Context(), h, state))

	devRoot := h.RootPath("driver/dev")
	for _, name := range []string{"nvidia0", "nvidiactl", "nvidia-uvm", "nvidia-uvm-tools"} {
		_, err := os.Stat(filepath.Join(devRoot, name))
		require.NoError(t, err, "%s chardev must exist", name)
	}
}

// The node name and the minor it is created with both come from the driver's
// numbering, not from the NVML index, so a device whose two differ gets one
// node under its minor rather than a stray node under its index.
func TestStageCharDevs_UsesConfiguredMinorNumber(t *testing.T) {
	skipUnlessRootLinux(t)

	h := testHost(t)
	state := testState(t)
	state.Devices = []agent.DeviceSpec{{Index: 1, MinorNumber: 3}}

	require.NoError(t, stageCharDevs(t.Context(), h, state))

	devRoot := filepath.Join(h.Root, "driver/dev")
	require.FileExists(t, filepath.Join(devRoot, "nvidia3"))
	require.NoFileExists(t, filepath.Join(devRoot, "nvidia1"))
}

// ─── Apply / Revoke ──────────────────────────────────────────────────────────

// bindMountCleanup unmounts h's driver root at test end: Apply's mount is a
// real mount on the test machine, not sandboxed to h's t.TempDir().
func bindMountCleanup(t *testing.T, h *host.Host) {
	t.Helper()
	t.Cleanup(func() { _ = fsutil.Unmount(h.RootPath("driver"), h.RunPath("nvidia/driver")) })
}

func TestApply_BindMountsTheDriverTreeOntoRunNvidiaDriver(t *testing.T) {
	skipUnlessRootLinux(t)

	h := testHost(t)
	sim := New(h)
	state := testState(t)
	ctx := t.Context()
	bindMountCleanup(t, h)

	require.NoError(t, stageNvidiaSMI(ctx, h, state))
	require.NoError(t, writeProcFS(ctx, h, state))
	require.NoError(t, writeEngineConfig(ctx, h, state))

	require.NoError(t, sim.Apply(ctx, state))
	require.True(t, sim.Ready())

	_, err := os.Lstat(h.RunPath("nvidia/driver/usr/bin/nvidia-smi"))
	require.NoError(t, err, "nvidia-smi must be visible through the bind mount at /run/nvidia/driver")
	_, err = os.Stat(h.RunPath("nvidia/driver/proc/driver/nvidia/version"))
	require.NoError(t, err, "procfs must be visible through the bind mount")
	_, err = os.Stat(h.RunPath("nvidia/driver/config/config.yaml"))
	require.NoError(t, err, "engine config must be visible through the bind mount")
}

// Regression test: a consumer (e.g. the GPU Operator validator) can already
// have /run/nvidia/driver bind-mounted before Apply runs; replacing that
// directory entry would orphan its mount permanently.
func TestApply_DoesNotReplaceAnExistingDirectoryEntry(t *testing.T) {
	skipUnlessRootLinux(t)

	h := testHost(t)
	sim := New(h)
	state := testState(t)
	ctx := t.Context()
	bindMountCleanup(t, h)

	require.NoError(t, stageNvidiaSMI(ctx, h, state))
	require.NoError(t, writeProcFS(ctx, h, state))
	require.NoError(t, writeEngineConfig(ctx, h, state))

	preexisting := h.RunPath("nvidia/driver")
	require.NoError(t, os.MkdirAll(preexisting, 0o755))
	before, err := os.Stat(preexisting)
	require.NoError(t, err)

	require.NoError(t, sim.Apply(ctx, state))

	_, err = os.Lstat(h.RunPath("nvidia/driver/usr/bin/nvidia-smi"))
	require.NoError(t, err, "content must be visible inside the pre-existing directory")

	// stat(preexisting) now resolves through the mount, to source's inode —
	// that's what a bind mount is. The invariant that actually matters is
	// that the pre-existing directory survives underneath it, unchanged:
	// unmount and confirm the same directory entry is still there.
	require.NoError(t, fsutil.Unmount(h.RootPath("driver"), preexisting))
	after, err := os.Stat(preexisting)
	require.NoError(t, err)
	require.True(t, os.SameFile(before, after),
		"Apply must not replace the /run/nvidia/driver directory entry")
}

func TestApply_IdempotentWhenAlreadyMounted(t *testing.T) {
	skipUnlessRootLinux(t)

	h := testHost(t)
	sim := New(h)
	state := testState(t)
	ctx := t.Context()
	bindMountCleanup(t, h)

	require.NoError(t, stageNvidiaSMI(ctx, h, state))
	require.NoError(t, writeProcFS(ctx, h, state))
	require.NoError(t, writeEngineConfig(ctx, h, state))

	require.NoError(t, sim.Apply(ctx, state))
	require.NoError(t, sim.Apply(ctx, state), "a second Apply must not error or stack another mount")
}

// Regression test: Apply must not mistake a mount from another owner for
// its own, or it would report Ready without ever publishing the driver tree.
func TestApply_RefusesAForeignMount(t *testing.T) {
	skipUnlessRootLinux(t)

	h := testHost(t)
	sim := New(h)
	state := testState(t)
	ctx := t.Context()
	driverRoot := h.RunPath("nvidia/driver")

	foreignSrc := t.TempDir()
	require.NoError(t, fsutil.BindMount(foreignSrc, driverRoot))
	t.Cleanup(func() { _ = fsutil.Unmount(foreignSrc, driverRoot) })

	require.NoError(t, stageNvidiaSMI(ctx, h, state))
	require.NoError(t, writeProcFS(ctx, h, state))
	require.NoError(t, writeEngineConfig(ctx, h, state))

	require.Error(t, sim.Apply(ctx, state))
	require.False(t, sim.Ready())
}

func TestRevoke_UnmountsButKeepsTheDirectory(t *testing.T) {
	skipUnlessRootLinux(t)

	h := testHost(t)
	sim := New(h)
	state := testState(t)
	ctx := t.Context()

	require.NoError(t, stageNvidiaSMI(ctx, h, state))
	require.NoError(t, writeProcFS(ctx, h, state))
	require.NoError(t, writeEngineConfig(ctx, h, state))
	require.NoError(t, sim.Apply(ctx, state))

	require.NoError(t, sim.Revoke(ctx))

	_, err := os.Lstat(h.RunPath("nvidia/driver/usr/bin/nvidia-smi"))
	require.ErrorIs(t, err, os.ErrNotExist, "content must no longer be visible once unmounted")

	// The directory entry itself must survive: removing it would reintroduce
	// the same mount-orphaning risk Apply avoids.
	_, err = os.Stat(h.RunPath("nvidia/driver"))
	require.NoError(t, err, "the /run/nvidia/driver directory must survive Revoke")
}

func TestRevoke_IdempotentWhenNotMounted(t *testing.T) {
	skipUnlessRootLinux(t)

	sim := New(testHost(t))

	require.NoError(t, sim.Revoke(t.Context()), "Revoke with nothing mounted must not error")
}

// Revoke only ever unmounts; content it never mounted is left untouched.
func TestRevoke_LeavesForeignDirectoryContentAlone(t *testing.T) {
	skipUnlessRootLinux(t)

	h := testHost(t)
	path := h.RunPath("nvidia/driver")
	require.NoError(t, fsutil.Write(filepath.Join(path, "someone-elses-file"), []byte("driver"), 0o644))

	require.NoError(t, New(h).Revoke(t.Context()))

	_, err := os.Stat(filepath.Join(path, "someone-elses-file"))
	require.NoError(t, err, "Revoke must not touch content it never mounted")
}

// Regression test: Revoke must not detach a mount another owner put at
// /run/nvidia/driver.
func TestRevoke_LeavesAForeignMountAlone(t *testing.T) {
	skipUnlessRootLinux(t)

	h := testHost(t)
	driverRoot := h.RunPath("nvidia/driver")

	foreignSrc := t.TempDir()
	require.NoError(t, fsutil.BindMount(foreignSrc, driverRoot))
	t.Cleanup(func() { _ = fsutil.Unmount(foreignSrc, driverRoot) })

	require.NoError(t, New(h).Revoke(t.Context()))

	mounted, err := fsutil.IsMounted(driverRoot)
	require.NoError(t, err)
	require.True(t, mounted, "a foreign mount must survive Revoke")
}

// ─── Discard ─────────────────────────────────────────────────────────────────

func TestDiscard_NopWhenNotReady(t *testing.T) {
	sim := New(testHost(t))

	// ready is false by default — Discard must be a no-op.
	require.NoError(t, sim.Discard(t.Context()))
}

// ─── full Stage (Linux root + NVML lib required) ─────────────────────────────

func TestStage_WritesAllSurfaces(t *testing.T) {
	skipUnlessRootLinux(t)
	skipUnlessNVMLLib(t)

	h := testHost(t)
	sim := New(h)
	state := testState(t)
	bindMountCleanup(t, h)

	require.NoError(t, sim.Stage(t.Context(), state))
	require.False(t, sim.Ready(), "Stage does not bind-mount the driver tree onto /run/nvidia/driver")
	require.NoError(t, sim.Apply(t.Context(), state))
	require.True(t, sim.Ready())

	// chardevs
	devRoot := h.RootPath("driver/dev")
	_, err := os.Stat(filepath.Join(devRoot, "nvidiactl"))
	require.NoError(t, err)

	// visible through the bind mount at /run/nvidia/driver
	_, err = os.Lstat(h.RunPath("nvidia/driver/usr/bin/nvidia-smi"))
	require.NoError(t, err)

	// NVML shim
	_, err = os.Lstat(h.RootPath("driver/usr/lib64", "libnvidia-ml.so.1"))
	require.NoError(t, err)

	// nvidia-smi
	_, err = os.Lstat(h.RootPath("driver/usr/bin/nvidia-smi"))
	require.NoError(t, err)

	// procfs
	_, err = os.Stat(h.RootPath("driver/proc/driver/nvidia/version"))
	require.NoError(t, err)

	// engine config
	_, err = os.Stat(h.RootPath("config/config.yaml"))
	require.NoError(t, err)
}

func TestStage_Idempotent(t *testing.T) {
	skipUnlessRootLinux(t)
	skipUnlessNVMLLib(t)

	h := testHost(t)
	sim := New(h)
	state := testState(t)

	require.NoError(t, sim.Stage(t.Context(), state))
	require.NoError(t, sim.Stage(t.Context(), state), "second Stage must not error")
}

// TestPruneGPUNodes_RemovesShrunkDeviceSet exercises pruneGPUNodes directly with
// plain files: pruning selects purely by name, and mknod needs root, which CI
// runners do not have.
func TestPruneGPUNodes_RemovesShrunkDeviceSet(t *testing.T) {
	devRoot := t.TempDir()
	for _, n := range []string{
		"nvidia0", "nvidia1", "nvidia2", "nvidia3",
		"nvidiactl", "nvidia-uvm", "nvidia-uvm-tools",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(devRoot, n), nil, 0o600))
	}
	// The imex simulator stages the IMEX channel tree in this same directory.
	imex := filepath.Join(devRoot, "nvidia-caps-imex-channels")
	require.NoError(t, os.MkdirAll(imex, 0o755))

	// The device set shrank from four GPUs to two.
	wanted := map[string]bool{
		"nvidia0": true, "nvidia1": true,
		"nvidiactl": true, "nvidia-uvm": true, "nvidia-uvm-tools": true,
	}
	require.NoError(t, pruneGPUNodes(devRoot, wanted))

	for _, keep := range []string{"nvidia0", "nvidia1", "nvidiactl", "nvidia-uvm", "nvidia-uvm-tools"} {
		require.FileExists(t, filepath.Join(devRoot, keep))
	}
	for _, gone := range []string{"nvidia2", "nvidia3"} {
		require.NoFileExists(t, filepath.Join(devRoot, gone),
			"stale GPU node %s must be pruned", gone)
	}
	// The nvidia prefix alone must not be grounds for deletion — this tree
	// belongs to the imex simulator, not to gpudriver.
	require.DirExists(t, imex, "IMEX channel tree must survive pruning")
}

// TestStageCharDevs_PrunesShrunkDeviceSet guards the call site, not just the
// helper: stageCharDevs must prune GPU nodes a larger device set left behind.
func TestStageCharDevs_PrunesShrunkDeviceSet(t *testing.T) {
	skipUnlessRootLinux(t)

	h := testHost(t)
	devRoot := h.RootPath("driver/dev")
	require.NoError(t, os.MkdirAll(devRoot, 0o755))

	// A previous, larger device set left four GPU nodes behind.
	for i, n := range []string{"nvidia0", "nvidia1", "nvidia2", "nvidia3"} {
		require.NoError(t, fsutil.Mknod(filepath.Join(devRoot, n), 195, uint32(i)))
	}

	state := &agent.State{Devices: []agent.DeviceSpec{
		{Index: 0, MinorNumber: 0},
		{Index: 1, MinorNumber: 1},
	}}
	require.NoError(t, stageCharDevs(t.Context(), h, state))

	require.FileExists(t, filepath.Join(devRoot, "nvidia0"))
	require.FileExists(t, filepath.Join(devRoot, "nvidia1"))
	require.NoFileExists(t, filepath.Join(devRoot, "nvidia2"))
	require.NoFileExists(t, filepath.Join(devRoot, "nvidia3"))
}

const hostProcModulesLine = "xfs 1556480 2 - Live 0x0000000000000000\n"

func writeKernelModule(t *testing.T, h *host.Host, name string, attrs map[string]string) {
	t.Helper()
	dir := h.SysPath(kernelSysModuleDir, name)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	for attr, val := range attrs {
		require.NoError(t, os.WriteFile(filepath.Join(dir, attr), []byte(val), 0o444))
	}
}

// withProcModules points the module reader at a fixture and restores it, the
// way the ib and pcibus stage tests retarget their own host paths.
func withProcModules(t *testing.T, body string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "modules")
	require.NoError(t, os.WriteFile(path, []byte(body), 0o644))
	retargetProcModules(t, path)
}

func retargetProcModules(t *testing.T, path string) {
	t.Helper()
	orig := kernelProcModules
	kernelProcModules = path
	t.Cleanup(func() { kernelProcModules = orig })
}

func TestWriteKernelModules_WritesBothSurfaces(t *testing.T) {
	h := testHost(t)
	withProcModules(t, hostProcModulesLine)
	writeKernelModule(t, h, "xfs", map[string]string{"refcnt": "2\n", "coresize": "1556480\n"})

	state := testState(t)
	require.NoError(t, writeKernelModules(t.Context(), h, state))

	procModules, err := os.ReadFile(filepath.Join(h.Root, kmod.ProcModulesRelPath))
	require.NoError(t, err)
	require.Contains(t, string(procModules), "xfs 1556480 2")
	require.Contains(t, string(procModules), "nvidia 62312448 4 nvidia_uvm,")

	refcnt, err := os.ReadFile(filepath.Join(h.Root, kmod.SysModuleRelPath, kmod.NVIDIA, "refcnt"))
	require.NoError(t, err)
	require.Equal(t, "4\n", string(refcnt))

	version, err := os.ReadFile(filepath.Join(h.Root, kmod.SysModuleRelPath, kmod.NVIDIA, "version"))
	require.NoError(t, err)
	require.Equal(t, state.Software.DriverVersion+"\n", string(version))

	hostRefcnt, err := os.ReadFile(filepath.Join(h.Root, kmod.SysModuleRelPath, "xfs", "refcnt"))
	require.NoError(t, err)
	require.Equal(t, "2\n", string(hostRefcnt),
		"a host module must keep its own refcnt so lsmod columns stay correct")
}

// internal/kmod covers the gate itself. This covers the wiring: the surface
// must follow the node shape, not a constant.
func TestWriteKernelModules_ServesTheFabricModulesWhenTheShapeEnablesIB(t *testing.T) {
	h := testHost(t)
	withProcModules(t, hostProcModulesLine)

	state := testState(t)
	state.NodeShape.Network.IBEnabled = true
	require.NoError(t, writeKernelModules(t.Context(), h, state))

	for _, name := range []string{kmod.NVIDIAPeermem, kmod.MLX5Core} {
		require.DirExists(t, filepath.Join(h.Root, kmod.SysModuleRelPath, name),
			"%s must reach the served tree when the node shape enables InfiniBand", name)
	}

	refcnt, err := os.ReadFile(filepath.Join(h.Root, kmod.SysModuleRelPath, kmod.NVIDIA, "refcnt"))
	require.NoError(t, err)
	require.Equal(t, "5\n", string(refcnt), "nvidia_peermem joins the holders under IB")

	require.FileExists(t,
		filepath.Join(h.Root, kmod.SysModuleRelPath, kmod.NVIDIA, "holders", kmod.NVIDIAPeermem))
}

func TestWriteKernelModules_KeepsBuiltInModules(t *testing.T) {
	h := testHost(t)
	withProcModules(t, hostProcModulesLine)
	writeKernelModule(t, h, "block", nil)
	require.NoError(t, os.MkdirAll(h.SysPath(kernelSysModuleDir, "block", "parameters"), 0o755))
	require.NoError(t, os.WriteFile(
		h.SysPath(kernelSysModuleDir, "block", "parameters", "events_dfl_poll_msecs"), []byte("0\n"), 0o444))

	require.NoError(t, writeKernelModules(t.Context(), h, testState(t)))

	param, err := os.ReadFile(filepath.Join(h.Root, kmod.SysModuleRelPath, "block", "parameters", "events_dfl_poll_msecs"))
	require.NoError(t, err)
	require.Equal(t, "0\n", string(param))

	procModules, err := os.ReadFile(filepath.Join(h.Root, kmod.ProcModulesRelPath))
	require.NoError(t, err)
	require.NotContains(t, string(procModules), "block ",
		"a built-in module has no /proc/modules line")
}

func TestWriteKernelModules_ToleratesAnAbsentSource(t *testing.T) {
	h := testHost(t)
	retargetProcModules(t, filepath.Join(t.TempDir(), "absent"))

	require.NoError(t, writeKernelModules(t.Context(), h, testState(t)))

	require.FileExists(t, filepath.Join(h.Root, kmod.SysModuleRelPath, kmod.NVIDIA, "refcnt"))
	require.FileExists(t, filepath.Join(h.Root, kmod.ProcModulesRelPath))
	require.FileExists(t, filepath.Join(h.Root, kmod.LsmodRelPath))
}

func TestWriteKernelModules_ConvergesWhenAHostModuleUnloads(t *testing.T) {
	h := testHost(t)
	withProcModules(t, hostProcModulesLine)
	writeKernelModule(t, h, "xfs", map[string]string{"refcnt": "2\n", "coresize": "1556480\n"})

	require.NoError(t, writeKernelModules(t.Context(), h, testState(t)))
	require.DirExists(t, filepath.Join(h.Root, kmod.SysModuleRelPath, "xfs"))

	require.NoError(t, os.RemoveAll(h.SysPath(kernelSysModuleDir, "xfs")))
	require.NoError(t, writeKernelModules(t.Context(), h, testState(t)))

	require.NoDirExists(t, filepath.Join(h.Root, kmod.SysModuleRelPath, "xfs"))
	require.FileExists(t, filepath.Join(h.Root, kmod.SysModuleRelPath, kmod.NVIDIA, "refcnt"))
}

func TestDiscard_ClearsEveryModuleSurface(t *testing.T) {
	h := testHost(t)
	withProcModules(t, hostProcModulesLine)
	writeKernelModule(t, h, "xfs", map[string]string{"coresize": "1556480\n"})

	sim := New(h)
	require.NoError(t, writeKernelModules(t.Context(), h, testState(t)))
	sim.ready.Store(true)

	moduleTree := filepath.Join(h.Root, kmod.SysModuleRelPath)
	before, err := os.Stat(moduleTree)
	require.NoError(t, err)

	require.NoError(t, sim.Discard(t.Context()))

	after, err := os.Stat(moduleTree)
	require.NoError(t, err, "the mount source directory must outlive Discard")
	require.True(t, os.SameFile(before, after), "a served container holds this inode")

	entries, err := os.ReadDir(moduleTree)
	require.NoError(t, err)
	require.Empty(t, entries, "everything below it goes")

	require.NoFileExists(t, filepath.Join(h.Root, kmod.ProcModulesRelPath),
		"proc/modules is served by the redirect, not a mount, so Discard removes it")
	require.NoFileExists(t, filepath.Join(h.Root, kmod.LsmodRelPath),
		"the script goes with the other staged files, as nvidia-smi does")
}
