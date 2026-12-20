// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Package main is the entry point for the node-agent binary.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/NVIDIA/k8s-test-infra/internal/agent/imex"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/migcaps"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/netdev"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/numa"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/numatopology"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/nvlink"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/pcibus"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/pcidomain"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/podevents"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/procdriver"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/rdmasource"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/sysoverlay"
	"github.com/urfave/cli/v3"
	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	crisim "github.com/NVIDIA/k8s-test-infra/internal/agent/cri"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/fabricmanager"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/gpudriver"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/host"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/ib"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/kernellog"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/source"
	"github.com/NVIDIA/k8s-test-infra/internal/cri"
	"github.com/NVIDIA/k8s-test-infra/internal/cri/containerd"
	"github.com/NVIDIA/k8s-test-infra/internal/faultapi"
	"github.com/NVIDIA/k8s-test-infra/internal/features"
	"github.com/NVIDIA/k8s-test-infra/internal/health"
	"github.com/NVIDIA/k8s-test-infra/internal/logging"
	"github.com/NVIDIA/k8s-test-infra/internal/rdmadev"
	"github.com/NVIDIA/k8s-test-infra/internal/staginggate"
	"github.com/NVIDIA/k8s-test-infra/pkg/gpu/mocknvml/engine"
)

func main() {
	if err := newCLI().Run(context.Background(), os.Args); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "node-agent: %v\n", err)
		os.Exit(1)
	}
}

func newCLI() *cli.Command {
	return &cli.Command{
		Name:  "node-agent",
		Usage: "Mokka Node Agent — simulates GPU infrastructure on a single node",
		Commands: []*cli.Command{
			startCommand(),
			purgeCommand(),
		},
	}
}

func startCommand() *cli.Command {
	return &cli.Command{
		Name:   "start",
		Usage:  "start the node agent",
		Flags:  startFlags(),
		Action: runStart,
	}
}

