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

// Package engine is the pure-Go mock NVML runtime driving the mocknvml bridge.
package engine

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"

	"sigs.k8s.io/yaml"
)

var (
	configCache     *Config
	configCachePath string
	configCacheMu   sync.Mutex
)

// cdiConfigPath is where the nvidia.com/gpu CDI spec mounts the node's config
// directory. A variable so tests can point it at a file they own.
var cdiConfigPath = "/etc/nvml-mock/config.yaml"

// nriConfigPath is the config the NRI plugin names in MOCK_NVML_CONFIG, under
// its default container overlay path. A variable so tests can point it at a
// file they own.
var nriConfigPath = "/opt/nvml-mock/driver/config/config.yaml"

// ClearConfigCache clears the cached configuration.
// Use in tests to ensure clean state between test runs.
func ClearConfigCache() {
	configCacheMu.Lock()
	defer configCacheMu.Unlock()
	configCache = nil
	configCachePath = ""
}

// Config holds configuration for the mock engine
type Config struct {
	NumDevices    int
	DriverVersion string

	// YAMLConfig holds the parsed YAML configuration (nil if not using YAML)
	YAMLConfig *YAMLConfig

	// NVLinkDomain is where the topology document places this node in its
	// NVLink clique. The zero value is a node alone in its domain.
	NVLinkDomain NVLinkDomainPlacement
}

// NVLinkDomainPlacement is this node's place among the nodes of its NVLink
// clique: the GPUs that reach each other over NVLink, which is what the NVLE
// remap table and the GPUs' ALIDs cover.
type NVLinkDomainPlacement struct {
	// Nodes is how many nodes the clique holds; zero counts as one.
	Nodes int
	// Position is this node's zero-based index among them.
	Position int
}

// DefaultConfig returns the default configuration
func DefaultConfig() *Config {
	return &Config{
		NumDevices:    8,            // Default to DGX A100 behavior
		DriverVersion: "550.163.01", // Must match nvidia-smi version
	}
}

// LoadConfig loads configuration from YAML file (if specified) or environment variables.
// Results are cached - subsequent calls with the same config path return cached config.
//
// The config path comes from resolveConfigPath; without one, env vars and
// defaults apply.
func LoadConfig() *Config {
	configPath := resolveConfigPath()

	configCacheMu.Lock()
	defer configCacheMu.Unlock()

	// Return cached config if path matches
	if configCache != nil && configCachePath == configPath {
		return configCache
	}

	config := DefaultConfig()

	// Check for YAML config file first
	if configPath != "" {
		yamlConfig, err := LoadYAMLConfig(configPath)
		if err == nil {
			applyYAMLConfig(config, yamlConfig, configPath)
			return config
		}
		// Log visible warning since user explicitly requested this config file
		warnLog("Failed to load YAML config from %s: %v, falling back to defaults\n", configPath, err)
	}

	// Fall back to environment variable overrides
	if num := os.Getenv("MOCK_NVML_NUM_DEVICES"); num != "" {
		if val, err := strconv.Atoi(num); err == nil && val >= 0 {
			config.NumDevices = val
		}
	}

	if ver := os.Getenv("MOCK_NVML_DRIVER_VERSION"); ver != "" {
		config.DriverVersion = ver
	}

	debugLog("[CONFIG] Using env/default config: %d devices, driver %s\n", config.NumDevices, config.DriverVersion)

	// Cache the config
	configCache = config
	configCachePath = configPath
	return config
}

// applyYAMLConfig populates config from a successfully-loaded YAMLConfig and
// primes the LoadConfig cache. Callers only reach this once LoadYAMLConfig
// returned nil error, so the YAML values are trusted here — the fall-back /
// env-var branches stay in LoadConfig itself.
func applyYAMLConfig(config *Config, yamlConfig *YAMLConfig, configPath string) {
	config.YAMLConfig = yamlConfig
	// Apply system-level config from YAML
	config.DriverVersion = yamlConfig.System.DriverVersion
	config.NumDevices = yamlDeviceCount(yamlConfig)

	// Topology overlay: when a cluster-level topology ConfigMap is
	// mounted into the pod we look up the current Kubernetes node
	// (NODE_NAME) and override the fabric cluster UUID / clique ID
	// on the YAML defaults so every device on this node reports
	// the correct ComputeDomain identity. Nodes not present in the
	// topology fall through to the YAML-default fabric config (or
	// to NOT_SUPPORTED when none is set, matching non-GB200 GPUs).
	config.NVLinkDomain = applyTopologyOverlay(yamlConfig, configPath)

	debugLog("[CONFIG] Loaded YAML config: %d devices, driver %s\n", config.NumDevices, config.DriverVersion)

	configCache = config
	configCachePath = configPath
}

// topologyPath returns the first topology document applyTopologyOverlay reads,
// or "" when there is none. An explicit MOCK_TOPOLOGY_CONFIG is the only
// candidate when set.
func topologyPath(configPath string) string {
	if explicit := os.Getenv("MOCK_TOPOLOGY_CONFIG"); explicit != "" {
		if _, err := os.Stat(explicit); err != nil {
			return ""
		}
		return explicit
	}
	candidates := []string{"/config/topology.yaml"}
	if configPath != "" {
		candidates = append(candidates, filepath.Join(filepath.Dir(configPath), "topology.yaml"))
	}
	for _, candidate := range candidates {
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}
	return ""
}

// ConfigOverridePathFor resolves the runtime overrides file path from the resolved
// config path. MOCK_NVML_OVERRIDES wins; otherwise overrides.yaml sits next to
// config.yaml. Returns "" when no config path is known.
func ConfigOverridePathFor(configPath string) string {
	if p := os.Getenv("MOCK_NVML_OVERRIDES"); p != "" {
		return p
	}
	if configPath == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(configPath), "overrides.yaml")
}

// resolveConfigPath returns the config file this process should load, or ""
// when there is none:
//  1. MOCK_NVML_CONFIG env var (explicit path)
//  2. Auto-discover from /proc/self/maps (Linux only)
//  3. cdiConfigPath, when that file exists
//  4. nriConfigPath, when that file exists
//
// Step 3 serves containers given the library through the nvidia.com/gpu CDI
// spec: the toolkit resolving it applies the spec's mounts but drops its env
// (#747), and it mounts the library at /usr/lib64, outside the driver root
// that maps discovery walks up to. Step 4 serves processes in an NRI-served
// container whose launcher rebuilt the environment, such as a Slurm job, which
// gets the env of whoever ran srun rather than of the slurmd it runs under.
func resolveConfigPath() string {
	if configPath := os.Getenv("MOCK_NVML_CONFIG"); configPath != "" {
		return configPath
	}
	if configPath := discoverConfigPath(); configPath != "" {
		return configPath
	}
	if _, err := os.Stat(cdiConfigPath); err == nil {
		debugLog("[CONFIG] Using CDI-mounted config at %s\n", cdiConfigPath)
		return cdiConfigPath
	}
	if _, err := os.Stat(nriConfigPath); err == nil {
		debugLog("[CONFIG] Using NRI-mounted config at %s\n", nriConfigPath)
		return nriConfigPath
	}
	return ""
}

// discoverConfigPath attempts to locate the config file by reading /proc/self/maps
// to find the path of the loaded mock NVML .so, then navigating to the config directory.
//
// Expected layout:
//
//	.so at:     <driver_root>/usr/lib64/libnvidia-ml.so.<version>
//	config at:  <driver_root>/config/config.yaml
//
// Returns empty string if auto-discovery is not possible (non-Linux, file not found).
//
//nolint:cyclop // existing complexity; refactor deferred
func discoverConfigPath() string {
	if runtime.GOOS != "linux" {
		return ""
	}

	f, err := os.Open("/proc/self/maps")
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.Contains(line, "libnvidia-ml.so") {
			continue
		}
		// /proc/self/maps format: addr-addr perms offset dev inode   pathname
		fields := strings.Fields(line)
		if len(fields) < 6 {
			continue
		}
		// The last field is normally the pathname, but after file replacement
		// (e.g. library upgrade) it can be "pathname (deleted)". In that case
		// the absolute path is the second-to-last field.
		soPath := fields[len(fields)-1]
		if soPath == "(deleted)" && len(fields) >= 7 {
			soPath = fields[len(fields)-2]
		}
		if !strings.HasPrefix(soPath, "/") {
			continue
		}
		// Navigate from <driver_root>/usr/lib64/libnvidia-ml.so.* to <driver_root>/config/config.yaml
		libDir := filepath.Dir(soPath)                   // .../usr/lib64
		driverRoot := filepath.Dir(filepath.Dir(libDir)) // .../driver_root
		configPath := filepath.Join(driverRoot, "config", "config.yaml")
		if _, err := os.Stat(configPath); err == nil {
			debugLog("[CONFIG] Auto-discovered config at %s\n", configPath)
			return configPath
		}
	}
	if err := scanner.Err(); err != nil {
		debugLog("[CONFIG] Error scanning /proc/self/maps: %v\n", err)
	}
	return ""
}

