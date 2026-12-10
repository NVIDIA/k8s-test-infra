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
	"github.com/google/uuid"
	"go.uber.org/zap"
	"sigs.k8s.io/yaml"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	ibconfig "github.com/NVIDIA/k8s-test-infra/internal/ib/config"
	"github.com/NVIDIA/k8s-test-infra/internal/nic/declaration"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/delivery"
	nvmlconfig "github.com/NVIDIA/k8s-test-infra/pkg/gpu/mocknvml/config"
	"github.com/NVIDIA/k8s-test-infra/pkg/gpu/mocknvml/engine"
)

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

	migPath := engine.MIGProfilesPathFor(f.configPath)
	migTable, err := engine.ReadMIGProfiles(migPath)
	if err != nil {
		f.send(ctx, ch, agent.Update{Err: err, At: time.Now()})
		return
	}

	h := inputsHash(data, topology, migTable)
	if h == *lastHash {
		f.log.Debug("watched documents unchanged; skipping reconcile")
		return // content unchanged
	}
	*lastHash = h

	state, err := compileStateWith(data, migTable, migPath, f.accepted)
	if err != nil {
		f.send(ctx, ch, agent.Update{Err: fmt.Errorf("%s: %w", f.configPath, err), At: time.Now()})
		return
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

// inputsHash digests every watched document so an edit to any of them is a
// change. Hashing the fixed-width sums keeps a byte from shifting across a
// boundary.
func inputsHash(config, topology, migTable []byte) [32]byte {
	c, t, m := sha256.Sum256(config), sha256.Sum256(topology), sha256.Sum256(migTable)

	joined := make([]byte, 0, len(c)+len(t)+len(m)+1)
	joined = append(joined, c[:]...)
	joined = append(joined, t[:]...)
	joined = append(joined, m[:]...)
	if migTable != nil {
		joined = append(joined, 1) // distinguish absent from present but empty
	}

	return sha256.Sum256(joined)
}

// compileStateWith prepares the file-only profile and NIC declaration before
// passing the typed baseline to the same projection used for delivery.
func compileStateWith(data, migTable []byte, migPath string, retained *declaration.Document) (*agent.State, error) {
	var profile nvmlconfig.YAMLConfig
	if err := yaml.Unmarshal(data, &profile); err != nil {
		return nil, fmt.Errorf("parse yaml: %w", err)
	}
	if migTable != nil {
		if err := engine.AttachMIGProfiles(&profile, migTable, migPath); err != nil {
			return nil, fmt.Errorf("resolve MIG profile table: %w", err)
		}
	}
	resolveFileVersions(&profile.System)
	// Validate the full profile before trimming, just as the library does for
	// a raw file. In particular GPU_COUNT must not hide a bad declaration.
	if err := engine.ValidateConfig(&profile); err != nil {
		return nil, err
	}

	count := resolveDeviceCount(profile)
	// Keep the declared count and explicitly described capped GPUs for NICs,
	// but give them the same active GPU addresses as the staged NVML config.
	profile.System.NumDevices = declaredDeviceCount(profile)
	node := agent.NodeMeta{NodeName: os.Getenv("NODE_NAME"), Hostname: os.Getenv("HOSTNAME"), HostRoot: "/host"}
	devices, err := resolveFileDevices(&profile, count, node)
	if err != nil {
		return nil, err
	}
	profile.Devices = devices
	cfg := profile
	cfg.System.NumDevices = count
	cfg.Devices = devices[:count]
	ib, err := prepareFileNetwork(data, count)
	if err != nil {
		return nil, err
	}
	state, err := projectFileConfiguration(&cfg, &ib, node)
	if err != nil {
		return nil, err
	}
	// NICs are a separate file-only declaration and still refer to GPUs in
	// the original profile, even those not exposed due to a GPU_COUNT cap.
	compileNICs(data, &profile, state, retained)
	return state, nil
}

func projectFileConfiguration(cfg *nvmlconfig.YAMLConfig, ib *ibconfig.Infiniband, node agent.NodeMeta) (*agent.State, error) {
	state, err := projectConfiguration(delivery.Configuration{NVML: cfg, Infiniband: ib}, LocalProjectionOptions(node))
	if err != nil {
		return nil, err
	}
	if state.Software.NVMLVersion == "" {
		state.Software.NVMLVersion = engine.BaseSoftwareVersions().NVMLVersion
	}
	return state, nil
}

func resolveFileVersions(sys *nvmlconfig.SystemConfig) {
	if sys.DriverVersion == "" {
		sys.DriverVersion = os.Getenv("DRIVER_VERSION")
	}
	defaults := engine.BaseSoftwareVersions()
	if sys.CUDAVersionMajor <= 0 {
		sys.CUDAVersionMajor, sys.CUDAVersionMinor = defaults.CUDAVersionMajor, defaults.CUDAVersionMinor
	}
	if sys.CUDAVersion == "" {
		sys.CUDAVersion = fmt.Sprintf("%d.%d", sys.CUDAVersionMajor, sys.CUDAVersionMinor)
	}
}

// resolveFileDevices puts the active devices first, keeping the remaining
// declarations available to the file-only NIC resolver.
func resolveFileDevices(profile *nvmlconfig.YAMLConfig, count int, node agent.NodeMeta) ([]nvmlconfig.DeviceOverride, error) {
	name, err := fileGPUUUIDNodeName(node)
	if err != nil {
		return nil, err
	}
	devices, stems := arrangeFileDevices(profile.Devices, count)
	bdfs := filePCIClaims(profile, devices[:count])
	for i := range count {
		device := &devices[i]
		device.Index = i
		minor := profile.GetDeviceMinorNumber(i)
		device.MinorNumber = &minor
		if device.UUID == "" {
			device.UUID = allocateFileUUID(name, i, stems)
		}
		if device.PCI == nil || device.PCI.BusID == "" {
			bdf := engine.BaseDevicePCIBusID(i)
			key := fileBDFKey(bdf)
			if owner := bdfs[key]; owner != "" {
				return nil, fmt.Errorf("duplicate pci bus id: %s (device %d fallback and %s)", key, i, owner)
			}
			bdfs[key] = fmt.Sprintf("device %d fallback", i)
			device.PCI = filePCIWithBDF(profile, device, bdf)
		}
	}
	return devices, nil
}

func arrangeFileDevices(declared []nvmlconfig.DeviceOverride, count int) ([]nvmlconfig.DeviceOverride, map[string]bool) {
	devices := make([]nvmlconfig.DeviceOverride, count)
	stems := make(map[string]bool, len(declared))
	for _, device := range declared {
		if device.Index >= 0 && device.Index < count {
			devices[device.Index] = device
		} else {
			devices = append(devices, device)
		}
		if device.UUID != "" {
			stems[strings.ToLower(engine.MIGDeviceUUIDStem(device.UUID))] = true
		}
	}
	return devices, stems
}

func fileGPUUUIDNodeName(node agent.NodeMeta) (string, error) {
	if node.NodeName != "" {
		return node.NodeName, nil
	}
	if node.Hostname != "" {
		return node.Hostname, nil
	}
	hostname, err := os.Hostname()
	if err != nil {
		return "", fmt.Errorf("get local hostname: %w", err)
	}
	return hostname, nil
}

func fileGPUUUID(name string, candidate int) string {
	return "GPU-" + uuid.NewSHA1(uuid.NameSpaceOID, fmt.Appendf(nil, "mokka-gpu:%s:%d", name, candidate)).String()
}

func allocateFileUUID(name string, index int, stems map[string]bool) string {
	// Keep each index's preferred UUID unless it is reserved. The stride
	// keeps any alternate out of the other indices' candidate sequences.
	for candidate := index; ; candidate += nvmlconfig.MaxDevices {
		uuid := fileGPUUUID(name, candidate)
		stem := strings.ToLower(engine.MIGDeviceUUIDStem(uuid))
		if !stems[stem] {
			stems[stem] = true
			return uuid
		}
	}
}

func filePCIClaims(profile *nvmlconfig.YAMLConfig, active []nvmlconfig.DeviceOverride) map[string]string {
	bdfs := make(map[string]string, len(active))
	for _, device := range active {
		if device.PCI != nil && device.PCI.BusID != "" {
			bdfs[fileBDFKey(device.PCI.BusID)] = fmt.Sprintf("device %d", device.Index)
		}
	}
	if profile.NVLink != nil {
		for i, sw := range profile.NVLink.Switches {
			bdfs[fileBDFKey(sw.BDF)] = fmt.Sprintf("nvlink.switches[%d]", i)
		}
	}
	return bdfs
}

// Compare alternate spellings of a BDF as NVML does, without rewriting the
// declared address used by the rest of the profile.
func fileBDFKey(bdf string) string {
	domain, bus, device, function, err := engine.ParsePCIBusID(bdf)
	if err != nil {
		return strings.ToLower(bdf)
	}
	return fmt.Sprintf("%04x:%02x:%02x.%x", domain, bus, device, function)
}

func filePCIWithBDF(profile *nvmlconfig.YAMLConfig, device *nvmlconfig.DeviceOverride, bdf string) *nvmlconfig.PCIConfig {
	pci := nvmlconfig.PCIConfig{}
	if device.PCI != nil {
		pci = *device.PCI
	} else if profile.DeviceDefaults.PCI == nil {
		// Materializing the BDF must not suppress the engine's no-PCI-block defaults.
		pci.DeviceID, pci.SubsystemID = engine.BasePCIDeviceID, engine.BasePCISubsystemID
	}
	pci.BusID = bdf
	return &pci
}

// resolveDeviceCount returns the active GPU count from the profile, applying
// system.num_devices and then the GPU_COUNT env var as successive overrides.
func resolveDeviceCount(cfg nvmlconfig.YAMLConfig) int {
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
	if n > nvmlconfig.MaxDevices {
		zap.L().Warn("profile exceeds the NVML mock device limit; capping",
			zap.Int("requested", n), zap.Int("limit", nvmlconfig.MaxDevices))
	}
	return min(n, nvmlconfig.MaxDevices)
}

// declaredDeviceCount is the GPU count the profile declares, before GPU_COUNT
// trims it.
func declaredDeviceCount(cfg nvmlconfig.YAMLConfig) int {
	n := len(cfg.Devices)
	if n == 0 {
		n = 8
	}
	if cfg.System.NumDevices > 0 {
		n = cfg.System.NumDevices
	}
	return n
}

// prepareFileNetwork resolves the chart/profile IB defaults and count once.
func prepareFileNetwork(data []byte, numGPUs int) (ibconfig.Infiniband, error) {
	var prof ibconfig.Profile
	if err := yaml.Unmarshal(data, &prof); err != nil {
		return ibconfig.Infiniband{}, fmt.Errorf("parse infiniband: %w", err)
	}
	if !prof.Infiniband.Enabled {
		return prof.Infiniband, nil
	}
	ib := prof.Infiniband.Defaults()
	if ib.HCACountOverride <= 0 {
		ib.HCACountOverride = numGPUs * ib.HCAsPerGPU
	}
	return ib, nil
}