// startFlags returns the start command's flags.
func startFlags() []cli.Flag {
	return []cli.Flag{
		features.CLIFlag(),
		&cli.BoolFlag{Name: "numa-simulation", Usage: "simulate the host NUMA topology and configure and restart kubelet", Sources: cli.EnvVars("MOKKA_NUMA_SIMULATION")},
		&cli.StringFlag{Name: "numa-memory-manager-policy", Value: "none", Usage: "Memory Manager policy (none or static)", Sources: cli.EnvVars("MOKKA_NUMA_MEMORY_MANAGER_POLICY")},
		&cli.StringFlag{Name: "numa-system-reserved-cpu", Usage: "system CPU reservation instead of an explicit reserved CPU list", Sources: cli.EnvVars("MOKKA_NUMA_SYSTEM_RESERVED_CPU")},
		&cli.StringFlag{Name: "numa-system-reserved-memory", Value: "256Mi", Usage: "system memory reservation when Memory Manager is Static", Sources: cli.EnvVars("MOKKA_NUMA_SYSTEM_RESERVED_MEMORY")},
		&cli.StringFlag{Name: "numa-cpu-manager-policy", Value: "none", Usage: "CPU Manager policy (none or static)", Sources: cli.EnvVars("MOKKA_NUMA_CPU_MANAGER_POLICY")},
		&cli.StringFlag{Name: "numa-reserved-cpus", Usage: "CPU IDs reserved for system processes; static defaults to the first simulated-zone CPU", Sources: cli.EnvVars("MOKKA_NUMA_RESERVED_CPUS")},
		&cli.StringFlag{Name: "numa-topology-manager-policy", Value: "single-numa-node", Usage: "kubelet topology policy for NUMA simulation", Sources: cli.EnvVars("MOKKA_NUMA_TOPOLOGY_MANAGER_POLICY")},

		&cli.StringFlag{
			Name:    "log-level",
			Value:   "info",
			Sources: cli.EnvVars("MOKKA_LOG_LEVEL"),
		},
		&cli.StringFlag{
			Name:    "log-format",
			Value:   "json",
			Sources: cli.EnvVars("MOKKA_LOG_FORMAT"),
		},
		&cli.StringFlag{
			Name:    "config",
			Usage:   "path to mock-nvml YAML profile",
			Sources: cli.EnvVars("MOKKA_AGENT_CONFIG"),
		},
		&cli.StringFlag{
			Name:    "topology",
			Usage:   "path to the cluster ComputeDomain topology document; unset where the cluster declares no topology",
			Sources: cli.EnvVars("MOKKA_AGENT_TOPOLOGY"),
		},
		&cli.StringFlag{
			Name:    "identity-derive",
			Usage:   "make GPU UUIDs, serials and rack position unique per node: '' keeps the profile's, 'node' derives them from the NODE_NAME environment variable",
			Sources: cli.EnvVars(engine.EnvIdentityDerive),
			Action:  validateIdentityDerive,
		},
		&cli.StringFlag{
			Name:    "mode",
			Value:   string(modeNode),
			Sources: cli.EnvVars("MOKKA_AGENT_MODE"),
			Usage:   "where the agent runs: node, in a pod on a Kubernetes node, or standalone, as a service on a host without Kubernetes, which defaults --host-root and --host-fs to /, --nfd-features to false, --api-socket to " + faultapi.DefaultSocket + " and the NodeNetworkSurfaces feature gate to off",
		},
		&cli.StringFlag{
			Name:    "host-root",
			Value:   "/host",
			Sources: cli.EnvVars("MOKKA_AGENT_HOST_ROOT"),
		},
		&cli.StringFlag{
			Name:    "payload-root",
			Value:   "/",
			Sources: cli.EnvVars("MOKKA_AGENT_PAYLOAD_ROOT"),
			Usage:   "absolute directory holding the image layout the mock libraries, nvidia-smi and shims are staged from: / in the node agent's image, or where a release tarball is unpacked",
		},
		&cli.BoolFlag{
			Name:  "nfd-features",
			Value: true,
			// The help shows a bool flag's default only from DefaultText.
			DefaultText: "true",
			Sources:     cli.EnvVars("MOKKA_AGENT_NFD_FEATURES"),
			Usage:       "write the NFD local-source feature file, from which NFD labels the node feature.node.kubernetes.io/pci-10de.present=true",
		},
		&cli.StringFlag{
			Name:    "health-addr",
			Value:   ":9090",
			Sources: cli.EnvVars("MOKKA_AGENT_HEALTH_ADDR"),
		},
		// Not rooted at --host-root: the socket is bound at the path given,
		// which in standalone mode is on the host itself.
		&cli.StringFlag{
			Name:    "api-socket",
			Sources: cli.EnvVars("MOKKA_AGENT_API_SOCKET"),
			Usage:   "Unix socket, mode 0660, the fault API serves on without a token; --mode=standalone defaults it to " + faultapi.DefaultSocket + " ('' serves none)",
		},
		&cli.StringFlag{
			Name:    "api-addr",
			Sources: cli.EnvVars("MOKKA_AGENT_API_ADDR"),
			Usage:   "TCP address the fault API serves on over TLS, each request with the bearer token; needs --api-tls-cert, --api-tls-key and --api-token-file ('' serves none)",
		},
		&cli.StringFlag{
			Name:    "api-tls-cert",
			Sources: cli.EnvVars("MOKKA_AGENT_API_TLS_CERT"),
			Usage:   "PEM certificate the fault API presents on --api-addr",
		},
		&cli.StringFlag{
			Name:    "api-tls-key",
			Sources: cli.EnvVars("MOKKA_AGENT_API_TLS_KEY"),
			Usage:   "PEM private key of --api-tls-cert",
		},
		&cli.StringFlag{
			Name:    "api-token-file",
			Sources: cli.EnvVars("MOKKA_AGENT_API_TOKEN_FILE"),
			Usage:   "file holding the bearer token a request on --api-addr carries, without surrounding whitespace",
		},
		&cli.StringFlag{
			Name:    "rdma-placeholders-addr",
			Usage:   "loopback address and port for the NRI plugin's requests for RDMA placeholders; empty serves none",
			Sources: cli.EnvVars("MOKKA_AGENT_RDMA_PLACEHOLDERS_ADDR"),
		},
		&cli.StringFlag{
			Name:    "ib-mode",
			Value:   "off",
			Usage:   "InfiniBand simulation tier: off, sysfs (render only) or full (adds the mock-ib daemon)",
			Sources: cli.EnvVars("MOCK_IB"),
		},
		&cli.IntFlag{
			Name:    "ib-fabric-port",
			Value:   18515,
			Usage:   "TCP port for the cross-pod mock-ib fabric relay",
			Sources: cli.EnvVars("MOCK_IB_PING_PORT"),
		},
		&cli.BoolFlag{
			Name:    "ib-fabric",
			Usage:   "enable the cross-pod fabric relay; required for multi-node ibping and iblinkinfo",
			Sources: cli.EnvVars("MOCK_IB_PING_FABRIC"),
		},
		// Not rooted at --host-root: the deployment grants the kernel log
		// as a device mount at its own path, rather than through /host.
		&cli.StringFlag{
			Name:    "kernel-log",
			Value:   kernellog.DefaultPath,
			Usage:   "kernel log to announce injected Xids on, as a driver's printk does ('' announces nowhere)",
			Sources: cli.EnvVars("MOCK_NVML_KMSG"),
		},
		// Not rooted at --host-root: the deployment mounts the socket's
		// host directory at the same path, where node daemons look.
		&cli.StringFlag{
			Name:    "lldpd-socket",
			Value:   netdev.DefaultLLDPSocket,
			Usage:   "control socket of the node's lldpd, which lists each simulated Ethernet port's switch",
			Sources: cli.EnvVars("MOKKA_LLDPD_SOCKET"),
		},
		&cli.IntFlag{
			Name:    "lldpd-socket-group",
			Usage:   "numeric group that may use the lldpd socket, with mode 0660",
			Sources: cli.EnvVars("MOKKA_LLDPD_SOCKET_GROUP"),
		},
		&cli.DurationFlag{
			Name:    "fabricmanager-init-delay",
			Usage:   "withhold fabric readiness for this long, simulating NVSwitch registration latency",
			Sources: cli.EnvVars("MOCK_FABRICMANAGER_INIT_DELAY"),
		},
		// The node's /lib/modules must be mounted at the same path.
		&cli.BoolFlag{
			Name:    "load-rdma-modules",
			Sources: cli.EnvVars("MOKKA_LOAD_RDMA_MODULES"),
			Usage:   "load ib_core, ib_uverbs and ib_umad on a node whose kernel lacks /sys/class/infiniband, infiniband_verbs or infiniband_mad, so selected containers get the simulated RDMA classes (NodeNetworkSurfaces)",
		},
		&cli.StringFlag{
			Name:    "stale-ports-path",
			Sources: cli.EnvVars("MOKKA_STALE_PORTS_PATH"),
			Usage:   "file where the NRI plugin lists the running selected containers that need a restart to see their re-created ports; each change is a Warning Event ('' watches none)",
		},
		&cli.BoolFlag{
			Name:    "pci-discovery",
			Sources: cli.EnvVars("MOKKA_AGENT_PCI_DISCOVERY"),
			Usage:   "prepare the merged PCI tree for NRI discovery selectors",
		},
		// Empty disables the gate; the chart sets it when NRI is enabled.
		// It must sit outside the injected overlay, or any workload could
		// hold the lock and stall staging.
		&cli.StringFlag{
			Name:    "staging-lock-path",
			Sources: cli.EnvVars("MOKKA_AGENT_STAGING_LOCK_PATH"),
			Usage:   "lock file NRI shares while deciding adjustments; staging and teardown take it exclusively ('' disables)",
		},
		&cli.StringFlag{
			Name:    "imex-provided-dir",
			Value:   imex.DefaultProvidedDir,
			Sources: cli.EnvVars("MOKKA_IMEX_PROVIDED_DIR"),
			Usage:   "directory holding the pinned IMEX archive under its NVIDIA file name; staged on multi-node NVLink profiles",
		},
		&cli.DurationFlag{
			Name:    "imex-download-timeout",
			Value:   imex.DefaultDownloadTimeout,
			Sources: cli.EnvVars("MOKKA_IMEX_DOWNLOAD_TIMEOUT"),
			Usage:   "time limit of one IMEX archive download attempt while the IMEXDownload feature gate is on",
		},
		&cli.DurationFlag{
			Name:    "shutdown-timeout",
			Value:   30 * time.Second,
			Sources: cli.EnvVars("MOKKA_AGENT_SHUTDOWN_TIMEOUT"),
			Usage:   "maximum time to wait for simulators to revoke and discard on SIGINT/SIGTERM",
		},
		&cli.DurationFlag{
			Name:    "resync-interval",
			Value:   1 * time.Minute,
			Sources: cli.EnvVars("MOKKA_AGENT_RESYNC_INTERVAL"),
			Usage:   "re-read --config and --topology this often regardless of filesystem events; 0 relies on events alone",
		},
		&cli.StringFlag{
			Name:    "container-runtime",
			Sources: cli.EnvVars("MOKKA_AGENT_CONTAINER_RUNTIME"),
			Usage:   "set up the nvidia handler in this container runtime (containerd), reverted when the agent stops; '' leaves the container runtime alone",
		},
		&cli.StringFlag{
			Name:    "container-runtime-restart",
			Value:   string(cri.RestartSystemd),
			Sources: cli.EnvVars("MOKKA_AGENT_CONTAINER_RUNTIME_RESTART"),
			Usage:   "how the container runtime picks up a configuration change: systemd, or none to leave the restart to the operator",
		},
		// The runtime's own defaults apply when these are empty, so the
		// same flags serve every runtime.
		&cli.StringFlag{
			Name:    "container-runtime-config",
			Sources: cli.EnvVars("MOKKA_AGENT_CONTAINER_RUNTIME_CONFIG"),
			Usage:   "the container runtime's main configuration file on the host ('' takes the runtime's default)",
		},
		&cli.StringFlag{
			Name:    "container-runtime-config-dir",
			Sources: cli.EnvVars("MOKKA_AGENT_CONTAINER_RUNTIME_CONFIG_DIR"),
			Usage:   "the container runtime's config dir on the host, where Mokka's config file goes ('' takes the runtime's default)",
		},
		&cli.StringFlag{
			Name:    "container-runtime-systemd-unit",
			Sources: cli.EnvVars("MOKKA_AGENT_CONTAINER_RUNTIME_SYSTEMD_UNIT"),
			Usage:   "the systemd unit that runs the container runtime ('' takes the runtime's default)",
		},
		&cli.StringFlag{
			Name:    "container-runtime-nri-socket",
			Sources: cli.EnvVars("MOKKA_AGENT_CONTAINER_RUNTIME_NRI_SOCKET"),
			Usage:   "turn NRI on in the container runtime at this socket on the host, where the NRI plugin connects ('' leaves NRI as the node has it)",
		},
		// The host's whole root filesystem, which the host's own systemctl
		// runs chrooted into. The chart mounts it read-only at /host, the
		// same path as --host-root, with what the agent writes mounted
		// read-write inside it.
		&cli.StringFlag{
			Name:    "host-fs",
			Value:   "/host",
			Sources: cli.EnvVars("MOKKA_AGENT_HOST_FS"),
			Usage:   "the host's root filesystem; systemctl runs chrooted into it to restart the container runtime",
		},
	}
}