// LoadYAMLConfig loads and parses a YAML configuration file
func LoadYAMLConfig(path string) (*YAMLConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading config file: %w", err)
	}

	var config YAMLConfig
	if err := yaml.Unmarshal(data, &config); err != nil {
		return nil, fmt.Errorf("parsing YAML config: %w", err)
	}

	// Before validation, so a table that arrived from its own file is checked
	// by the same rules as one declared inline.
	if err := ApplyMIGProfilesOverlay(&config, path); err != nil {
		return nil, fmt.Errorf("resolving MIG profile table: %w", err)
	}

	// Validate config
	if err := validateYAMLConfig(&config); err != nil {
		return nil, fmt.Errorf("validating config: %w", err)
	}

	return &config, nil
}

// ValidateConfig checks a profile by the rules LoadYAMLConfig applies, for
// callers that hold a decoded config rather than a path.
//
// The node agent is why this is exported: it stages the document this library
// later loads, and a profile it accepts that LoadYAMLConfig then rejects does
// not surface as an error, because LoadConfig answers a rejected profile with
// DefaultConfig. The node would simulate eight A100s while the devices,
// capability nodes and CDI entries staged beside the config describe the board
// the profile named.
func ValidateConfig(config *YAMLConfig) error {
	return validateYAMLConfig(config)
}

// validateYAMLConfig performs basic validation on the loaded config
func validateYAMLConfig(config *YAMLConfig) error {
	if config.Version == "" {
		return errors.New("config version is required")
	}

	if config.System.DriverVersion == "" {
		return errors.New("system.driver_version is required")
	}

	// Validate device indices are unique
	seen := make(map[int]bool)
	for _, dev := range config.Devices {
		if seen[dev.Index] {
			return fmt.Errorf("duplicate device index: %d", dev.Index)
		}
		seen[dev.Index] = true
	}

	for _, validate := range []func(*YAMLConfig) error{
		ValidateMinorNumbers,
		ValidateUniqueBDFs,
		validateDeviceUUIDs,
		validateDeviceIdentifiers,
		validateMIGConfigs,
		validateGPUOperationModes,
		validateAPIRestrictions,
		validateTargetTemperatureRanges,
		validateBoardIDs,
		validateFabricCliques,
		validateCoCo,
		validateVGPUConfig,
		validateP2PStatus,
	} {
		if err := validate(config); err != nil {
			return err
		}
	}
	return nil
}

// validateMIGConfigs checks the board-wide MIG block and every per-device one.
func validateMIGConfigs(config *YAMLConfig) error {
	if err := validateMIGConfig(config.DeviceDefaults.MIG); err != nil {
		return fmt.Errorf("device_defaults.mig: %w", err)
	}
	for _, dev := range config.Devices {
		if err := validateMIGConfig(dev.MIG); err != nil {
			return fmt.Errorf("devices[index=%d].mig: %w", dev.Index, err)
		}
	}
	return nil
}

// validateMIGConfig rejects a MIG block that cannot mean anything, so a typo
// in a profile is a load error the operator sees rather than a device that
// quietly comes up unpartitioned.
//
// Whether the board actually offers a named profile is not checked here: that
// needs the device's resolved name and memory, which only exist once the
// device is built.
func validateMIGConfig(mig *MIGConfig) error {
	if mig == nil {
		return nil
	}

	if err := validateMIGSupportedProfiles(mig.SupportedProfiles, mig.MaxGPUInstances); err != nil {
		return err
	}

	if err := validateMIGMode("mode_current", mig.ModeCurrent); err != nil {
		return err
	}
	if err := validateMIGMode("mode_pending", mig.ModePending); err != nil {
		return err
	}
	if mig.MaxGPUInstances < 0 {
		return errors.New("max_gpu_instances cannot be negative")
	}

	if err := validateMIGGPUInstanceDecls(mig.GPUInstances); err != nil {
		return err
	}
	if mig.Instances != nil {
		if err := validateMIGInstances(*mig.Instances); err != nil {
			return err
		}
	}
	return nil
}

// validateMIGSupportedProfiles rejects a declared profile table that cannot
// describe the board it is declared on.
//
// Every rejection refuses the whole document rather than dropping the row, and
// names the offending value. This is the rationale the checks below and their
// tests share: a table one row short is a board that partitions differently
// from what it advertises, behind an NVML surface that still answers every
// call successfully, and nothing in that surface leads a consumer back to the
// profile YAML.
func validateMIGSupportedProfiles(profiles []MIGProfileSpec, maxGPUInstances int) error {
	if len(profiles) == 0 {
		return nil
	}

	// A declared table needs a board width to place its partitions on, and
	// NVML's widest GPU instance profile spans eight slices. Beyond that no
	// profile could occupy the extra slices, so the document is malformed
	// rather than describing a board the code has yet to learn about.
	// Validating the width first is what lets the rows below be bounded
	// against it.
	if maxGPUInstances < 1 || maxGPUInstances > maxGPUInstanceSlices {
		return fmt.Errorf("max_gpu_instances must be between 1 and %d when supported_profiles is declared, got %d",
			maxGPUInstanceSlices, maxGPUInstances)
	}

	seenProfiles := make(map[string]struct{}, len(profiles))
	seenNames := make(map[string]struct{}, len(profiles))
	seenIDs := make(map[int]string, len(profiles))
	for i, spec := range profiles {
		// The name is checked here rather than alongside the other required
		// fields because it is what locates every other rejection of the row.
		if spec.Name == "" {
			return fmt.Errorf("supported_profiles[%d]: name is required", i)
		}
		if err := validateMIGProfileSpec(spec, maxGPUInstances); err != nil {
			return fmt.Errorf("supported_profiles[%d] (%s): %w", i, spec.Name, err)
		}
		if _, dup := seenProfiles[spec.NVMLProfile]; dup {
			return fmt.Errorf("supported_profiles[%d] (%s): nvml_profile %q is declared twice",
				i, spec.Name, spec.NVMLProfile)
		}
		// Display names are deduplicated as well as profiles, even though the
		// table itself is keyed on the profile: go-nvlib derives the
		// nvidia.com/mig-<name> resource name from the display name, so two
		// rows sharing one publish a Kubernetes resource that resolves to
		// either of them.
		if _, dup := seenNames[spec.Name]; dup {
			return fmt.Errorf("supported_profiles[%d]: name %q is declared twice", i, spec.Name)
		}
		// The reported id is what `nvidia-smi mig -cgi <id>` names, so two
		// rows sharing one leave that command creating either partition. The
		// ids used to come from a table per published listing, which could not
		// collide; now each row states its own, and the id a row that forgets
		// the key publishes — 0 — is the one a real full-board profile
		// publishes too.
		if other, dup := seenIDs[spec.ProfileID]; dup {
			return fmt.Errorf("supported_profiles[%d] (%s): profile_id %d is already declared by %q",
				i, spec.Name, spec.ProfileID, other)
		}
		seenProfiles[spec.NVMLProfile] = struct{}{}
		seenNames[spec.Name] = struct{}{}
		seenIDs[spec.ProfileID] = spec.Name
	}
	return nil
}

// maxGPUInstanceSlices is the widest board a profile document may declare.
// NVML's widest GPU instance profile is GPU_INSTANCE_PROFILE_8_SLICE, so a
// board claiming more compute slices than that is a malformed document rather
// than a board the code has yet to learn about — there is no profile that
// could occupy the extra slices.
//
// It is also what keeps the doubling in nextPowerOfTwo below in range for any
// width a document can contain.
const maxGPUInstanceSlices = 8

