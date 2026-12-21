// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// nri-plugin injects the nvml-mock overlay into containers through containerd's
// Node Resource Interface, so a workload sees mock GPUs without being modified.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"slices"
	"syscall"

	"github.com/urfave/cli/v3"
	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"

	"github.com/NVIDIA/k8s-test-infra/internal/features"
	"github.com/NVIDIA/k8s-test-infra/internal/health"
	"github.com/NVIDIA/k8s-test-infra/internal/logging"
	"github.com/NVIDIA/k8s-test-infra/internal/nri"
	"github.com/NVIDIA/k8s-test-infra/internal/nri/inject"
	"github.com/NVIDIA/k8s-test-infra/internal/seccompnotify"
)

func main() {
	if err := newCLI().Run(context.Background(), os.Args); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "nri-plugin: %v\n", err)
		os.Exit(1)
	}
}

func newCLI() *cli.Command {
	defaults := nri.DefaultConfig()
	return &cli.Command{
		Name:  "nri-plugin",
		Usage: "Mokka NRI plugin — injects the nvml-mock overlay into containers as they are created",
		// Grouped in the order the plugin uses them: how the process behaves,
		// how it attaches to the runtime, then one group per injection step.
		Flags: slices.Concat(
			processFlags(),
			registrationFlags(defaults),
			scopeFlags(defaults),
			overlayFlags(defaults),
			topologyFlags(),
			gpuFlags(defaults),
			infiniBandFlags(defaults),
			imexChannelFlags(defaults),
			hostSysFlags(defaults),
			driverManagerFlags(defaults),
		),
		Action: run,
	}
}

// processFlags shape the binary itself rather than any injection.
func processFlags() []cli.Flag {
	return []cli.Flag{
		features.CLIFlag(),
		&cli.StringFlag{
			Name:    "log-level",
			Value:   string(logging.LevelInfo),
			Sources: cli.EnvVars("MOKKA_LOG_LEVEL"),
			Usage:   "log level: debug | info | warn | error",
		},
		&cli.StringFlag{
			Name:    "log-format",
			Value:   string(logging.FormatJSON),
			Sources: cli.EnvVars("MOKKA_LOG_FORMAT"),
			Usage:   "log format: json | plain",
		},
		&cli.StringFlag{
			Name:    "health-addr",
			Value:   ":8080",
			Sources: cli.EnvVars("MOKKA_NRI_HEALTH_ADDR"),
			Usage:   "address for the /healthz and /readyz probe endpoints; empty disables them",
		},
		&cli.StringFlag{
			Name:    "agent-staged-url",
			Sources: cli.EnvVars("MOKKA_NRI_AGENT_STAGED_URL"),
			Usage:   "node-agent /stagedz URL; when set, only adjust containers while the agent reports its tree staged",
		},
		&cli.StringFlag{
			Name:    "agent-rdma-placeholders-url",
			Sources: cli.EnvVars("MOKKA_NRI_AGENT_RDMA_PLACEHOLDERS_URL"),
			Usage:   "node-agent RDMA placeholder URL, on the pod's loopback; when set, a selected container whose spec lists RDMA device files under its hostPath /dev/infiniband that the simulation lacks, as a privileged one's does, gets placeholders for them and the simulated files",
		},
		&cli.BoolFlag{Name: "numa-memory-simulation", Usage: "translate simulated kubelet memory affinity to kernel-allowed memory nodes"},
		&cli.StringFlag{
			Name:    "staging-lock-path",
			Sources: cli.EnvVars("MOKKA_NRI_STAGING_LOCK_PATH"),
			Usage:   "node-agent staging lock file, shared while deciding each adjustment; must not be inside the injected overlay",
		},
	}
}