func runStart(ctx context.Context, cmd *cli.Command) error {
	log, err := newLogger(cmd)
	if err != nil {
		return err
	}
	defer func() { _ = log.Sync() }()

	m, err := configureGatesAndMode(cmd, log)
	if err != nil {
		return err
	}

	configPath := cmd.String("config")
	if configPath == "" {
		return errors.New("--config is required")
	}

	ibMode, err := ib.ParseMode(cmd.String("ib-mode"))
	if err != nil {
		return err
	}

	signalCtx, cancel := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	shutdownTimeout := cmd.Duration("shutdown-timeout")
	resyncInterval := cmd.Duration("resync-interval")

	fileSource := newFileSource(cmd, configPath, resyncInterval, log)

	healthSrv := health.NewServer(cmd.String("health-addr"), shutdownTimeout)

	h, criOpts, err := hostAndCRIOptions(cmd)
	if err != nil {
		return err
	}

	api, err := faultAPI(cmd, h, shutdownTimeout)
	if err != nil {
		return err
	}

	// Node mode clears the runtime state on every start, standalone mode only
	// on a new boot or a profile change (resetForMode).
	// TODO: in node mode, consider keeping that state in the container's own
	// filesystem, so a container restart resets it without this call.
	if err := resetForMode(h, m, configPath, log); err != nil {
		return err
	}

	log.Info("starting node agent",
		zap.String("mode", cmd.String("mode")),
		zap.String("config", configPath),
		zap.String("topology", cmd.String("topology")),
		zap.String("host_root", cmd.String("host-root")),
		zap.String("payload_root", h.Payload),
		zap.Bool("nfd_features", cmd.Bool("nfd-features")),
		zap.String("health_addr", cmd.String("health-addr")),
		zap.String("api_socket", cmd.String("api-socket")),
		zap.String("api_addr", cmd.String("api-addr")),
		zap.String("ib_mode", string(ibMode)),
		zap.Bool("ib_fabric", cmd.Bool("ib-fabric")),
		zap.Duration("shutdown_timeout", shutdownTimeout),
		zap.Duration("resync_interval", resyncInterval),
		zap.String("container_runtime", cmd.String("container-runtime")),
		zap.String("container_runtime_restart", cmd.String("container-runtime-restart")),
		zap.String("container_runtime_config", cmd.String("container-runtime-config")),
		zap.String("container_runtime_config_dir", cmd.String("container-runtime-config-dir")),
		zap.String("container_runtime_systemd_unit", cmd.String("container-runtime-systemd-unit")),
		zap.String("container_runtime_nri_socket", cmd.String("container-runtime-nri-socket")),
		zap.String("host_fs", cmd.String("host-fs")),
		zap.Bool("load_rdma_modules", cmd.Bool("load-rdma-modules")),
		zap.Bool("numa_simulation", cmd.Bool("numa-simulation")),
		zap.String("numa_topology_manager_policy", cmd.String("numa-topology-manager-policy")),
		zap.String("numa_cpu_manager_policy", cmd.String("numa-cpu-manager-policy")),
		zap.String("numa_memory_manager_policy", cmd.String("numa-memory-manager-policy")),
		zap.String("numa_reserved_cpus", cmd.String("numa-reserved-cpus")),
		zap.String("numa_system_reserved_cpu", cmd.String("numa-system-reserved-cpu")),
		zap.String("numa_system_reserved_memory", cmd.String("numa-system-reserved-memory")),
	)

	enrichers := nodeEnrichers(h, pcidomain.Options{
		NetworkSurfaces: features.Enabled(features.NodeNetworkSurfaces),
		PCIDiscovery:    cmd.Bool("pci-discovery"),
	}, ibMode != ib.ModeOff, cmd.Bool("numa-simulation"))

	events, stopEvents := podEvents(log)
	defer stopEvents()

	pluginLock := createPluginLock(cmd.String("staging-lock-path"), log)

	// Fail-open surfaces publish their /readyz components here.
	board := health.NewBoard()
	netdevSim, err := netdev.New(h, netdev.Options{
		Enabled:         features.Enabled(features.NodeNetworkSurfaces),
		Events:          events,
		Board:           board,
		StagingLockPath: cmd.String("staging-lock-path"),
		LLDPSocket:      cmd.String("lldpd-socket"),
		LLDPSocketGroup: cmd.Int("lldpd-socket-group"),
		NodeName:        nodeName(),
	})
	if err != nil {
		return err
	}
	ibSim := ib.New(h, ib.Options{
		Mode:    ibMode,
		TCPPort: cmd.Int("ib-fabric-port"),
		Fabric:  cmd.Bool("ib-fabric"),
	})
	simulators, err := buildSimulators(cmd, h, board, simulatorDeps{
		mode: m, events: events, pluginLock: pluginLock, ib: ibSim, cri: criOpts, netdev: netdevSim,
	})
	if err != nil {
		return err
	}
	a := agent.New(agent.Config{
		Board:           board,
		Simulators:      simulators,
		Enrichers:       enrichers,
		Source:          fileSource,
		Log:             log,
		ShutdownTimeout: shutdownTimeout,
		StagingLockPath: cmd.String("staging-lock-path"),
		Events:          events,
	})

	healthSrv.SetLiveness(a.Liveness)
	healthSrv.SetReadiness(a.Readiness)
	healthSrv.SetStaged(a.Staged)
	healthSrv.SetStarted(a.Started)

	g, gctx := errgroup.WithContext(signalCtx)
	g.Go(func() error { return healthSrv.Run(gctx) })
	g.Go(func() error { return a.Run(gctx) })
	g.Go(func() error { return api.Serve(gctx) })
	g.Go(func() error {
		servePlaceholders(gctx, cmd.String("rdma-placeholders-addr"), ibSim.MakeRDMAPlaceholders, board)
		return nil
	})
	g.Go(func() error {
		sysoverlay.WatchStalePorts(gctx, cmd.String("stale-ports-path"), staleCheckInterval, events)
		return nil
	})
	return g.Wait()
}