// validateMIGProfileSpec rejects a row that advertises a profile nothing can be
// created from: a partition wider than its board or holding no memory has
// nowhere to sit, and a row claiming more instances than fit claims partitions
// that cannot all exist.
//
// The span a row occupies is read off its NVML profile rather than declared,
// so what is bounded here is the board: a 7-slice partition has no room on a
// 4-slice board, whatever NVML could address.
//
// The caller locates the row it passes, so these messages carry the offending
// value alone.
func validateMIGProfileSpec(spec MIGProfileSpec, maxGPUInstances int) error {
	// The enum is resolved before anything derived from it is checked, so that
	// a row naming a profile NVML has never had is reported as that, rather
	// than as a geometry the name never had in the first place.
	profileEnum, ok := gpuInstanceProfileEnum(spec.NVMLProfile)
	if !ok {
		return fmt.Errorf("unknown nvml_profile %q", spec.NVMLProfile)
	}
	span, mapped := gpuInstanceSliceCount(profileEnum)
	// No document reaches this while gpuInstanceProfileEnums and
	// gpuInstanceSliceCount agree on these profiles, which the enum table's
	// guard test asserts. It stays because a later edit to either can break
	// that agreement, and because it is what keeps the divisor below nonzero.
	if !mapped {
		return fmt.Errorf("nvml_profile %q has no known slice count", spec.NVMLProfile)
	}
	// The enum itself confines the span to 1..8, so the open question is
	// whether the profile fits this board: a partition spanning the whole
	// board is legal — 7g.40gb is the A100's widest profile — and one slice
	// wider than the board has nowhere to sit.
	if span > maxGPUInstances {
		return fmt.Errorf("nvml_profile %q spans %d slices, more than the %d max_gpu_instances this board is wide",
			spec.NVMLProfile, span, maxGPUInstances)
	}
	if err := validateDeclaredSliceCount(spec.Slices, span, spec.NVMLProfile); err != nil {
		return err
	}
	if spec.MemoryMB == 0 {
		return errors.New("memory_mb must be greater than 0")
	}
	if err := validateMIGProfileMemoryMatchesName(spec); err != nil {
		return err
	}
	// A 2-slice profile fits a 7-slice board three times, not seven.
	if fits := maxGPUInstances / span; spec.Instances < 1 || spec.Instances > fits {
		return fmt.Errorf("instances must be between 1 and %d for a %d-slice profile on a %d-slice board, got %d",
			fits, span, maxGPUInstances, spec.Instances)
	}
	return validateMIGProfileGeometry(spec, span, maxGPUInstances)
}

// validateMIGProfileGeometry refuses a row that does not describe where its
// partition sits and what can run inside it.
//
// A row describes its partition completely or not at all. Nothing computes the
// geometry a row leaves out any more, so an empty list is not a default — it
// is a partition with nowhere to sit, or a GPU instance that can hold no
// compute instance, behind an NVML surface that still answers every call
// successfully. Naming the missing key is what a half-written board gets
// instead of one that looks fine until something tries to partition it.
func validateMIGProfileGeometry(spec MIGProfileSpec, span, maxGPUInstances int) error {
	if len(spec.Placements) == 0 {
		return errors.New("placements is required: a profile that declares no placement has nowhere on the board to sit")
	}
	if err := validateMIGPlacements(spec.Placements, maxGPUInstances); err != nil {
		return err
	}
	if len(spec.ComputeInstances) == 0 {
		return errors.New("compute_instances is required: a profile that declares none offers no compute instance to run on")
	}
	return validateMIGComputeInstances(spec.ComputeInstances, span)
}

// validateDeclaredSliceCount cross-checks a declared width against the width
// the NVML enum it is declared beside already carries.
//
// The enum knows its own span, so the declared count is a second reading of
// one fact rather than a second source for it. Without the check a row could
// bind the 7-slice enum and call itself one slice wide: every bound computed
// from the declared count would treat it as a 1g while the partition it
// creates takes seven sevenths of the board.
//
// Zero means nothing is declared, and the span the enum already carries
// stands in. The width is the one piece of geometry an enum does state, so
// reading it from there is a lookup rather than a derivation.
func validateDeclaredSliceCount(declared, span int, nvmlProfile string) error {
	if declared != 0 && declared != span {
		return fmt.Errorf("slices %d disagrees with the %d slices nvml_profile %q spans",
			declared, span, nvmlProfile)
	}
	return nil
}

// validateMIGPlacements refuses a placement list that would put a partition
// where the board cannot hold it. It computes nothing the row left out; the
// caller has already refused a row that declared no placement at all.
//
// The checks encode the geometry a board partitions by:
//
//   - Start and Size are memory units, of which a board has the next power of
//     two at or above its width, so the bound is eight on a 7-slice board and
//     a 7g placement of size 8 is in range while a 1g at start 6 of size 4 is
//     not. The sum is widened before the comparison so a start near the top of
//     uint32 cannot wrap past the bound.
//   - Size is a power of two because the units divide the board exactly. That
//     is what lets a 1g, a 2g and a 3g placement coexist without a partial
//     overlap, and it makes a size of zero — a slot holding nothing — fall out
//     of the same check.
//   - Start is aligned to its own Size, which is the rule that keeps the rows
//     of one profile apart. Every row here is the same width, so distinct
//     starts alone do not separate them: {1, 2} and {2, 2} repeat no offset
//     and still share unit 2. Aligned starts of equal size either coincide or
//     do not meet at all, so this plus the check below leaves no overlap to
//     look for.
//   - Two placements at one offset advertise a single slot twice, so a
//     consumer enumerating them sees room for two partitions where the board
//     has room for one.
func validateMIGPlacements(placements []MIGPlacementSpec, maxGPUInstances int) error {
	memoryUnits := nextPowerOfTwo(maxGPUInstances)
	seen := make(map[uint32]struct{}, len(placements))
	for i, p := range placements {
		if p.Size == 0 || p.Size&(p.Size-1) != 0 {
			return fmt.Errorf("placements[%d]: size %d is not a power of two", i, p.Size)
		}
		// Bounds before alignment: a placement can breach both, and running
		// past the end of the board is the more fundamental complaint.
		if uint64(p.Start)+uint64(p.Size) > uint64(memoryUnits) {
			return fmt.Errorf("placements[%d]: start %d plus size %d runs past the %d memory units a %d-slice board has",
				i, p.Start, p.Size, memoryUnits, maxGPUInstances)
		}
		if p.Start%p.Size != 0 {
			return fmt.Errorf("placements[%d]: start %d is not aligned to size %d", i, p.Start, p.Size)
		}
		if _, dup := seen[p.Start]; dup {
			return fmt.Errorf("placements[%d]: start %d is declared twice", i, p.Start)
		}
		seen[p.Start] = struct{}{}
	}
	return nil
}

// nextPowerOfTwo returns the smallest power of two at or above n, and 1 for
// any n below 1. It converts a board's compute-slice count into the number of
// memory units its placements are measured in.
//
// Callers must bound n. The result is reached by doubling up from 1, so for an
// n within a factor of two of the largest int the doubling overflows to
// negative and then to zero and the loop never ends. Computing it as
// 1 << bits.Len(uint(n-1)) overflows on the same inputs, so the bound has to
// come from the caller rather than from here — which is what
// maxGPUInstanceSlices is checked before any of this runs.
func nextPowerOfTwo(n int) int {
	p := 1
	for p < n {
		p *= 2
	}
	return p
}

