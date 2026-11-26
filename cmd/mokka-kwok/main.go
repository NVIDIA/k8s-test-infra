// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

// Command mokka-kwok runs Mokka's KWOK components.
package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/signal"
	"syscall"

	"github.com/urfave/cli/v3"
	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"

	"github.com/NVIDIA/k8s-test-infra/internal/features"
	"github.com/NVIDIA/k8s-test-infra/internal/health"
	"github.com/NVIDIA/k8s-test-infra/internal/kwok/dataplane"
	"github.com/NVIDIA/k8s-test-infra/internal/logging"
	"github.com/NVIDIA/k8s-test-infra/internal/version"
)

func main() {
	if err := newCLI().Run(context.Background(), os.Args); err != nil {
		fmt.Fprintf(os.Stderr, "mokka-kwok: %v\n", err)
		os.Exit(1)
	}
}

func newCLI() *cli.Command {
	return &cli.Command{
		Name:  "mokka-kwok",
		Usage: "Manage KWOK Nodes for Mokka",
		Action: func(context.Context, *cli.Command) error {
			return errors.New("usage: mokka-kwok data-plane --shard-name NAME")
		},
		Commands: []*cli.Command{dataPlaneCommand()},
	}
}

func dataPlaneCommand() *cli.Command {
	defaults := dataplane.DefaultConfig()

	return &cli.Command{
		Name:  "data-plane",
		Usage: "Watch the racks and bound Pods assigned to this replica",
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "gpu-publishing", Value: defaults.GPUPublishing, Usage: "GPU publishing mode: DevicePlugin or DRA"},
			&cli.StringFlag{Name: "gpu-driver", Value: defaults.GPUDriver, Usage: "GPU DRA driver and DeviceClass name"},
			&cli.StringFlag{Name: "driver-namespace", Value: defaults.DriverNamespace, Usage: "namespace of NVIDIA ComputeDomain daemon Pods and cliques"},
			&cli.BoolFlag{Name: "compute-domains", Usage: "enable ComputeDomain API support"},
			&cli.BoolFlag{Name: "node-resource-topology", Usage: "enable NodeResourceTopology API support"},
			&cli.StringFlag{Name: "shard-name", Usage: "replica name on assigned racks"},
			&cli.StringFlag{Name: "listen-addr", Value: ":8080", Usage: "health and readiness listener"},
			&cli.StringFlag{Name: "kubeconfig", Usage: "path to a kubeconfig; empty uses in-cluster configuration"},
			&cli.StringFlag{Name: "control-plane-url", Value: defaults.ControlPlaneURL, Usage: "base URL of the Mokka control-plane Service"},
			&cli.IntFlag{Name: "batch-size", Value: defaults.Batch.Size, Usage: "maximum racks per request (must fit the control-plane limit)"},
			&cli.DurationFlag{Name: "batch-window", Value: defaults.Batch.Window, Usage: "maximum time to collect a batch"},
			&cli.IntFlag{Name: "max-in-flight", Value: defaults.Batch.MaxInFlight, Usage: "maximum concurrent rack requests"},
			&cli.FloatFlag{Name: "kube-api-qps", Value: defaults.Kubernetes.QPS, Usage: "sustained requests per second per Kubernetes client"},
			&cli.IntFlag{Name: "kube-api-burst", Value: defaults.Kubernetes.Burst, Usage: "maximum request burst per Kubernetes client"},
			&cli.StringFlag{Name: "log-level", Value: string(logging.LevelInfo), Sources: cli.EnvVars("MOKKA_LOG_LEVEL"), Usage: "log level: debug, info, warn, or error"},
			&cli.StringFlag{Name: "log-format", Value: string(logging.FormatJSON), Sources: cli.EnvVars("MOKKA_LOG_FORMAT"), Usage: "log format: json or plain"},
			features.CLIFlag(),
		},
		Action: runDataPlane,
	}
}

func configFrom(cmd *cli.Command) dataplane.Config {
	return dataplane.Config{
		DriverNamespace: cmd.String("driver-namespace"),
		Features:        dataplane.Features{GPUPublishing: cmd.String("gpu-publishing"), GPUDriver: cmd.String("gpu-driver"), ComputeDomains: cmd.Bool("compute-domains"), NodeResourceTopology: cmd.Bool("node-resource-topology")},
		Shard:           cmd.String("shard-name"),
		ControlPlaneURL: cmd.String("control-plane-url"),
		Batch: dataplane.BatchConfig{
			Size:        cmd.Int("batch-size"),
			Window:      cmd.Duration("batch-window"),
			MaxInFlight: cmd.Int("max-in-flight"),
		},
		Kubernetes: dataplane.KubernetesConfig{
			Kubeconfig: cmd.String("kubeconfig"),
			QPS:        cmd.Float("kube-api-qps"),
			Burst:      cmd.Int("kube-api-burst"),
		},
	}
}

func runDataPlane(ctx context.Context, cmd *cli.Command) error {
	if cmd.Args().Len() != 0 {
		return errors.New("data-plane takes no positional arguments")
	}

	listen := cmd.String("listen-addr")
	if _, _, err := net.SplitHostPort(listen); err != nil {
		return fmt.Errorf("invalid listen address: %w", err)
	}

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

	cfg := configFrom(cmd)
	zap.L().Info("Starting KWOK data plane",
		zap.String("version", version.Version),
		zap.String("shard", cfg.Shard),
	)

	if err := features.ConfigureFromCLI(cmd, logger); err != nil {
		return err
	}

	replica, err := dataplane.New(cfg) //nolint:contextcheck // Run uses the generated context-aware list and watch callbacks.
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	probes := health.NewServer(listen, health.DefaultShutdownTimeout)
	probes.SetReadiness(replica.Readiness)

	group, ctx := errgroup.WithContext(ctx)
	group.Go(func() error { return probes.Run(ctx) })
	group.Go(func() error { return replica.Run(ctx) })

	return group.Wait()
}