// newLogger returns the logger --log-level and --log-format configure.
func newLogger(cmd *cli.Command) (*zap.Logger, error) {
	level, err := logging.ParseLevel(cmd.String("log-level"))
	if err != nil {
		return nil, err
	}
	format, err := logging.ParseFormat(cmd.String("log-format"))
	if err != nil {
		return nil, err
	}

	return logging.NewLogger(logging.Config{Level: level, Format: format}), nil
}

// hostAndCRIOptions returns the host the simulators write to and the cri
// simulator's options. Both come from the command line alone, so start fails on
// a flag either rejects before the agent changes anything on the node.
func hostAndCRIOptions(cmd *cli.Command) (*host.Host, crisim.Options, error) {
	h, err := newHost(cmd)
	if err != nil {
		return nil, crisim.Options{}, err
	}

	criOpts, err := criOptions(cmd, h)
	if err != nil {
		return nil, crisim.Options{}, err
	}

	return h, criOpts, nil
}

// faultAPI returns the fault API that --api-socket and --api-addr configure,
// with its listeners bound, so a bad TLS setup or another agent on the socket
// fails the start before the agent resets or stages anything. The API reads
// the profile the gpudriver simulator stages and writes the override document
// beside it.
func faultAPI(cmd *cli.Command, h *host.Host, shutdownTimeout time.Duration) (*faultapi.Server, error) {
	api, err := faultapi.New(faultapi.Config{
		Socket:          cmd.String("api-socket"),
		Addr:            cmd.String("api-addr"),
		TLSCert:         cmd.String("api-tls-cert"),
		TLSKey:          cmd.String("api-tls-key"),
		TokenFile:       cmd.String("api-token-file"),
		ConfigPath:      h.RootPath("driver/config/config.yaml"),
		OverridesPath:   h.RootPath("driver/config/overrides.yaml"),
		ShutdownTimeout: shutdownTimeout,
	})
	if err != nil {
		return nil, err
	}

	if err := api.Listen(); err != nil {
		return nil, err
	}

	return api, nil
}