// validateMIGComputeInstances refuses a compute-instance listing that could
// not exist inside the GPU instance declaring it.
//
// Widths go through validateDeclaredSliceCount like the GPU instance's own,
// and are then bounded by the GPU instance: a 4c compute
// instance inside a 2g partition has nowhere to sit, and more compute
// instances than fit claim partitions that cannot all exist. The table is
// keyed on the enum, so a profile named twice would collapse to one entry and
// advertise a listing one row short of what the YAML reads as.
//
// As with the placements, the caller has already refused a row whose listing
// is empty, so what is checked here is a listing that exists.
func validateMIGComputeInstances(computeInstances []MIGComputeInstanceSpec, giSlices int) error {
	seen := make(map[string]struct{}, len(computeInstances))
	for i, ci := range computeInstances {
		ciEnum, ok := computeInstanceProfileEnum(ci.NVMLProfile)
		if !ok {
			return fmt.Errorf("compute_instances[%d]: unknown nvml_profile %q", i, ci.NVMLProfile)
		}
		span, mapped := computeInstanceSliceCount(ciEnum)
		// Unreachable while computeInstanceProfileEnums and
		// computeInstanceSliceCount agree, which a guard test asserts. It
		// stays because it is what keeps the divisor below nonzero.
		if !mapped {
			return fmt.Errorf("compute_instances[%d]: nvml_profile %q has no known slice count",
				i, ci.NVMLProfile)
		}
		if err := validateDeclaredSliceCount(ci.Slices, span, ci.NVMLProfile); err != nil {
			return fmt.Errorf("compute_instances[%d]: %w", i, err)
		}
		if span > giSlices {
			return fmt.Errorf("compute_instances[%d]: nvml_profile %q spans %d slices, more than the %d its GPU instance spans",
				i, ci.NVMLProfile, span, giSlices)
		}
		if fits := giSlices / span; ci.Instances < 1 || ci.Instances > fits {
			return fmt.Errorf("compute_instances[%d]: instances must be between 1 and %d for a %d-slice compute instance in a %d-slice GPU instance, got %d",
				i, fits, span, giSlices, ci.Instances)
		}
		if _, dup := seen[ci.NVMLProfile]; dup {
			return fmt.Errorf("compute_instances[%d]: nvml_profile %q is declared twice", i, ci.NVMLProfile)
		}
		seen[ci.NVMLProfile] = struct{}{}
	}
	return nil
}

// migProfileNameSize reads the GB figure out of a profile name — the 139 in
// "3g.139gb", suffixes and all.
var migProfileNameSize = regexp.MustCompile(`^\d+g\.(\d+)gb`)

// validateMIGProfileMemoryMatchesName refuses a row whose declared memory
// contradicts the size its own name advertises.
//
// The two are independent literals in the YAML, and only the full-board row is
// checked arithmetically anywhere else, so without this a row can read
// `name: 3g.139gb` beside `memory_mb: 92160` — a partition advertising 139 GB
// and handing over 90 — with every test still green.
//
// The comparison is loose on purpose. A name is the raw allocation rounded up
// to a fraction of the board, and a board holds some memory back, so the two
// never match exactly: an A100's 1g.5gb holds 4864 MiB and an A30's 4g.24gb
// holds 23344, 1.2 GiB short. The shortfall scales with the partition, so the
// slack does too, with a floor for the small ones.
//
// A name that does not spell a size is left alone: nothing else constrains the
// spelling, and inventing a constraint here would refuse a board whose
// partitions NVIDIA names some other way.
func validateMIGProfileMemoryMatchesName(spec MIGProfileSpec) error {
	match := migProfileNameSize.FindStringSubmatch(spec.Name)
	if match == nil {
		return nil
	}
	namedGB, err := strconv.ParseUint(match[1], 10, 64)
	if err != nil {
		return fmt.Errorf("name %q advertises a size that is not a number", spec.Name)
	}

	namedMB := namedGB * 1024
	slack := max(namedMB/16, 1024)
	if spec.MemoryMB+slack < namedMB || spec.MemoryMB > namedMB+slack {
		return fmt.Errorf("memory_mb %d does not hold the %d GB the name %q advertises",
			spec.MemoryMB, namedGB, spec.Name)
	}
	return nil
}

func validateMIGGPUInstanceDecls(gpuInstances []MIGGPUInstanceConfig) error {
	for i, gi := range gpuInstances {
		if err := validateMIGProfileRef(gi.Profile, gi.ProfileID); err != nil {
			return fmt.Errorf("gpu_instances[%d]: %w", i, err)
		}
		if gi.Count < 0 {
			return fmt.Errorf("gpu_instances[%d]: count cannot be negative, got %d", i, gi.Count)
		}
		for j, ci := range gi.ComputeInstances {
			if err := validateMIGProfileRef(ci.Profile, ci.ProfileID); err != nil {
				return fmt.Errorf("gpu_instances[%d].compute_instances[%d]: %w", i, j, err)
			}
			if ci.Count < 0 {
				return fmt.Errorf("gpu_instances[%d].compute_instances[%d]: count cannot be negative, got %d", i, j, ci.Count)
			}
		}
	}
	return nil
}

func validateMIGInstances(instances []MIGGPUInstanceRecord) error {
	seen := make(map[uint32]bool, len(instances))
	for i, gi := range instances {
		if seen[gi.ID] {
			return fmt.Errorf("instances[%d]: duplicate GPU instance id %d", i, gi.ID)
		}
		seen[gi.ID] = true
		if err := validateMIGProfileRef(gi.Profile, gi.ProfileID); err != nil {
			return fmt.Errorf("instances[%d]: %w", i, err)
		}
		if gi.PlacementStart != nil && *gi.PlacementStart < 0 {
			return fmt.Errorf("instances[%d]: placement_start cannot be negative, got %d", i, *gi.PlacementStart)
		}
		// Scoped rather than skipped with a continue, so a later check on the
		// instance itself still runs for a record that omits the key.
		if gi.ComputeInstances != nil {
			ciSeen := make(map[uint32]bool, len(*gi.ComputeInstances))
			for j, ci := range *gi.ComputeInstances {
				if ciSeen[ci.ID] {
					return fmt.Errorf("instances[%d].compute_instances[%d]: duplicate compute instance id %d", i, j, ci.ID)
				}
				ciSeen[ci.ID] = true
				if err := validateMIGProfileRef(ci.Profile, ci.ProfileID); err != nil {
					return fmt.Errorf("instances[%d].compute_instances[%d]: %w", i, j, err)
				}
			}
		}
	}
	return nil
}

// validateBoardIDs rejects a board_id nvmlDeviceGetBoardId cannot carry: NVML
// reports the board as a 32-bit value, so a wider one would be truncated into
// a board some other GPU may already be on. See also validateBoardIDCollisions.
func validateBoardIDs(config *YAMLConfig) error {
	check := func(where string, id *HexID) error {
		if id != nil && uint64(*id) > math.MaxUint32 {
			return fmt.Errorf("%s.board_id %s does not fit in 32 bits", where, formatHexID(uint64(*id)))
		}
		return nil
	}
	if err := check("device_defaults", config.DeviceDefaults.BoardID); err != nil {
		return err
	}
	for _, dev := range config.Devices {
		if err := check(fmt.Sprintf("devices[index=%d]", dev.Index), dev.BoardID); err != nil {
			return err
		}
	}
	return validateBoardIDCollisions(config)
}

// validateBoardIDCollisions rejects a board_id equal to the board ID another
// GPU derives from its PCI address. That GPU's profile never asked to share a
// board, yet it would report one; a shared board is declared by giving every
// GPU on it the same board_id.
func validateBoardIDCollisions(config *YAMLConfig) error {
	declaredBy := make(map[uint32]int) // board ID -> first device declaring it
	var derive []int
	for _, i := range deviceIndices(config) {
		if id := configuredBoardID(config, i); id != nil {
			if _, seen := declaredBy[uint32(*id)]; !seen { // width checked by validateBoardIDs
				declaredBy[uint32(*id)] = i
			}
			continue
		}
		derive = append(derive, i)
	}
	if len(declaredBy) == 0 {
		return nil
	}
	for _, i := range derive {
		id, ok := derivedBoardID(config, i)
		if owner, clash := declaredBy[id]; ok && clash {
			return fmt.Errorf("devices[index=%d].board_id %#x is the board ID device %d derives from its PCI address, "+
				"which would put device %d on a board its profile does not declare; give both the same board_id or pick another",
				owner, id, i, i)
		}
	}
	return nil
}

// configuredBoardID is the board_id device index ends up with: its own, or
// else the defaults'.
func configuredBoardID(config *YAMLConfig, index int) *HexID {
	for _, dev := range config.Devices {
		if dev.Index == index && dev.BoardID != nil {
			return dev.BoardID
		}
	}
	return config.DeviceDefaults.BoardID
}

