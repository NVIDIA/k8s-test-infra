// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Package source provides StateSource implementations for the Mokka Node Agent.
package source

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/fsnotify/fsnotify"
	"go.uber.org/zap"
	"sigs.k8s.io/yaml"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	ibconfig "github.com/NVIDIA/k8s-test-infra/internal/ib/config"
	"github.com/NVIDIA/k8s-test-infra/internal/nic/declaration"
	"github.com/NVIDIA/k8s-test-infra/pkg/gpu/mocknvml/engine"
)

// envIntOrDefault returns the integer value of the env var key, or def when
// the var is unset or not a valid integer.
func envIntOrDefault(key string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(key)); err == nil {
		return v
	}
	return def
}

// settleDelay coalesces the burst a single update produces. Kubernetes renames
// a ConfigMap through a scratch directory and two symlinks, and an editor saves
// by renaming a temporary file, so one change arrives as several events.
const settleDelay = 100 * time.Millisecond

// atomicWritePrefix names the scratch entries Kubernetes renames a ConfigMap
// through: ..data, ..data_tmp and the timestamped directories.
const atomicWritePrefix = ".."

// FileSource watches the profile and the cluster topology document and emits a
// State update when either changes. It watches the directories holding them:
// both a ConfigMap swap and an editor's save replace the file's inode, so a
// watch on the file would hold the one that was just replaced.
type FileSource struct {
	configPath     string
	topologyPath   string
	resyncInterval time.Duration
	log            *zap.Logger
	// accepted is the last NIC declaration that resolved; nil until one
	// does, and in memory only, so a restarted agent starts like a fresh node.
	accepted *declaration.Document

	// identityNode is the node whose identities the profile is rewritten to
	// carry; empty leaves the profile's hard-coded identities alone.
	identityNode string
}

// NewFileSource returns a FileSource that watches configPath and topologyPath.
// resyncInterval re-reads both documents regardless of events, covering a host
// where inotify reports nothing — a profile on NFS, or a watch limit reached.
// Zero leaves reloads entirely to events.
func NewFileSource(configPath, topologyPath string, resyncInterval time.Duration, log *zap.Logger) *FileSource {
	return &FileSource{
		configPath:     configPath,
		topologyPath:   topologyPath,
		resyncInterval: resyncInterval,
		log:            log,
	}
}

// WithNodeIdentity makes the source rewrite the profile's GPU UUIDs, serials and
// rack position so they are unique to nodeName (engine.ApplyNodeIdentity). The
// rewrite has to happen here: the CDI device names the agent stages and the
// config every workload and the device plugin read are built from the State,
// and they must name the UUIDs NVML reports.
func (f *FileSource) WithNodeIdentity(nodeName string) *FileSource {
	f.identityNode = nodeName
	return f
}

// Watch sends the current State immediately and then pushes updates whenever
// either watched document changes. The channel is closed when ctx is done.
func (f *FileSource) Watch(ctx context.Context) <-chan agent.Update {
	ch := make(chan agent.Update, 1)
	go f.run(ctx, ch)
	return ch
}

// Close is a no-op for FileSource; run owns the watcher, and ctx bounds run.
func (f *FileSource) Close() error { return nil }

func (f *FileSource) run(ctx context.Context, ch chan<- agent.Update) {
	defer close(ch)

	var (
		events chan fsnotify.Event
		errs   chan error
	)
	w, err := fsnotify.NewWatcher()
	if err != nil {
		// A host can be out of inotify instances, and the agent is still
		// useful there: the resync becomes the only trigger.
		f.log.Error("cannot watch config directories; relying on the resync", zap.Error(err))
	} else {
		defer func() { _ = w.Close() }()
		events, errs = w.Events, w.Errors // a nil channel parks in select
	}

	// Watch before the first read, so an edit landing during startup is queued
	// by the watcher rather than lost between the two.
	names := f.rewatch(w)

	var lastHash [32]byte
	f.reload(ctx, ch, &lastHash) // emit immediately on subscribe

	settle := time.NewTimer(settleDelay)
	settle.Stop()
	defer settle.Stop()

	var resync <-chan time.Time
	if f.resyncInterval > 0 {
		t := time.NewTicker(f.resyncInterval)
		defer t.Stop()
		resync = t.C
	}

	for {
		select {
		case <-ctx.Done():
			return
		case e := <-events:
			if names.carries(e) {
				settle.Reset(settleDelay)
			}
		case err := <-errs:
			// Usually a queue overflow, which means events were dropped: the
			// change behind them would otherwise go unseen until the resync.
			f.log.Warn("config watch error", zap.Error(err))
			settle.Reset(settleDelay)
		case <-settle.C:
			names = f.rewatch(w)
			f.reload(ctx, ch, &lastHash)
		case <-resync:
			names = f.rewatch(w)
			f.reload(ctx, ch, &lastHash)
		}
	}
}