// newHost returns the host the simulators write to under --host-root, staging
// from the image layout under --payload-root.
func newHost(cmd *cli.Command) (*host.Host, error) {
	payload := cmd.String("payload-root")
	if !filepath.IsAbs(payload) {
		return nil, fmt.Errorf("--payload-root must be absolute, got %q", payload)
	}

	h := host.New(cmd.String("host-root"))
	h.Payload = payload

	return h, nil
}

// nodeEnrichers is the agent's enricher chain. PCI domains move first: it
// reads the NodeNetworkSurfaces gate, the only part that does,
// into State.NetworkSurfaces, and every later enricher and simulator reads
// that and the addresses the node renders. The RDMA source is decided once
// per State, gate on or off, so pcibus and ib, which stage concurrently, never
// disagree on it, and /readyz always says which path the node runs. With NUMA
// disabled, nothing reads the node's CPU and memory layout.
func nodeEnrichers(h *host.Host, pci pcidomain.Options, ibSimulated, numaSimulation bool) []agent.Enricher {
	enrichers := []agent.Enricher{pcidomain.NewEnricher(h, pci), rdmasource.NewEnricher(ibSimulated)}
	if numaSimulation {
		enrichers = append(enrichers, numatopology.NewEnricher(h))
	}
	return enrichers
}