// derivedBoardID is the board ID a device without board_id reports, derived
// from its PCI address as initPciInfo does: the profile's pci.bus_id, or else
// the base mock's. false when the device has no address, as past the base
// mock's last GPU.
func derivedBoardID(config *YAMLConfig, index int) (uint32, bool) {
	busID := (&Config{YAMLConfig: config}).GetDevicePCIBusID(index)
	if busID == "" {
		busID = BaseDevicePCIBusID(index)
	}
	if busID == "" {
		return 0, false
	}
	domain, bus, device, function, err := ParsePCIBusID(busID)
	if err != nil {
		return deriveBoardID(0, 0, 0, 0), true // initPciInfo's fallback
	}
	return deriveBoardID(domain, bus, device, function), true
}

// validateGPUOperationModes rejects a gpu_operation_mode the getter would
// otherwise silently read as all_on.
func validateGPUOperationModes(config *YAMLConfig) error {
	check := func(where string, gom *GPUOperationModeConfig) error {
		if gom == nil {
			return nil
		}
		// A slice, not a map: with both fields wrong, the error names current
		// every time rather than whichever field map iteration reached first.
		for _, f := range []struct{ field, mode string }{{"current", gom.Current}, {"pending", gom.Pending}} {
			switch f.mode {
			case "", "all_on", "compute", "low_dp":
			default:
				return fmt.Errorf("%s.gpu_operation_mode.%s must be \"all_on\", \"compute\" or \"low_dp\", got %q", where, f.field, f.mode)
			}
		}
		return nil
	}
	if err := check("device_defaults", config.DeviceDefaults.GPUOperationMode); err != nil {
		return err
	}
	for _, dev := range config.Devices {
		if err := check(fmt.Sprintf("devices[index=%d]", dev.Index), dev.GPUOperationMode); err != nil {
			return err
		}
	}
	return nil
}

// validateAPIRestrictions rejects an api_restrictions value the getter would
// otherwise silently read as restricted.
func validateAPIRestrictions(config *YAMLConfig) error {
	check := func(where string, r *APIRestrictionsConfig) error {
		if r == nil {
			return nil
		}
		switch r.ApplicationsClocks {
		case "", apiRestricted, apiUnrestricted:
			return nil
		}
		return fmt.Errorf("%s.api_restrictions.applications_clocks must be %q or %q, got %q",
			where, apiRestricted, apiUnrestricted, r.ApplicationsClocks)
	}
	if err := check("device_defaults", config.DeviceDefaults.APIRestrictions); err != nil {
		return err
	}
	for _, dev := range config.Devices {
		if err := check(fmt.Sprintf("devices[index=%d]", dev.Index), dev.APIRestrictions); err != nil {
			return err
		}
	}
	return nil
}

// validateTargetTemperatureRanges rejects a target temperature range whose
// minimum is above its maximum, once each unset bound falls back to
// max_operating_c. nvidia-smi -gtt would refuse every value on such a board.
// A per-device thermal block replaces the defaults' whole, so each block is
// judged on its own.
func validateTargetTemperatureRanges(config *YAMLConfig) error {
	check := func(where string, thermal *ThermalConfig) error {
		if thermal == nil {
			return nil
		}
		if lo, hi := targetTemperatureRange(thermal); lo > hi {
			return fmt.Errorf("%s.thermal: target temperature range %d..%d is empty; "+
				"target_temperature_min_c and target_temperature_max_c default to max_operating_c (%d)",
				where, lo, hi, thermal.MaxOperating_C)
		}
		return nil
	}
	if err := check("device_defaults", config.DeviceDefaults.Thermal); err != nil {
		return err
	}
	for _, dev := range config.Devices {
		if err := check(fmt.Sprintf("devices[index=%d]", dev.Index), dev.Thermal); err != nil {
			return err
		}
	}
	return nil
}

func validateMIGMode(field, value string) error {
	switch value {
	case "", "enabled", "disabled":
		return nil
	}
	return fmt.Errorf("%s must be \"enabled\" or \"disabled\", got %q", field, value)
}

// validateMIGProfileRef enforces that a profile is named exactly one way.
func validateMIGProfileRef(profile string, profileID *int) error {
	switch {
	case profile != "" && profileID != nil:
		return fmt.Errorf("sets both profile %q and profile_id %d; use one", profile, *profileID)
	case profile == "" && profileID == nil:
		return errors.New("must set either profile or profile_id")
	case profileID != nil && *profileID < 0:
		return fmt.Errorf("profile_id cannot be negative, got %d", *profileID)
	}
	return nil
}

// GetDeviceConfig returns the device configuration for a specific index,
// merging defaults with per-device overrides
func (c *Config) GetDeviceConfig(index int) *DeviceConfig {
	if c.YAMLConfig == nil {
		return nil
	}

	// Start with a copy of defaults. The copy is shallow, so every pointer
	// field still aliases the shared defaults. mergeDeviceOverride writes
	// THROUGH the PCI pointer instead of replacing it, so clone PCIConfig here
	// or a per-device PCI override lands on the defaults and leaks into every
	// device merged afterwards (issue #589). mergePlatformOverride clones
	// Platform itself; the remaining branches replace the pointer wholesale.
	merged := c.YAMLConfig.DeviceDefaults
	if merged.PCI != nil {
		pci := *merged.PCI
		merged.PCI = &pci
	}

	// Find and apply per-device overrides
	for _, override := range c.YAMLConfig.Devices {
		if override.Index == index {
			mergeDeviceOverride(&merged, &override)
			break
		}
	}

	return &merged
}

// GetDeviceUUID returns the UUID for a specific device index
func (c *Config) GetDeviceUUID(index int) string {
	if c.YAMLConfig == nil {
		return ""
	}

	for _, dev := range c.YAMLConfig.Devices {
		if dev.Index == index {
			return dev.UUID
		}
	}
	return ""
}

// GetDeviceMinorNumber returns the minor number for a specific device index.
func (c *Config) GetDeviceMinorNumber(index int) int {
	return DeviceMinorNumber(c.YAMLConfig, index)
}

// maxDeviceMinor is the highest minor major 195 leaves for a GPU: the driver
// keeps 255 for nvidiactl.
const maxDeviceMinor = 254

// DeviceMinorNumber returns the /dev/nvidia<N> a device is staged under,
// defaulting to the index for devices that do not declare one — the numbering
// a driver produces when it probes in PCI enumeration order.
//
// The agent and the engine both resolve minors through here so the nodes that
// get staged and the nodes the visibility filter looks for cannot drift apart.
func DeviceMinorNumber(config *YAMLConfig, index int) int {
	if config == nil {
		return index
	}

	for _, dev := range config.Devices {
		if dev.Index == index && dev.MinorNumber != nil {
			return *dev.MinorNumber
		}
	}
	return index
}

// ValidateMinorNumbers rejects minors that no device node can carry and minors
// two devices would end up sharing. Defaulted devices take part: one that never
// declares a minor still occupies its index, so an explicit value elsewhere can
// collide with it.
func ValidateMinorNumbers(config *YAMLConfig) error {
	if config == nil {
		return nil
	}

	for _, dev := range config.Devices {
		if dev.MinorNumber == nil {
			continue
		}
		if *dev.MinorNumber < 0 || *dev.MinorNumber > maxDeviceMinor {
			return fmt.Errorf("device %d: device minor number out of range (0-%d): %d",
				dev.Index, maxDeviceMinor, *dev.MinorNumber)
		}
	}

	seen := make(map[int]int, deviceSpace(config))
	for _, index := range deviceIndices(config) {
		minor := DeviceMinorNumber(config, index)
		if other, dup := seen[minor]; dup {
			return fmt.Errorf("duplicate device minor number: %d (devices %d and %d)", minor, other, index)
		}
		seen[minor] = index
	}

	return nil
}