// watched is the set of file names whose events are worth a re-read.
type watched map[string]bool

// carries reports whether an event names one of the documents, or one of the
// scratch entries Kubernetes renames a ConfigMap through. A config directory
// shared with other processes, as on a host, churns with everything else.
func (w watched) carries(e fsnotify.Event) bool {
	name := filepath.Base(e.Name)

	return w[name] || strings.HasPrefix(name, atomicWritePrefix)
}

// rewatch attaches the watcher to the directory holding each document and
// returns the names to react to. It runs before every reload: a save can
// retarget a symlink, and a directory that was missing — an unmounted topology
// ConfigMap — may have appeared since.
func (f *FileSource) rewatch(w *fsnotify.Watcher) watched {
	// reload hashes the board's MIG table as well, and the chart mounts it in a
	// directory of its own rather than beside the profile.
	paths := []string{f.configPath, f.topologyPath, engine.MIGProfilesPathFor(f.configPath)}

	names := watched{}
	for _, path := range paths {
		if path == "" {
			continue // --topology is unset where the cluster declares none
		}
		f.watchDir(w, path, names)

		// A profile is usually reached through a symlink, and edits land in the
		// directory it resolves into rather than the one the path names: ..data
		// inside a ConfigMap mount, /opt/profiles behind /etc on a host.
		if resolved, err := filepath.EvalSymlinks(path); err == nil && resolved != path {
			f.watchDir(w, resolved, names)
		}
	}

	return names
}

func (f *FileSource) watchDir(w *fsnotify.Watcher, path string, names watched) {
	names[filepath.Base(path)] = true
	if w == nil {
		return
	}

	dir := filepath.Dir(path)
	if err := w.Add(dir); err != nil {
		f.log.Warn("cannot watch directory; the resync still reloads it",
			zap.String("dir", dir), zap.Error(err))
	}
}

// reload reads both documents and emits a State when their contents differ from
// the last emission. It is the only place a change is detected, whether an event
// or the resync brought us here.
func (f *FileSource) reload(ctx context.Context, ch chan<- agent.Update, lastHash *[32]byte) {
	data, err := os.ReadFile(f.configPath)
	if err != nil {
		f.send(ctx, ch, agent.Update{Err: fmt.Errorf("read config: %w", err), At: time.Now()})
		return
	}

	topology, err := readTopology(f.topologyPath, f.log)
	if err != nil {
		f.send(ctx, ch, agent.Update{Err: err, At: time.Now()})
		return
	}

	migTable := f.migTable()

	h := inputsHash(data, topology, migTable)
	if h == *lastHash {
		f.log.Debug("watched documents unchanged; skipping reconcile")
		return // content unchanged
	}
	*lastHash = h

	derive, err := f.identityDeriver(topology)
	if err != nil {
		f.send(ctx, ch, agent.Update{Err: err, At: time.Now()})
		return
	}
	state, err := compileStateWith(data, f.configPath, f.accepted, derive)
	if err != nil {
		f.send(ctx, ch, agent.Update{Err: fmt.Errorf("%s: %w", f.configPath, err), At: time.Now()})
		return
	}
	state.ConfigRaw = data
	state.ConfigSum = sha256.Sum256(data)
	if derive != nil {
		// The staged engine config is built from ConfigRaw, so it carries the
		// derived identities. gpudriver parses it into the same YAMLConfig, so
		// nothing the profile models is lost in the round trip.
		if state.ConfigRaw, err = deriveRaw(data, derive); err != nil {
			f.send(ctx, ch, agent.Update{Err: fmt.Errorf("%s: %w", f.configPath, err), At: time.Now()})
			return
		}
	}
	state.TopologyRaw = topology
	state.MIGProfilesRaw = migTable
	f.remember(state, data)
	f.log.Info("state updated from config", zap.String("config", f.configPath))
	f.send(ctx, ch, agent.Update{State: state, At: time.Now()})
}