// staleCheckInterval paces the reading of the NRI plugin's list of
// containers that need a restart.
const staleCheckInterval = 10 * time.Second

// rdmaPlaceholdersComponent is the readiness component that reports a
// placeholder listener that failed.
const rdmaPlaceholdersComponent = "rdma-placeholders"

// servePlaceholders serves the NRI plugin's placeholder requests on addr
// until ctx is done. It fails open: without the listener, a privileged RDMA
// daemon whose spec lists a device file the simulation lacks keeps the
// node's own /sys and device files, and the rest of the node is served, so
// a failure is logged and reported on board, not returned.
func servePlaceholders(ctx context.Context, addr string, makePlaceholders func([]string) error, board *health.Board) {
	if err := rdmadev.ServePlaceholders(ctx, addr, makePlaceholders); err != nil {
		zap.L().Warn("not serving RDMA placeholders; privileged RDMA daemons may keep the node's own /sys and device files", zap.Error(err))
		board.Set(rdmaPlaceholdersComponent, health.Unhealthy("%v", err))
	}
}

// simulatorDeps are what the simulators take from the agent's setup beyond
// the command line.
type simulatorDeps struct {
	// mode is --mode as runStart parsed it.
	mode       agentMode
	events     agent.Events
	pluginLock string
	ib         *ib.Simulator
	cri        crisim.Options
	netdev     agent.Simulator
}