// registrationFlags decide how the plugin attaches to the container runtime.
func registrationFlags(defaults nri.Config) []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{
			Name:    "socket-path",
			Value:   defaults.SocketPath,
			Sources: cli.EnvVars("MOKKA_NRI_SOCKET_PATH"),
			Usage:   "NRI socket path",
		},
		&cli.StringFlag{
			Name:    "plugin-name",
			Value:   defaults.PluginName,
			Sources: cli.EnvVars("MOKKA_NRI_PLUGIN_NAME"),
			Usage:   "name this plugin registers with the runtime under",
		},
		&cli.StringFlag{
			Name:    "plugin-index",
			Value:   defaults.PluginIndex,
			Sources: cli.EnvVars("MOKKA_NRI_PLUGIN_INDEX"),
			Usage:   "order against other registered plugins; later indices adjust a container after earlier ones",
		},
	}
}

// scopeFlags decide which containers are left exactly as authored.
func scopeFlags(defaults nri.Config) []cli.Flag {
	return []cli.Flag{
		&cli.StringSliceFlag{
			Name:    "excluded-namespaces",
			Value:   defaults.Inject.ExcludedNamespaces,
			Sources: cli.EnvVars("MOKKA_NRI_EXCLUDED_NAMESPACES"),
			Usage:   "comma-separated namespaces to skip; an empty value excludes nothing",
		},
		&cli.StringFlag{
			Name:    "opt-out-annotation",
			Value:   defaults.Inject.OptOutAnnotation,
			Sources: cli.EnvVars("MOKKA_NRI_OPT_OUT_ANNOTATION"),
			Usage:   "pod annotation key; value false disables injection",
		},
	}
}

// overlayFlags describe the mock driver tree and the loader environment that
// reaches into it.
func overlayFlags(defaults nri.Config) []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{
			Name:    "overlay-host-path",
			Value:   defaults.Inject.HostOverlayPath,
			Sources: cli.EnvVars("MOKKA_NRI_OVERLAY_HOST_PATH"),
			Usage:   "host path for the nvml-mock overlay",
		},
		&cli.StringFlag{
			Name:    "overlay-mount-path",
			Value:   defaults.Inject.ContainerOverlayPath,
			Sources: cli.EnvVars("MOKKA_NRI_OVERLAY_MOUNT_PATH"),
			Usage:   "container path for the nvml-mock overlay",
		},
		&cli.StringSliceFlag{
			Name:    "ld-preload-shims",
			Value:   defaults.Inject.Shims,
			Sources: cli.EnvVars("MOKKA_NRI_LD_PRELOAD_SHIMS"),
			Usage:   "comma-separated LD_PRELOAD shim paths relative to the overlay mount, or absolute paths",
		},
	}
}

// topologyFlags gate the ComputeDomain environment. Their defaults are derived
// from the overlay roots, so they are left empty here rather than duplicating
// that arithmetic.
func topologyFlags() []cli.Flag {
	return []cli.Flag{
		// NODE_NAME rather than a MOKKA_NRI_ name: the chart supplies it through
		// the downward API under its conventional Kubernetes spelling.
		&cli.StringFlag{
			Name:    "node-name",
			Sources: cli.EnvVars("NODE_NAME"),
			Usage:   "Kubernetes node name; enables ComputeDomain topology injection when a topology document is staged in the overlay",
		},
		&cli.StringFlag{
			Name:    "topology-host-path",
			Sources: cli.EnvVars("MOKKA_NRI_TOPOLOGY_HOST_PATH"),
			Usage:   "host path checked for the staged topology document (defaults to <overlay-host-path>/topology/topology.yaml)",
		},
		&cli.StringFlag{
			Name:    "topology-mount-path",
			Sources: cli.EnvVars("MOKKA_NRI_TOPOLOGY_MOUNT_PATH"),
			Usage:   "container path injected as MOCK_TOPOLOGY_CONFIG (defaults to <overlay-mount-path>/topology/topology.yaml)",
		},
	}
}