// ValidateUniqueBDFs rejects a PCI address that more than one function claims.
//
// A BDF is a hardware address, so two functions cannot share one, and a
// consumer holding an address has no way to tell which of them it reached. The
// rendered PCI tree is where a collision does its damage silently: it holds one
// entry per address, so a switch landing on a GPU's BDF takes over the GPU's
// node and gives it the bridge class, and GPU Feature Discovery then derives
// nvidia.com/gpu.mode for a GPU it is inspecting as fabric silicon.
//
// Switches count whether or not they are PCIe-visible. An address is no more
// shareable for being absent from the tree today, and adding device_id to a
// switch should not be the edit that turns a latent collision into a GPU with
// the wrong class.
func ValidateUniqueBDFs(config *YAMLConfig) error {
	if config == nil {
		return nil
	}

	// Lowercased, because profiles write BDFs in either case and the renderer
	// lowercases before using one as a path component.
	claimedBy := make(map[string]string, len(config.Devices))
	claim := func(bdf, owner string) error {
		if bdf == "" {
			return nil
		}
		key := strings.ToLower(bdf)
		if other, dup := claimedBy[key]; dup {
			return fmt.Errorf("duplicate pci bus id: %s (%s and %s)", key, other, owner)
		}
		claimedBy[key] = owner

		return nil
	}

	for _, dev := range config.Devices {
		if dev.PCI == nil {
			continue
		}
		if err := claim(dev.PCI.BusID, fmt.Sprintf("device %d", dev.Index)); err != nil {
			return err
		}
	}

	if config.NVLink == nil {
		return nil
	}
	for i, sw := range config.NVLink.Switches {
		if err := claim(sw.BDF, fmt.Sprintf("nvlink.switches[%d]", i)); err != nil {
			return err
		}
	}

	return nil
}

// validateDeviceUUIDs rejects UUIDs that two devices would end up sharing,
// either as full GPUs or once their partitions are named.
//
// A UUID is how a consumer asks for one specific device — nvmlDeviceGetHandleByUUID
// resolves it, and the device plugin reports the UUID of what it allocated — so
// two devices answering to one UUID hand out whichever was found first. A MIG
// partition inherits the problem: its UUID is derived from its parent's, so
// parents that differ only where the derivation writes give corresponding
// partitions identical UUIDs even though the GPUs themselves are distinct.
//
// The collision is detected by asking the derivation itself for one fixed pair
// of instance ids, rather than restating which part of a UUID it writes: the
// id contribution is the same for both parents, so agreeing there is agreeing
// for every partition either board can carry.
//
// Devices that declare no UUID keep the base mock's own, which is already
// distinct per device, so they do not take part.
func validateDeviceUUIDs(config *YAMLConfig) error {
	if config == nil {
		return nil
	}

	type declaration struct {
		index int
		uuid  string
	}
	byUUID := make(map[string]declaration, len(config.Devices))
	byMIGStem := make(map[string]declaration, len(config.Devices))

	for _, dev := range config.Devices {
		if dev.UUID == "" {
			continue
		}
		this := declaration{index: dev.Index, uuid: dev.UUID}

		if other, dup := byUUID[dev.UUID]; dup {
			return fmt.Errorf("duplicate device uuid: %q (devices %d and %d)",
				dev.UUID, other.index, dev.Index)
		}
		byUUID[dev.UUID] = this

		stem := migDeviceUUID(dev.UUID, 0, 0)
		if other, dup := byMIGStem[stem]; dup {
			return fmt.Errorf(
				"device uuids %q and %q differ only where MIG instance ids are spliced in: "+
					"devices %d and %d would derive the same MIG device UUIDs",
				other.uuid, dev.UUID, other.index, dev.Index)
		}
		byMIGStem[stem] = this
	}

	return nil
}

// validateDeviceIdentifiers rejects a PDI or fabric GUID that two devices would
// report. Consumers key on both: an NVLink fabric manager tells GPUs apart by
// fabric GUID, and inventory tools by PDI. The easy way to get there is a value
// set in device_defaults, which every device inherits; the subtle one is a
// fixed GUID on one GPU that equals the PDI another reports through "pdi".
//
// Values are compared as the devices will report them, wherever that is known
// at load: a fixed PDI, or one derived from a declared UUID, and the GUID that
// resolves from either. A device that declares no UUID takes the base mock's,
// chosen at startup, so its derived PDI cannot take part.
func validateDeviceIdentifiers(config *YAMLConfig) error {
	if config == nil {
		return nil
	}
	merged := &Config{YAMLConfig: config}
	pdiOwner := map[uint64]int{}
	guidOwner := map[uint64]int{}
	claim := func(owners map[uint64]int, field string, value uint64, index int) error {
		if other, dup := owners[value]; dup {
			return fmt.Errorf("duplicate %s %s (devices %d and %d)", field, formatHexID(value), other, index)
		}
		owners[value] = index
		return nil
	}
	for _, index := range deviceIndices(config) {
		dev := merged.GetDeviceConfig(index)
		pdi, pdiKnown := knownPDI(dev, merged.GetDeviceUUID(index))
		if pdiKnown {
			if err := claim(pdiOwner, "pdi", pdi, index); err != nil {
				return err
			}
		}
		if guid, ok := knownFabricGUID(dev, pdi, pdiKnown); ok {
			if err := claim(guidOwner, "platform.gpu_fabric_guid", guid, index); err != nil {
				return err
			}
		}
	}
	return nil
}

// knownFabricGUID is the fabric GUID a device sets, when its value is known at
// load: always for a fixed one, and for "pdi" only when the PDI is.
func knownFabricGUID(dev *DeviceConfig, pdi uint64, pdiKnown bool) (uint64, bool) {
	if dev.Platform == nil || dev.Platform.GPUFabricGUID == nil {
		return 0, false
	}
	guid := dev.Platform.GPUFabricGUID
	if guid.FromPDI && !pdiKnown {
		return 0, false
	}
	return guid.resolve(pdi), true
}

// knownPDI is the PDI a device will report, when that is known at load.
func knownPDI(dev *DeviceConfig, uuid string) (uint64, bool) {
	switch {
	case dev.PDI != nil:
		return uint64(*dev.PDI), true
	case uuid != "":
		return pdiFromUUID(uuid), true
	}
	return 0, false
}

// yamlDeviceCount is how many GPUs the engine creates from a profile, at
// indexes 0 to n-1: one per device override, eight when there are none, and
// system.num_devices over either. The node agent stamps num_devices from the
// runtime GPU count so the .so knows the desired count without consumers
// needing to set env vars.
func yamlDeviceCount(config *YAMLConfig) int {
	if config.System.NumDevices > 0 {
		return config.System.NumDevices
	}
	if n := len(config.Devices); n > 0 {
		return n
	}
	return 8
}

// deviceIndices lists every device the config brings into being: those the
// count covers, plus any the overrides declare beyond it.
func deviceIndices(config *YAMLConfig) []int {
	n := deviceSpace(config)
	indices := make([]int, 0, n)
	seen := make(map[int]bool, n)
	for i := range n {
		indices = append(indices, i)
		seen[i] = true
	}
	for _, dev := range config.Devices {
		if !seen[dev.Index] {
			indices = append(indices, dev.Index)
			seen[dev.Index] = true
		}
	}
	slices.Sort(indices)
	return indices
}

// deviceSpace is how many devices the config describes before any runtime cap.
func deviceSpace(config *YAMLConfig) int {
	n := len(config.Devices)
	if config.System.NumDevices > n {
		n = config.System.NumDevices
	}
	return n
}

// GetDevicePCIBusID returns the PCI bus ID for a specific device index
func (c *Config) GetDevicePCIBusID(index int) string {
	if c.YAMLConfig == nil {
		return ""
	}

	for _, dev := range c.YAMLConfig.Devices {
		if dev.Index == index && dev.PCI != nil {
			return dev.PCI.BusID
		}
	}
	return ""
}