func buildSimulators(cmd *cli.Command, h *host.Host, board *health.Board, deps simulatorDeps) ([]agent.Simulator, error) {
	numaSimulator, err := numa.New(h, numa.Options{
		Enabled:              cmd.Bool("numa-simulation"),
		Policy:               cmd.String("numa-topology-manager-policy"),
		CPUManagerPolicy:     cmd.String("numa-cpu-manager-policy"),
		ReservedCPUs:         cmd.String("numa-reserved-cpus"),
		MemoryManagerPolicy:  cmd.String("numa-memory-manager-policy"),
		SystemReservedMemory: cmd.String("numa-system-reserved-memory"),
		SystemReservedCPU:    cmd.String("numa-system-reserved-cpu"),
	})
	if err != nil {
		return nil, err
	}

	surfaces, err := failOpenSurfaces(h, board, surfaceOptions{
		PCIDiscovery:    cmd.Bool("pci-discovery"),
		Enabled:         features.Enabled(features.NodeNetworkSurfaces),
		PluginLockPath:  deps.pluginLock,
		Events:          deps.events,
		StagingLockPath: cmd.String("staging-lock-path"),
		LoadRDMAModules: cmd.Bool("load-rdma-modules"),
	})
	if err != nil {
		return nil, err
	}

	kernelLogOpts := kernellog.Options{Path: cmd.String("kernel-log")}
	if deps.mode == modeStandalone {
		// A standalone restart within one boot keeps the faults, so the next
		// agent must not print their Xids again.
		kernelLogOpts.StateFile = h.RootPath(kernellog.StateRelPath)
	}

	return append([]agent.Simulator{
		numaSimulator,
		gpudriver.New(h),
		pcibus.New(h, pcibus.Options{SkipNFD: !cmd.Bool("nfd-features")}),
		deps.netdev,
		crisim.New(h, deps.cri),
		imex.New(h, imex.Options{
			ProvidedDir:     cmd.String("imex-provided-dir"),
			Download:        features.Enabled(features.IMEXDownload),
			DownloadTimeout: cmd.Duration("imex-download-timeout"),
		}),
		migcaps.New(h),
		nvlink.New(h),
		kernellog.New(h, kernelLogOpts),
		fabricmanager.New(h, fabricmanager.Options{
			InitDelay: cmd.Duration("fabricmanager-init-delay"),
		}),
		deps.ib,
	}, surfaces...), nil
}

// surfaceOptions are the settings the fail-open surfaces share.
type surfaceOptions struct {
	PCIDiscovery bool
	// Enabled is the NodeNetworkSurfaces gate.
	Enabled bool
	// PluginLockPath is the NRI plugin's lifetime lock; empty without one.
	PluginLockPath string
	// Events records on the node agent's pod.
	Events agent.Events
	// StagingLockPath is the agent's staging lock.
	StagingLockPath string
	// LoadRDMAModules loads the RDMA modules a node without RDMA hardware
	// lacks.
	LoadRDMAModules bool
}

// failOpenSurfaces builds the simulators that report on the Board instead of
// failing /readyz. Each one requires the Board, so a wiring mistake fails the
// agent's start rather than dropping a component from /readyz.
func failOpenSurfaces(h *host.Host, board *health.Board, opts surfaceOptions) ([]agent.Simulator, error) {
	procDriver, err := procdriver.New(h, procdriver.Options{
		Enabled:        opts.Enabled,
		PluginLockPath: opts.PluginLockPath,
		Events:         opts.Events,
		Board:          board,
	})
	if err != nil {
		return nil, err
	}
	var loadModule func(string) error
	if opts.LoadRDMAModules {
		loadModule = sysoverlay.Modprobe
	}
	sysOverlay, err := sysoverlay.New(h, sysoverlay.Options{
		PCIDiscovery:    opts.PCIDiscovery,
		Enabled:         opts.Enabled,
		Events:          opts.Events,
		Board:           board,
		StagingLockPath: opts.StagingLockPath,
		LoadModule:      loadModule,
	})
	if err != nil {
		return nil, err
	}
	return []agent.Simulator{procDriver, sysOverlay}, nil
}

// criOptions builds the cri simulator's options: without --container-runtime
// it only publishes the CDI specs and leaves the container runtime alone.
func criOptions(cmd *cli.Command, h *host.Host) (crisim.Options, error) {
	name, opts, err := runtimeOptions(cmd, h)
	if err != nil || name == "" {
		return crisim.Options{}, err
	}

	rt, err := newRuntime(name, opts)
	if err != nil {
		return crisim.Options{}, err
	}

	return crisim.Options{Runtime: rt, ToolkitSource: h.PayloadPath(cri.DefaultToolkitSource)}, nil
}