// gpuFlags control the annotation-gated GPU opt-in and how it is delivered.
func gpuFlags(defaults nri.Config) []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{
			Name:    "device-annotation",
			Value:   defaults.Inject.DeviceAnnotation,
			Sources: cli.EnvVars("MOKKA_NRI_DEVICE_ANNOTATION"),
			Usage:   "pod annotation key; value true adds /dev/nvidia* device nodes",
		},
		&cli.StringFlag{
			Name:    "device-host-path",
			Value:   defaults.Inject.DeviceHostPath,
			Sources: cli.EnvVars("MOKKA_NRI_DEVICE_HOST_PATH"),
			Usage:   "host path containing mock /dev/nvidia* nodes",
		},
		&cli.StringFlag{
			Name:    "device-injection-mode",
			Value:   string(defaults.Inject.DeviceInjectionMode),
			Sources: cli.EnvVars("MOKKA_NRI_DEVICE_INJECTION_MODE"),
			Usage:   "how the device opt-in delivers GPUs: raw (device nodes) or cdi (CDI device reference)",
		},
		&cli.StringFlag{
			Name:    "cdi-device-name",
			Value:   defaults.Inject.CDIDeviceName,
			Sources: cli.EnvVars("MOKKA_NRI_CDI_DEVICE_NAME"),
			Usage:   "fully-qualified CDI device injected in cdi mode",
		},
		&cli.StringFlag{
			Name:    "cdi-spec-host-path",
			Value:   defaults.Inject.CDISpecHostPath,
			Sources: cli.EnvVars("MOKKA_NRI_CDI_SPEC_HOST_PATH"),
			Usage:   "staged CDI spec checked before a CDI reference is emitted; a missing spec falls back to raw injection",
		},
	}
}

// infiniBandFlags control the InfiniBand opt-in, which is separate from the GPU
// one because real clusters allocate RDMA independently of GPUs.
func infiniBandFlags(defaults nri.Config) []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{
			Name:    "infiniband-annotation",
			Value:   defaults.Inject.InfiniBandAnnotation,
			Sources: cli.EnvVars("MOKKA_NRI_INFINIBAND_ANNOTATION"),
			Usage:   "pod annotation key; value true enables the mock InfiniBand tools and shims",
		},
	}
}

// imexChannelFlags control the fabric opt-in, which is separate from the GPU
// one because a ComputeDomain workload may want channels without mock GPUs.
func imexChannelFlags(defaults nri.Config) []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{
			Name:    "imex-channel-annotation",
			Value:   defaults.Inject.ImexChannelAnnotation,
			Sources: cli.EnvVars("MOKKA_NRI_IMEX_CHANNEL_ANNOTATION"),
			Usage:   "pod annotation key; value true adds /dev/nvidia-caps-imex-channels/* nodes",
		},
		&cli.StringFlag{
			Name:    "imex-channel-host-path",
			Sources: cli.EnvVars("MOKKA_NRI_IMEX_CHANNEL_HOST_PATH"),
			Usage:   "host path containing the mock IMEX channel nodes the node agent stages on multi-node NVLink profiles (defaults to <overlay-host-path>/driver/dev/nvidia-caps-imex-channels)",
		},
	}
}

// hostSysFlags decide which node daemons that mount the node's /sys get the
// simulated node there (MEP-0014). The NodeNetworkSurfaces gate turns it off.
func hostSysFlags(defaults nri.Config) []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{
			Name:    "host-sys-label",
			Value:   defaults.Inject.HostSysLabel,
			Sources: cli.EnvVars("MOKKA_NRI_HOST_SYS_LABEL"),
			Usage:   "pod label key; value true selects a container that mounts the node's /sys for the simulated node",
		},
		&cli.StringFlag{
			Name:    "node-sysfs-path",
			Sources: cli.EnvVars("MOKKA_NRI_NODE_SYSFS_PATH"),
			Usage:   "the node's /sys, mounted into this container through a hostPath, where the plugin checks that a simulated port's interface exists before serving it; empty serves no port",
		},
		&cli.StringFlag{
			Name:    "stale-ports-path",
			Sources: cli.EnvVars("MOKKA_NRI_STALE_PORTS_PATH"),
			Usage:   "file where the plugin lists, for the node agent's Warning Event, the running containers that need a restart to see their re-created ports; empty lists none",
		},
		&cli.StringFlag{
			Name:    "pci-discovery-pod-selectors",
			Sources: cli.EnvVars("MOKKA_NRI_PCI_DISCOVERY_POD_SELECTORS"),
			Usage:   "JSON list of Kubernetes label selectors for PCI discovery in the container's own /sys",
		},
		&cli.StringFlag{
			Name:    "host-sys-pod-selectors",
			Sources: cli.EnvVars("MOKKA_NRI_HOST_SYS_POD_SELECTORS"),
			Usage:   "JSON list of Kubernetes label selectors; a pod matching any of them is selected as if it carried the host-sys label",
		},
	}
}