// remember keeps a NIC declaration that resolved, from the document it
// resolved from, for failOpen to fall back on when a later one doesn't. A
// node without NICs has none to keep.
func (f *FileSource) remember(state *agent.State, data []byte) {
	switch {
	case state.NICError != "":
	case state.NICs.Empty():
		f.accepted = nil
	default:
		doc, err := declaration.DecodeDocument(data)
		if err != nil {
			return // it resolved from these bytes, so it decodes
		}
		f.accepted = doc
	}
}

func (f *FileSource) send(ctx context.Context, ch chan<- agent.Update, u agent.Update) {
	select {
	case ch <- u:
	case <-ctx.Done():
	}
}

// identityDeriver returns the rewrite to apply to a parsed profile, or nil when
// identities are left as the profile has them.
func (f *FileSource) identityDeriver(topology []byte) (func(*engine.YAMLConfig) error, error) {
	if f.identityNode == "" {
		return nil, nil
	}
	var topo *engine.TopologyDocument
	if len(topology) > 0 {
		topo = &engine.TopologyDocument{}
		if err := yaml.Unmarshal(topology, topo); err != nil {
			return nil, fmt.Errorf("parse topology for node identity: %w", err)
		}
	}
	if topo == nil {
		f.log.Info("deriving per-node GPU identities; no topology, so the profile's chassis serial, tray and slot stay",
			zap.String("node", f.identityNode))
	} else if domain, position, ok := topo.PositionOf(f.identityNode); ok {
		f.log.Info("deriving per-node GPU identities with a rack position",
			zap.String("node", f.identityNode), zap.String("domain", domain.Name), zap.Int("position", position))
	} else {
		f.log.Info("deriving per-node GPU identities; the node is in no topology domain, so the profile's chassis serial, tray and slot stay",
			zap.String("node", f.identityNode))
	}
	return func(cfg *engine.YAMLConfig) error {
		return engine.ApplyNodeIdentity(cfg, f.identityNode, topo)
	}, nil
}

// deriveRaw applies derive to the profile and returns it serialized.
func deriveRaw(data []byte, derive func(*engine.YAMLConfig) error) ([]byte, error) {
	var cfg engine.YAMLConfig
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parse yaml: %w", err)
	}
	if err := derive(&cfg); err != nil {
		return nil, err
	}
	out, err := yaml.Marshal(&cfg)
	if err != nil {
		return nil, fmt.Errorf("marshal derived profile: %w", err)
	}
	return out, nil
}

// readTopology returns the cluster topology document, or nil where the node has
// none — an unset path or an unmounted ConfigMap. Other read failures surface as
// errors, because a nil document retracts the one already staged on this node.
func readTopology(path string, log *zap.Logger) ([]byte, error) {
	if path == "" {
		log.Debug("no topology path configured; ComputeDomain topology disabled")
		return nil, nil
	}

	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		log.Debug("topology file not yet mounted", zap.String("path", path))
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read topology: %w", err)
	}

	return data, nil
}

// migTable returns the board's partition table bytes, or nil where the node has
// none. The bytes are hashed to detect a change and carried on the State for
// gpudriver to stage; parseProfile resolves and validates the document for the
// agent's own use, so a read failure surfaces from there rather than here.
//
// The table has to be hashed because it is a mount of its own. It can arrive
// after the first reload, and the config it belongs to does not change when it
// does, so hashing the config alone would latch the compile that saw no table
// and the node would stage no capability surface for the rest of its life.
func (f *FileSource) migTable() []byte {
	path := engine.MIGProfilesPathFor(f.configPath)
	if path == "" {
		return nil
	}

	data, err := os.ReadFile(path)
	if err != nil {
		f.log.Debug("MIG profile table not readable; treating the board as unpartitioned",
			zap.String("path", path), zap.Error(err))
		return nil
	}

	return data
}

// inputsHash digests every watched document so an edit to any of them is a
// change. Hashing the fixed-width sums keeps a byte from shifting across a
// boundary.
func inputsHash(config, topology, migTable []byte) [32]byte {
	c, t, m := sha256.Sum256(config), sha256.Sum256(topology), sha256.Sum256(migTable)

	joined := make([]byte, 0, len(c)+len(t)+len(m))
	joined = append(joined, c[:]...)
	joined = append(joined, t[:]...)
	joined = append(joined, m[:]...)

	return sha256.Sum256(joined)
}