// runtimeOptions reads the container runtime flags: the runtime's name, empty
// when the setup is off, and what every Runtime shares.
func runtimeOptions(cmd *cli.Command, h *host.Host) (string, cri.RuntimeOptions, error) {
	name := cmd.String("container-runtime")
	if name == "" {
		return "", cri.RuntimeOptions{}, nil
	}

	mode, err := cri.ParseRestartMode(cmd.String("container-runtime-restart"))
	if err != nil {
		return "", cri.RuntimeOptions{}, fmt.Errorf("--container-runtime-restart: %w", err)
	}

	if root := cmd.String("host-fs"); root == "" {
		return "", cri.RuntimeOptions{}, errors.New("--host-fs is required with --container-runtime")
	}

	for _, flag := range []string{
		"host-fs",
		"container-runtime-config",
		"container-runtime-config-dir",
		"container-runtime-nri-socket",
	} {
		if p := cmd.String(flag); p != "" && !filepath.IsAbs(p) {
			return "", cri.RuntimeOptions{}, fmt.Errorf("--%s must be an absolute path, got %q", flag, p)
		}
	}

	return name, cri.RuntimeOptions{
		NvidiaCTK:   filepath.Join(h.PayloadPath(cri.DefaultToolkitSource), "nvidia-ctk"),
		Chroot:      cri.Chroot{Root: cmd.String("host-fs")},
		ConfigPath:  cmd.String("container-runtime-config"),
		ConfigDir:   cmd.String("container-runtime-config-dir"),
		Unit:        cmd.String("container-runtime-systemd-unit"),
		RestartMode: mode,
		NRISocket:   cmd.String("container-runtime-nri-socket"),
	}, nil
}

// newRuntime returns the Runtime for the named container runtime. A runtime
// Mokka can set up gets its case here.
func newRuntime(name string, opts cri.RuntimeOptions) (cri.Runtime, error) {
	switch name {
	case "containerd":
		return containerd.New(opts)
	default:
		return nil, fmt.Errorf("unsupported container runtime %q (supported: containerd)", name)
	}
}

// newFileSource watches the profile and, when --identity-derive is node, makes
// the identities it stages unique to this node. The flag's Action has already
// rejected an unknown mode and a missing NODE_NAME.
func newFileSource(cmd *cli.Command, configPath string, resyncInterval time.Duration, log *zap.Logger) *source.FileSource {
	fileSource := source.NewFileSource(configPath, cmd.String("topology"), resyncInterval, log)
	if cmd.String("identity-derive") == engine.IdentityDeriveNode {
		fileSource.WithNodeIdentity(os.Getenv("NODE_NAME"))
	}
	return fileSource
}

// validateIdentityDerive rejects a mode the agent does not know, and the one
// mode that cannot work without the node's name.
func validateIdentityDerive(_ context.Context, _ *cli.Command, mode string) error {
	switch mode {
	case "":
		return nil
	case engine.IdentityDeriveNode:
		if os.Getenv("NODE_NAME") == "" {
			return errors.New("--identity-derive=node needs NODE_NAME, which the chart sets from spec.nodeName")
		}
		return nil
	default:
		return fmt.Errorf("--identity-derive %q: want '' or %q", mode, engine.IdentityDeriveNode)
	}
}

// podEvents records Events on the agent's own pod, which surface what it
// degrades without failing, such as an ignored NIC declaration. Without API
// access it returns no recorder, and the agent only logs.
func podEvents(log *zap.Logger) (agent.Events, func()) {
	rec, err := podevents.FromEnv(os.Getenv("NODE_NAME"))
	if err != nil {
		log.Info("not recording Kubernetes Events", zap.Error(err))
		return nil, func() {}
	}
	return rec, rec.Shutdown
}

// nodeName is the node's name, as the chart passes it, or else the host's.
func nodeName() string {
	if n := os.Getenv("NODE_NAME"); n != "" {
		return n
	}
	n, err := os.Hostname()
	if err != nil {
		// lldpd then announces its own host name.
		zap.L().Warn("no node name for LLDP", zap.Error(err))
	}
	return n
}

// createPluginLock creates the NRI plugin's lifetime lock beside the staging
// lock and returns its path, or "" when the node runs no plugin. The plugin
// mounts the gate directory read-only and holds this lock for as long as it
// runs; until the file exists the plugin injects no hooks. A lock that cannot be
// created fails open: the plugin, unable to hold it, injects no procfs hook,
// so the agent may remove the hook whenever it likes.
func createPluginLock(stagingLock string, log *zap.Logger) string {
	if stagingLock == "" {
		return ""
	}
	path := staginggate.PluginLockPath(stagingLock)
	if err := staginggate.CreatePluginLock(path); err != nil {
		log.Warn("creating the NRI plugin lock failed; the plugin will inject no procfs hook", zap.Error(err))
	}
	return path
}