// mergeDeviceOverride merges non-zero override values into the base config
//
//nolint:cyclop // existing complexity; refactor deferred
func mergeDeviceOverride(base *DeviceConfig, override *DeviceOverride) {
	if override.Name != "" {
		base.Name = override.Name
	}
	if override.Serial != "" {
		base.Serial = override.Serial
	}
	if override.Brand != "" {
		base.Brand = override.Brand
	}
	if override.BoardPartNumber != "" {
		base.BoardPartNumber = override.BoardPartNumber
	}
	if override.VBIOSVersion != "" {
		base.VBIOSVersion = override.VBIOSVersion
	}
	if override.PDI != nil {
		base.PDI = override.PDI
	}
	if override.Hostname != "" {
		base.Hostname = override.Hostname
	}
	if override.Architecture != "" {
		base.Architecture = override.Architecture
	}
	if override.Excluded {
		base.Excluded = true
	}
	if override.AddressingMode != "" {
		base.AddressingMode = override.AddressingMode
	}
	// A bool override can only turn EGM on: false is indistinguishable from
	// an omitted key, so a device inherits the default unless it sets true.
	if override.EGM {
		base.EGM = true
	}
	if override.PCI != nil {
		if base.PCI == nil {
			base.PCI = &PCIConfig{}
		}
		if override.PCI.BusID != "" {
			base.PCI.BusID = override.PCI.BusID
		}
		if override.PCI.DeviceID != 0 {
			base.PCI.DeviceID = override.PCI.DeviceID
		}
		if override.PCI.SubsystemID != 0 {
			base.PCI.SubsystemID = override.PCI.SubsystemID
		}
	}
	if override.Memory != nil {
		base.Memory = override.Memory
	}
	if override.BAR1Memory != nil {
		base.BAR1Memory = override.BAR1Memory
	}
	if override.Power != nil {
		base.Power = override.Power
	}
	if override.Thermal != nil {
		base.Thermal = override.Thermal
	}
	// Cooling is a property of one board's form factor, so a profile can mix a
	// fanned PCIe board with fanless SXM modules; the per-device block replaces
	// the defaults' whole rather than inheriting their fan count or envelope.
	if override.Fan != nil {
		base.Fan = override.Fan
	}
	if override.Clocks != nil {
		base.Clocks = override.Clocks
	}
	if override.ClocksThrottleReasons != nil {
		base.ClocksThrottleReasons = override.ClocksThrottleReasons
	}
	if override.Utilization != nil {
		base.Utilization = override.Utilization
	}
	if override.ECC != nil {
		base.ECC = override.ECC
	}
	if override.RetiredPages != nil {
		base.RetiredPages = override.RetiredPages
	}
	if override.BankRemapper != nil {
		base.BankRemapper = override.BankRemapper
	}
	if override.SparseOperationMode != nil {
		base.SparseOperationMode = override.SparseOperationMode
	}
	if override.DynamicMetrics != nil {
		base.DynamicMetrics = override.DynamicMetrics
	}
	if override.Failure != nil {
		base.Failure = override.Failure
	}
	if override.Fabric != nil {
		base.Fabric = override.Fabric
	}
	if override.NVLinkError != nil {
		base.NVLinkError = override.NVLinkError
	}
	if override.Processes != nil {
		base.Processes = override.Processes // nil = not overridden; [] = explicit clear
	}
	if override.MemoryLimits != nil {
		base.MemoryLimits = mergeMemoryLimits(base.MemoryLimits, override.MemoryLimits)
	}
	if override.Accounting != nil {
		base.Accounting = override.Accounting
	}
	if override.EncoderStats != nil {
		base.EncoderStats = override.EncoderStats
	}
	if override.FBCStats != nil {
		base.FBCStats = override.FBCStats
	}
	if override.GPUOperationMode != nil {
		base.GPUOperationMode = override.GPUOperationMode
	}
	if override.APIRestrictions != nil {
		base.APIRestrictions = override.APIRestrictions
	}
	if override.RusdPollMask != nil {
		base.RusdPollMask = override.RusdPollMask
	}
	if override.BoardID != nil {
		base.BoardID = override.BoardID
	}
	if override.MIG != nil {
		mergeMIGOverride(base, override.MIG)
	}
	if override.Platform != nil {
		mergePlatformOverride(base, override.Platform)
	}
	// Add more fields as needed
}

// mergeMIGOverride merges per-field, for the same reason as
// mergePlatformOverride: what varies between the GPUs of a node is the mode and
// the layout, while the partition table and the instance ceiling describe the
// board they all are.
//
// Replacing the block would make a devices[] entry restate the table to keep
// it, and since the table is a document of its own it cannot — so that GPU
// would answer ERROR_NOT_SUPPORTED while its siblings partitioned normally. A
// device that does declare a table still wins, because a node is free to mix
// boards and the table is then the only thing saying which one this GPU is.
//
// The block is copied before it is written to, as the platform merge is: every
// device's merge starts out pointing at the same MIGConfig.
func mergeMIGOverride(base *DeviceConfig, override *MIGConfig) {
	if base.MIG == nil {
		base.MIG = &MIGConfig{}
	} else {
		clone := *base.MIG
		base.MIG = &clone
	}
	if override.ModeCurrent != "" {
		base.MIG.ModeCurrent = override.ModeCurrent
	}
	if override.ModePending != "" {
		base.MIG.ModePending = override.ModePending
	}
	if override.MaxGPUInstances != 0 {
		base.MIG.MaxGPUInstances = override.MaxGPUInstances
	}
	if len(override.SupportedProfiles) > 0 {
		base.MIG.SupportedProfiles = override.SupportedProfiles
	}
	if len(override.GPUInstances) > 0 {
		base.MIG.GPUInstances = override.GPUInstances
	}
	// Absent and present-but-empty differ here: an empty list is a partitioned
	// board with every instance deleted, so the pointer is carried as given.
	if override.Instances != nil {
		base.MIG.Instances = override.Instances
	}
}

// mergePlatformOverride merges per-field rather than replacing the block, so a
// device can set its own module_id — the one field that varies between the GPUs
// of a node — without restating the chassis, slot, tray, and host id it shares
// with them.
//
// The block is copied before it is written to: GetDeviceConfig copies
// DeviceDefaults shallowly, so every device's merge starts out pointing at the
// same PlatformConfig. Editing that in place would give all of them whichever
// module id was merged last.
func mergePlatformOverride(base *DeviceConfig, override *PlatformConfig) {
	if base.Platform == nil {
		base.Platform = &PlatformConfig{}
	} else {
		clone := *base.Platform
		base.Platform = &clone
	}
	if override.ChassisSerialNumber != "" {
		base.Platform.ChassisSerialNumber = override.ChassisSerialNumber
	}
	if override.SlotNumber != 0 {
		base.Platform.SlotNumber = override.SlotNumber
	}
	if override.TrayIndex != 0 {
		base.Platform.TrayIndex = override.TrayIndex
	}
	if override.HostID != 0 {
		base.Platform.HostID = override.HostID
	}
	if override.PeerType != "" {
		base.Platform.PeerType = override.PeerType
	}
	if override.ModuleID != 0 {
		base.Platform.ModuleID = override.ModuleID
	}
	if override.GPUFabricGUID != nil {
		base.Platform.GPUFabricGUID = override.GPUFabricGUID
	}
}

// applyTopologyOverlay rewrites yamlConfig.DeviceDefaults.Fabric (and any
// per-device override that already carries a Fabric block) based on a
// cluster-level topology document. The lookup key is the Kubernetes node
// name supplied through the NODE_NAME environment variable (set via the
// downward API in the DaemonSet). When either the topology file or the
// NODE_NAME is unset, this is a no-op.
//
// Resolution order for the topology path:
//  1. MOCK_TOPOLOGY_CONFIG env var (explicit path)
//  2. /config/topology.yaml (canonical helm mount)
//  3. topology.yaml beside configPath, where the node agent stages it in the
//     driver tree. A process that finds the library and its config through
//     the driver root, as the DRA driver's kubelet plugin does, needs nothing
//     else to see the node's clique.
//
// It returns where the topology places the node within its NVLink clique on a
// multi-node NVLink board (nvlink.multi_node), which sizes the NVLE remap
// table; single-node boards and nodes the topology does not place are alone.
func applyTopologyOverlay(yamlConfig *YAMLConfig, configPath string) NVLinkDomainPlacement {
	nodeName := os.Getenv("NODE_NAME")
	if nodeName == "" {
		return NVLinkDomainPlacement{}
	}
	hasFabric := yamlConfig.DeviceDefaults.Fabric != nil
	multiNode := yamlConfig.NVLink != nil && yamlConfig.NVLink.MultiNode
	if !hasFabric && !multiNode {
		debugLog("[CONFIG] Topology overlay: profile has no fabric defaults or multi-node NVLink, skipping overlay for node=%s\n", nodeName)
		return NVLinkDomainPlacement{}
	}
	topo, ok := loadTopologyDocument(configPath)
	if !ok {
		return NVLinkDomainPlacement{}
	}

	clusterUUID, cliqueID, placement, found := findTopologyNode(topo, nodeName)
	if !found {
		debugLog("[CONFIG] Topology overlay: node=%s not in topology, leaving fabric defaults\n", nodeName)
		return NVLinkDomainPlacement{}
	}
	// Only overwrite fabric identity on profiles that already carry fabric
	// defaults, so non-fabric boards (e.g. A100) do not start reporting
	// GB200-style fabric info.
	if hasFabric {
		overrideFabric(yamlConfig, clusterUUID, cliqueID)
	}
	debugLog("[CONFIG] Topology overlay: node=%s domain=%s clique=%d position=%d/%d\n",
		nodeName, clusterUUID, cliqueID, placement.Position, placement.Nodes)
	if !multiNode {
		return NVLinkDomainPlacement{}
	}
	return placement
}