// parseProfile decodes a profile and holds it to the same rules the mock
// library applies when it loads one. The agent stages the document the library
// later reads, and the library answers a profile it rejects by falling back to
// its built-in defaults rather than failing, so a profile the agent waved
// through would leave the node simulating hardware that the character devices,
// PCI tree, capability nodes and CDI entries staged beside it do not describe.
// Colliding minors and PCI addresses are among those rules, and matter here
// before anywhere else: the agent renders from them first.
func parseProfile(data []byte, configPath string, derive func(*engine.YAMLConfig) error) (engine.YAMLConfig, error) {
	var cfg engine.YAMLConfig
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return cfg, fmt.Errorf("parse yaml: %w", err)
	}
	if derive != nil {
		if err := derive(&cfg); err != nil {
			return cfg, fmt.Errorf("derive node identity: %w", err)
		}
	}
	// A board's partition table is a document of its own, and the agent has to
	// join it exactly as the library does: the capability nodes it stages are
	// keyed by the instance IDs the library derives from this table, so an
	// agent that could not see it would compile a node with no MIG surface
	// while NVML enumerated the partitions regardless.
	if err := engine.ApplyMIGProfilesOverlay(&cfg, configPath); err != nil {
		return cfg, fmt.Errorf("resolve MIG profile table: %w", err)
	}
	return cfg, engine.ValidateConfig(&cfg)
}

// compileIMEX gives every board the IMEX capability surface the NVIDIA kernel
// module registers wherever it loads, and a multi-node NVLink board the channel
// and node software as well. The DRA driver's ComputeDomain kubelet plugin reads
// the surface at startup on every GPU node, NVLink fabric or not. The chart sets
// the device numbers the agent prefers; the IMEX simulator replaces any the host
// already uses.
func compileIMEX(nvlink *engine.NVLinkConfig) agent.IMEXState {
	return agent.IMEXState{
		Enabled:   true,
		MultiNode: nvlink != nil && nvlink.MultiNode,
		IMEXMajor: envIntOrDefault("IMEX_CHANNEL_MAJOR", 235),
		CapsMajor: envIntOrDefault("IMEX_CAPS_MAJOR", 236),
	}
}

// compileState parses raw YAML config bytes and builds the agent State.
// Runtime telemetry fields (utilization, power, temperature, clocks) are
// discarded — they belong to the runtime override file owned by nvml-mock-ctl.
//
// configPath is where those bytes came from, because a board's partition table
// is resolved relative to it. Callers with a config that carries its own table
// inline pass "".
func compileState(data []byte, configPath string) (*agent.State, error) {
	return compileStateWith(data, configPath, nil, nil)
}

// compileStateWith is compileState on a node whose last accepted NIC
// declaration is retained, which one that doesn't resolve may fall back on, and
// with an optional rewrite of the parsed profile, applied before validation so
// the State describes what NVML will.
func compileStateWith(data []byte, configPath string, retained *declaration.Document, derive func(*engine.YAMLConfig) error) (*agent.State, error) {
	cfg, err := parseProfile(data, configPath, derive)
	if err != nil {
		return nil, err
	}

	dv := cfg.System.DriverVersion
	if dv == "" {
		// TODO(https://github.com/NVIDIA/k8s-test-infra/issues/717): bootstrap
		// shim — remove once Profile/Runtime split lands and driverVersion is
		// always embedded in the profile.
		dv = os.Getenv("DRIVER_VERSION")
	}
	state := &agent.State{
		Node: agent.NodeMeta{
			NodeName: os.Getenv("NODE_NAME"),
			Hostname: os.Getenv("HOSTNAME"),
			HostRoot: "/host",
		},
		Software: agent.SoftwareVersions{
			DriverVersion: dv,
			NVMLVersion:   cfg.System.NVMLVersion,
			CUDAVersion:   cfg.System.CUDAVersion,
		},
	}

	numDevices := resolveDeviceCount(cfg)
	state.NodeShape.NumGPUs = numDevices
	state.NodeShape.ProductName = cfg.System.ProductName

	// PCIe topology
	if cfg.PCIeTopology != nil {
		state.NodeShape.Topology.CoresPerNUMA = cfg.PCIeTopology.CoresPerNUMA
		for _, rc := range cfg.PCIeTopology.RootComplexes {
			state.NodeShape.Topology.RootComplexes = append(
				state.NodeShape.Topology.RootComplexes,
				agent.RootComplex{
					ID:          rc.ID,
					NUMANode:    rc.NUMANode,
					DeviceBDFs:  rc.Devices,
					CPUAffinity: rc.CPUAffinity,
				},
			)
		}
	}

	// Per-device specs: merge DeviceDefaults with per-device overrides.
	defaults := cfg.DeviceDefaults
	for i := range numDevices {
		state.Devices = append(state.Devices, buildDeviceSpec(i, defaults, cfg.Devices))
	}

	// NVLink / fabric state
	if cfg.NVLink != nil {
		state.Fabric.Enabled = true
		state.Fabric.LinksPerGPU = cfg.NVLink.LinksPerGPU
		state.Fabric.BandwidthPerLinkMbps = cfg.NVLink.BandwidthPerLinkMbps
		state.Switches = compileSwitches(cfg.NVLink.Switches)
	}
	if defaults.Fabric != nil {
		state.Fabric.ClusterUUID = defaults.Fabric.ClusterUUID
		state.Fabric.CliqueID = defaults.Fabric.CliqueID
	}
	// Set by the chart only where it also creates the marker directory and
	// starts the daemon, so it is the one signal that both exist on this node.
	state.Fabric.ManagerStateDir = strings.TrimSpace(os.Getenv(engine.EnvFabricStateDir))

	if err := compileNetworking(data, &cfg, state, numDevices, retained); err != nil {
		return nil, err
	}

	state.IMEX = compileIMEX(cfg.NVLink)

	state.MIG = compileMIG(&cfg, numDevices)

	return state, nil
}