// driverManagerFlags serve the GPU Operator's driver manager simulated modules.
func driverManagerFlags(defaults nri.Config) []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{
			Name:    "driver-modules-host-path",
			Sources: cli.EnvVars("MOKKA_NRI_DRIVER_MODULES_HOST_PATH"),
			Usage:   "host directory laid out as /sys/module that the GPU Operator's k8s-driver-manager sees as the loaded modules and unloads from; empty leaves it unmodified",
		},
		&cli.StringFlag{
			Name:    "module-unload-listener-path",
			Value:   defaults.Inject.ModuleUnloadListenerPath,
			Sources: cli.EnvVars("MOKKA_NRI_MODULE_UNLOAD_LISTENER_PATH"),
			Usage:   "host socket runc hands the driver manager's delete_module calls to; must be the same path in this container",
		},
	}
}

// configFrom reads the parsed flags. Paths left empty here are derived from the
// overlay roots by inject.Config's own defaulting, so the CLI does not have to
// repeat that arithmetic.
func configFrom(cmd *cli.Command) (nri.Config, error) {
	if (cmd.String("agent-staged-url") == "") != (cmd.String("staging-lock-path") == "") {
		return nri.Config{}, errors.New("--agent-staged-url and --staging-lock-path must be set together")
	}
	mode, err := inject.ParseDeviceInjectionMode(cmd.String("device-injection-mode"))
	if err != nil {
		return nri.Config{}, err
	}

	// Fail open: a selector that does not parse is ignored and reported,
	// rather than stopping GPU injection on the node.
	selectors, invalidSelectors := inject.ParseHostSysPodSelectors(cmd.String("host-sys-pod-selectors"))

	pciSelectors, invalidPCI := inject.ParseHostSysPodSelectors(cmd.String("pci-discovery-pod-selectors"))
	if invalidPCI != nil {
		invalidSelectors = errors.Join(invalidSelectors, fmt.Errorf("PCI discovery: %w", invalidPCI))
	}

	memoryNodes := ""
	if cmd.Bool("numa-memory-simulation") {
		memoryNodes, err = nri.KernelMemoryNodes()
		if err != nil {
			return nri.Config{}, err
		}
	}
	return nri.Config{
		MemoryNodes:                memoryNodes,
		SocketPath:                 cmd.String("socket-path"),
		PluginName:                 cmd.String("plugin-name"),
		PluginIndex:                cmd.String("plugin-index"),
		AgentStagedURL:             cmd.String("agent-staged-url"),
		StagingLockPath:            cmd.String("staging-lock-path"),
		AgentRDMAPlaceholdersURL:   cmd.String("agent-rdma-placeholders-url"),
		StalePortsPath:             cmd.String("stale-ports-path"),
		InvalidHostSysPodSelectors: invalidSelectors,
		Inject: inject.Config{
			HostOverlayPath:          cmd.String("overlay-host-path"),
			ContainerOverlayPath:     cmd.String("overlay-mount-path"),
			NodeName:                 cmd.String("node-name"),
			TopologyHostPath:         cmd.String("topology-host-path"),
			TopologyContainerPath:    cmd.String("topology-mount-path"),
			DeviceHostPath:           cmd.String("device-host-path"),
			DeviceInjectionMode:      mode,
			CDIDeviceName:            cmd.String("cdi-device-name"),
			CDISpecHostPath:          cmd.String("cdi-spec-host-path"),
			OptOutAnnotation:         cmd.String("opt-out-annotation"),
			DeviceAnnotation:         cmd.String("device-annotation"),
			ImexChannelAnnotation:    cmd.String("imex-channel-annotation"),
			ImexChannelHostPath:      cmd.String("imex-channel-host-path"),
			InfiniBandAnnotation:     cmd.String("infiniband-annotation"),
			ExcludedNamespaces:       cmd.StringSlice("excluded-namespaces"),
			Shims:                    cmd.StringSlice("ld-preload-shims"),
			NodeNetworkSurfaces:      features.Enabled(features.NodeNetworkSurfaces),
			HostSysLabel:             cmd.String("host-sys-label"),
			NodeSysfsPath:            cmd.String("node-sysfs-path"),
			HostSysPodSelectors:      selectors,
			PCIDiscoveryPodSelectors: pciSelectors,
			DriverModulesHostPath:    cmd.String("driver-modules-host-path"),
			ModuleUnloadListenerPath: cmd.String("module-unload-listener-path"),
		},
	}, nil
}