func loadTopologyDocument(configPath string) (*TopologyDocument, bool) {
	topoPath := topologyPath(configPath)
	if topoPath == "" {
		// No topology mounted — leave fabric config untouched.
		return nil, false
	}
	data, err := os.ReadFile(topoPath)
	if err != nil {
		warnLog("Failed to read topology %s: %v\n", topoPath, err)
		return nil, false
	}
	var topo TopologyDocument
	if err := yaml.Unmarshal(data, &topo); err != nil {
		warnLog("Failed to parse topology %s: %v\n", topoPath, err)
		return nil, false
	}
	return &topo, true
}

func findTopologyNode(topo *TopologyDocument, nodeName string) (string, uint32, NVLinkDomainPlacement, bool) {
	for _, domain := range topo.Domains {
		for _, clique := range domain.Cliques {
			for position, n := range clique.Nodes {
				if n == nodeName {
					return domain.UUID, clique.ID, NVLinkDomainPlacement{
						Nodes:    len(clique.Nodes),
						Position: position,
					}, true
				}
			}
		}
	}
	return "", 0, NVLinkDomainPlacement{}, false
}

// overrideFabric pins the supplied cluster UUID / clique ID onto the
// already-present DeviceDefaults.Fabric (the caller guarantees it is
// non-nil — see applyTopologyOverlay). Per-device overrides that carry
// their own Fabric block get the same treatment so the entire node
// reports a consistent fabric identity.
//
// The profile's per-type cliques are dropped: the topology places the node in
// one clique, and ids describing a node outside any topology would otherwise
// put nodes of different cliques into the same logical-endpoint clique.
func overrideFabric(yamlConfig *YAMLConfig, clusterUUID string, cliqueID uint32) {
	yamlConfig.DeviceDefaults.Fabric.ClusterUUID = clusterUUID
	yamlConfig.DeviceDefaults.Fabric.CliqueID = cliqueID
	yamlConfig.DeviceDefaults.Fabric.Cliques = nil
	if yamlConfig.DeviceDefaults.Fabric.State == "" {
		yamlConfig.DeviceDefaults.Fabric.State = "completed"
	}
	// forward-compat: no profile currently ships per-device fabric blocks,
	// but if one does in the future we keep the whole node coherent by
	// rewriting those too rather than silently letting them diverge.
	for i := range yamlConfig.Devices {
		if yamlConfig.Devices[i].Fabric == nil {
			continue
		}
		yamlConfig.Devices[i].Fabric.ClusterUUID = clusterUUID
		yamlConfig.Devices[i].Fabric.CliqueID = cliqueID
		yamlConfig.Devices[i].Fabric.Cliques = nil
		if yamlConfig.Devices[i].Fabric.State == "" {
			yamlConfig.Devices[i].Fabric.State = "completed"
		}
	}
}

// EnvMIGProfilesConfig names the board's MIG profile table explicitly. The
// chart sets it because the table mounts from a ConfigMap of its own, at a
// path the config's directory does not predict.
const EnvMIGProfilesConfig = "MOCK_MIG_PROFILES_CONFIG"

// ApplyMIGProfilesOverlay attaches a board's MIG profile table to
// yamlConfig.DeviceDefaults.MIG from a document of its own, so the profile
// describing the board does not have to carry several hundred rows of
// partition geometry.
//
// It is exported because the node agent has to reach the same table: it stages
// the capability nodes for the partitions NVML enumerates, so resolving the
// table differently there would leave a board that partitions under NVML with
// no cap device to reach a partition through.
//
// It mirrors applyTopologyOverlay: resolve a path, and return quietly when
// nothing is mounted there. A board with no resolvable table is simply not
// MIG-capable, which is already what a board declaring no profiles means, so
// an absent file is logged at debug level — enough to diagnose a mount that
// did not arrive — and not an error.
//
// A table that *is* there and cannot be used is the opposite case: the
// operator authored something wrong and needs telling, so it fails the load
// rather than leaving a broken board looking deliberately non-MIG.
//
// Resolution order for the table path:
//  1. EnvMIGProfilesConfig (explicit path, what the chart sets because the
//     table mounts from its own ConfigMap at its own path)
//  2. A sibling of the config: config.yaml -> config.mig.yaml, which is what
//     makes a local run and the standalone configs work with no environment
//     set at all.
func ApplyMIGProfilesOverlay(yamlConfig *YAMLConfig, configPath string) error {
	migPath := MIGProfilesPathFor(configPath)
	if migPath == "" {
		return nil
	}
	// Only "it is not there" means the board has no table. Any other failure
	// is a table we cannot read — a mount part-way up, a permission fault —
	// and reporting those as absence is destructive rather than merely wrong:
	// the node agent stages the table beside every config it writes and
	// withdraws it again when it compiles a board without one, so a transient
	// error would take the partitions off a board that has them.
	if _, err := os.Stat(migPath); err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("looking for MIG profiles %s: %w", migPath, err)
		}
		debugLog("[CONFIG] MIG profiles: no table at %s, board is not MIG-capable\n", migPath)
		return nil
	}
	data, err := os.ReadFile(migPath)
	if err != nil {
		return fmt.Errorf("reading MIG profiles %s: %w", migPath, err)
	}
	var doc MIGProfilesDocument
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return fmt.Errorf("parsing MIG profiles %s: %w", migPath, err)
	}
	if len(doc.SupportedProfiles) == 0 {
		return fmt.Errorf("MIG profiles %s declares no supported_profiles", migPath)
	}
	// Two authoritative tables for one board is an ambiguity rather than a
	// precedence question: whichever source lost would be a table someone
	// wrote and the mock silently ignored, and nothing in the NVML surface
	// would say which one is in force. Refusing both is how
	// validateMIGProfileRef already treats a profile named two ways.
	if mig := yamlConfig.DeviceDefaults.MIG; mig != nil && len(mig.SupportedProfiles) > 0 {
		return fmt.Errorf(
			"device_defaults.mig declares supported_profiles inline and %s declares a table too; keep one",
			migPath)
	}
	if yamlConfig.DeviceDefaults.MIG == nil {
		yamlConfig.DeviceDefaults.MIG = &MIGConfig{}
	}
	yamlConfig.DeviceDefaults.MIG.SupportedProfiles = doc.SupportedProfiles
	debugLog("[CONFIG] MIG profiles: attached %d profiles from %s\n", len(doc.SupportedProfiles), migPath)
	return nil
}

// MIGProfilesPathFor resolves the MIG profile table path, or "" when neither
// source names one. See ApplyMIGProfilesOverlay for why the order is this way.
//
// Exported alongside it so a caller that has to watch the table for changes
// names the same file the overlay will read, rather than guessing at it.
func MIGProfilesPathFor(configPath string) string {
	if p := os.Getenv(EnvMIGProfilesConfig); p != "" {
		return p
	}
	return MIGProfilesSiblingPath(configPath)
}

// MIGProfilesSiblingPath returns the table path that sits beside configPath:
// config.yaml -> config.mig.yaml, and "" for an empty path.
//
// It is the naming rule on its own, without the environment MIGProfilesPathFor
// consults, for a caller that has to *write* a table a later reader will
// resolve by this rule — the node agent staging a config for consumer
// processes, which carry no environment naming a table of their own.
func MIGProfilesSiblingPath(configPath string) string {
	if configPath == "" {
		return ""
	}
	// The sibling is derived by replacing the extension rather than appending
	// to it, so the five standalone configs — mock-nvml-config-<board>.yaml —
	// each get a table of their own in one directory without colliding.
	return strings.TrimSuffix(configPath, filepath.Ext(configPath)) + ".mig.yaml"
}

// Note: debugLog is defined in utils.go to avoid duplication