// compileMIG asks the NVML engine which partitions the profile boots with,
// rather than re-reading the mig block here. The capability names the agent
// stages are keyed by instance ID, so a second derivation that disagreed with
// the library's would point a consumer at another partition's cap device.
func compileMIG(cfg *engine.YAMLConfig, numDevices int) agent.MIGState {
	ec := &engine.Config{NumDevices: numDevices, YAMLConfig: cfg}
	layouts := engine.DeclaredMIGLayout(ec)
	if len(layouts) == 0 {
		return agent.MIGState{}
	}

	state := agent.MIGState{CapsMajor: envIntOrDefault("MIG_CAPS_MAJOR", defaultCapsMajor)}
	for _, layout := range layouts {
		// A capability name identifies its GPU by device-node minor, which a
		// profile can set independently of the NVML index. Deriving it from
		// the index instead would name cap devices for a GPU other than the
		// one gpudriver mknod'd, whenever the two differ.
		gpu := agent.MIGGPU{Minor: ec.GetDeviceMinorNumber(layout.GPUIndex)}
		for _, gi := range layout.GPUInstances {
			cis := make([]agent.MIGComputeInstance, 0, len(gi.ComputeInstances))
			for _, ci := range gi.ComputeInstances {
				cis = append(cis, agent.MIGComputeInstance{ID: ci.ID, UUID: ci.UUID})
			}
			gpu.GPUInstances = append(gpu.GPUInstances, agent.MIGGPUInstance{
				ID:               gi.ID,
				ComputeInstances: cis,
			})
		}
		state.GPUs = append(state.GPUs, gpu)
	}
	return state
}

// defaultCapsMajor is the char-device major for nvidia-caps. It matches the
// IMEX simulator's default so a node running both stages one consistent major.
const defaultCapsMajor = 236

// resolveDeviceCount returns the active GPU count from the profile, applying
// system.num_devices and then the GPU_COUNT env var as successive overrides.
// TODO(https://github.com/NVIDIA/k8s-test-infra/issues/717): GPU_COUNT is a
// bootstrap shim — runtime overrides should flow through a dedicated Runtime
// state populated by MEP-0001 CP and nvml-mock-ctl, not via env vars here.
func resolveDeviceCount(cfg engine.YAMLConfig) int {
	n := declaredDeviceCount(cfg)
	if v, err := strconv.Atoi(os.Getenv("GPU_COUNT")); err == nil && v > 0 {
		if v > n {
			// Silently capping would leave an operator who asked for more GPUs
			// than the profile declares wondering why nvidia-smi disagrees.
			zap.L().Warn("GPU_COUNT exceeds the profile device count; capping",
				zap.Int("requested", v), zap.Int("profile_devices", n))
		} else {
			n = v
		}
	}
	return n
}

// declaredDeviceCount is the GPU count the profile declares, before GPU_COUNT
// trims it.
func declaredDeviceCount(cfg engine.YAMLConfig) int {
	n := len(cfg.Devices)
	if n == 0 {
		n = 8
	}
	if cfg.System.NumDevices > 0 {
		n = cfg.System.NumDevices
	}
	return n
}