func run(ctx context.Context, cmd *cli.Command) error {
	level, err := logging.ParseLevel(cmd.String("log-level"))
	if err != nil {
		return err
	}

	format, err := logging.ParseFormat(cmd.String("log-format"))
	if err != nil {
		return err
	}

	logger := logging.NewLogger(logging.Config{Level: level, Format: format})
	defer func() { _ = logger.Sync() }()

	if err := features.ConfigureFromCLI(cmd, logger); err != nil {
		return err
	}

	cfg, err := configFrom(cmd)

	if err != nil {
		return err
	}
	if err := cfg.InvalidHostSysPodSelectors; err != nil {
		logger.Warn("ignoring invalid host /sys pod selectors", zap.Error(err))
	}

	logger.Info("starting nri plugin",
		zap.String("overlay_host_path", cfg.Inject.HostOverlayPath),
		zap.String("overlay_mount_path", cfg.Inject.ContainerOverlayPath),
		zap.String("device_injection_mode", string(cfg.Inject.DeviceInjectionMode)),
		zap.String("cdi_spec_host_path", cfg.Inject.CDISpecHostPath),
		zap.Strings("excluded_namespaces", cfg.Inject.ExcludedNamespaces),
		zap.Bool("node_network_surfaces", cfg.Inject.NodeNetworkSurfaces),
		zap.String("host_sys_label", cfg.Inject.HostSysLabel),
		zap.String("node_sysfs_path", cfg.Inject.NodeSysfsPath),
		zap.Stringers("pci_discovery_pod_selectors", cfg.Inject.PCIDiscoveryPodSelectors),
		zap.Stringers("host_sys_pod_selectors", cfg.Inject.HostSysPodSelectors),
	)
	if cfg.Inject.NodeNetworkSurfaces && cfg.Inject.NodeSysfsPath == "" {
		// The chart leaves it unset on GPU-only nodes, which have no ports.
		logger.Info("--node-sysfs-path is empty, so selected containers get no simulated port; the chart sets it on nodes whose profile declares NIC slots")
	}

	signalCtx, cancel := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	plugin := nri.NewPlugin(cfg)

	// The probes serve alongside the plugin rather than after it, so the
	// un-registered startup window reads as a 503 rather than a refused
	// connection, and a plugin that never manages to register is visibly
	// NotReady instead of silently idle.
	probes := health.NewServer(cmd.String("health-addr"), health.DefaultShutdownTimeout)
	probes.SetLiveness(plugin.Liveness)
	probes.SetReadiness(plugin.Readiness)

	group, groupCtx := errgroup.WithContext(signalCtx)
	group.Go(func() error { return probes.Run(groupCtx) })
	group.Go(func() error { return plugin.Run(groupCtx) })
	// A failed listener takes the plugin down rather than going unnoticed.
	if root := cfg.Inject.DriverModulesHostPath; root != "" {
		unloads := seccompnotify.NewServer(cfg.Inject.ModuleUnloadListenerPath, nri.UnloadModule(root))
		group.Go(func() error { return unloads.Run(groupCtx) })
	}
	return group.Wait()
}