func buildDeviceSpec(i int, defaults engine.DeviceConfig, devices []engine.DeviceOverride) agent.DeviceSpec {
	spec := agent.DeviceSpec{
		Index: i,
		// Absent an explicit minor_number, the driver is taken to have probed
		// in index order.
		MinorNumber:  i,
		Name:         defaults.Name,
		Architecture: defaults.Architecture,
		Serial:       defaults.Serial,
	}
	if defaults.ComputeCapability != nil {
		spec.ComputeCapMajor = defaults.ComputeCapability.Major
		spec.ComputeCapMinor = defaults.ComputeCapability.Minor
	}
	if defaults.Memory != nil {
		spec.MemoryTotalBytes = defaults.Memory.TotalBytes
	}
	if defaults.PCI != nil {
		spec.PCIDeviceID = defaults.PCI.DeviceID
		spec.PCISubsystemID = defaults.PCI.SubsystemID
		spec.PCIBusID = defaults.PCI.BusID
	}
	if g := defaults.Virtualization.Guest(); g != nil {
		spec.VGPUGuest = &agent.VGPUGuestSpec{
			HostDriverVersion: g.HostDriverVersion,
			HostDriverBranch:  g.HostDriverBranch,
		}
	}
	for _, ov := range devices {
		if ov.Index != i {
			continue
		}
		applyDeviceOverride(&spec, ov)
	}
	return spec
}

func applyDeviceOverride(spec *agent.DeviceSpec, ov engine.DeviceOverride) {
	if ov.UUID != "" {
		spec.UUID = ov.UUID
	}
	if ov.Serial != "" {
		spec.Serial = ov.Serial
	}
	if ov.MinorNumber != nil {
		spec.MinorNumber = *ov.MinorNumber
	}
	// Each PCI field overrides independently, matching how the mock NVML engine
	// merges the same block (engine/config.go): a device that sets only bus_id
	// keeps the profile's identity words.
	if ov.PCI != nil {
		if ov.PCI.BusID != "" {
			spec.PCIBusID = ov.PCI.BusID
		}
		if ov.PCI.DeviceID != 0 {
			spec.PCIDeviceID = ov.PCI.DeviceID
		}
		if ov.PCI.SubsystemID != 0 {
			spec.PCISubsystemID = ov.PCI.SubsystemID
		}
	}
}

// compileSwitches keeps the NVSwitches that sit on this node's PCIe bus, which
// is the subset of nvlink.switches carrying a PCI identity. A switch without
// one is an NVLink remote endpoint the node cannot see over PCIe — how a
// rack-scale platform's switch trays present — and compiling it anyway would
// put a bridge in lspci that no compute tray has.
func compileSwitches(switches []engine.NVSwitchConfig) []agent.SwitchSpec {
	out := make([]agent.SwitchSpec, 0, len(switches))

	for _, sw := range switches {
		if sw.DeviceID == 0 {
			continue
		}
		out = append(out, agent.SwitchSpec{
			PCIBusID:       sw.BDF,
			UUID:           sw.UUID,
			PCIDeviceID:    sw.DeviceID,
			PCISubsystemID: sw.SubsystemID,
		})
	}
	if len(out) == 0 {
		return nil
	}

	return out
}

// compileNetwork resolves the profile's infiniband block into a NetworkShape.
// It parses the same bytes a second time through mockib's own partial schema,
// which already models this block and carries the default ladder the renderer
// expects; engine.YAMLConfig deliberately does not model it because the NVML
// engine never reads it.
func compileNetwork(data []byte, numGPUs int) (agent.NetworkShape, error) {
	var prof ibconfig.Profile
	if err := yaml.Unmarshal(data, &prof); err != nil {
		return agent.NetworkShape{}, fmt.Errorf("parse infiniband: %w", err)
	}
	if !prof.Infiniband.Enabled {
		return agent.NetworkShape{}, nil
	}

	// Resolve defaults here rather than leaving them to render time, so State
	// fully describes the node and Reload can compare two shapes for equality.
	ib := prof.Infiniband.Defaults()

	hcaCount := ib.HCACountOverride
	if hcaCount <= 0 {
		hcaCount = numGPUs * ib.HCAsPerGPU
	}

	return agent.NetworkShape{
		IBEnabled:        true,
		HCACount:         hcaCount,
		HCAType:          ib.HCAType,
		FWVersion:        ib.FWVersion,
		HWRev:            ib.HWRev,
		BoardID:          ib.BoardID,
		NodeDescTemplate: ib.NodeDescTemplate,
		LinkLayer:        ib.LinkLayer,
		RateGbps:         ib.RateGbps,
		PortState:        ib.PortState,
		PhysState:        ib.PhysState,
		GUIDPrefix:       ib.GUIDPrefix,
	}, nil
}
