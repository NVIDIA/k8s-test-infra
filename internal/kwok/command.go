// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

// Package kwok implements the rack-scoped KWOK data plane.
package kwok

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/urfave/cli/v3"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/rest"

	mokkafeatures "github.com/NVIDIA/k8s-test-infra/internal/features"
	"github.com/NVIDIA/k8s-test-infra/internal/logging"
	mokkaclient "github.com/NVIDIA/k8s-test-infra/pkg/generated/clientset/versioned"
)

const fieldManager = "mokka-kwok-data-plane"

// NewCommand returns the mokka-kwok command and its data-plane subcommand.
func NewCommand() *cli.Command {
	defaults := defaultConfig()
	return &cli.Command{
		Name:  "mokka-kwok",
		Usage: "Manage KWOK Nodes for Mokka",
		Action: func(context.Context, *cli.Command) error {
			return errors.New("usage: mokka-kwok data-plane --shard-name NAME")
		},
		Commands: []*cli.Command{{
			Name:  "data-plane",
			Usage: "Watch the racks and bound Pods assigned to this replica",
			Flags: []cli.Flag{
				&cli.StringFlag{Name: "gpu-publishing", Value: defaults.gpuPublishing, Usage: "GPU publishing mode: DevicePlugin or DRA"},
				&cli.StringFlag{Name: "gpu-driver", Value: defaults.gpuDriver, Usage: "GPU DRA driver and DeviceClass name"},
				&cli.StringFlag{Name: "driver-namespace", Value: defaults.driverNamespace, Usage: "namespace of NVIDIA ComputeDomain daemon Pods and cliques"},
				&cli.BoolFlag{Name: "compute-domains", Usage: "enable ComputeDomain API support"},
				&cli.BoolFlag{Name: "node-resource-topology", Usage: "enable NodeResourceTopology API support"},
				&cli.StringFlag{Name: "shard-name", Usage: "replica name on assigned racks"},
				&cli.StringFlag{Name: "listen-addr", Value: defaults.listen, Usage: "health and readiness listener"},
				&cli.StringFlag{Name: "control-plane-url", Value: defaults.controlPlane, Usage: "base URL of the Mokka control-plane Service"},
				&cli.IntFlag{Name: "batch-size", Value: defaults.batch.size, Usage: "maximum racks per request (1-100)"},
				&cli.DurationFlag{Name: "batch-window", Value: defaults.batch.window, Usage: "maximum time to collect a batch"},
				&cli.IntFlag{Name: "max-in-flight", Value: defaults.batch.workers, Usage: "maximum concurrent rack requests"},
				&cli.FloatFlag{Name: "kube-api-qps", Value: defaults.kubeQPS, Usage: "sustained requests per second per Kubernetes client"},
				&cli.IntFlag{Name: "kube-api-burst", Value: defaults.kubeBurst, Usage: "maximum request burst per Kubernetes client"},
				&cli.StringFlag{Name: "log-level", Value: string(logging.LevelInfo), Sources: cli.EnvVars("MOKKA_LOG_LEVEL"), Usage: "log level: debug, info, warn, or error"},
				&cli.StringFlag{Name: "log-format", Value: string(logging.FormatJSON), Sources: cli.EnvVars("MOKKA_LOG_FORMAT"), Usage: "log format: json or plain"},
				mokkafeatures.CLIFlag(),
			},
			Action: run,
		}},
	}
}

func configFrom(cmd *cli.Command) (config, error) {
	var c config
	c.gpuPublishing = cmd.String("gpu-publishing")
	c.gpuDriver = cmd.String("gpu-driver")
	c.driverNamespace = cmd.String("driver-namespace")
	c.computeDomains = cmd.Bool("compute-domains")
	c.nodeResourceTopology = cmd.Bool("node-resource-topology")
	c.shard = cmd.String("shard-name")
	c.listen = cmd.String("listen-addr")
	c.controlPlane = strings.TrimRight(cmd.String("control-plane-url"), "/")
	c.batch.size = cmd.Int("batch-size")
	c.batch.window = cmd.Duration("batch-window")
	c.batch.workers = cmd.Int("max-in-flight")
	c.kubeQPS = cmd.Float("kube-api-qps")
	c.kubeBurst = cmd.Int("kube-api-burst")
	if cmd.Args().Len() != 0 {
		return c, errors.New("data-plane takes no positional arguments")
	}
	return c, c.validate()
}

func run(ctx context.Context, cmd *cli.Command) error {
	c, err := configFrom(cmd)
	if err != nil {
		return err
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
	if err := mokkafeatures.ConfigureFromCLI(cmd, logger); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, os.Interrupt)
	defer stop()
	return runDataPlane(ctx, c)
}

func runDataPlane(ctx context.Context, c config) error {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return fmt.Errorf("load cluster configuration: %w", err)
	}
	cfg.QPS = float32(c.kubeQPS)
	cfg.Burst = c.kubeBurst
	cfg.UserAgent = fieldManager
	mokka, err := mokkaclient.NewForConfig(cfg)
	if err != nil {
		return err
	}
	kube, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return err
	}
	var domains *domainChannels
	if c.computeDomains {
		domainMeta, err := metadata.NewForConfig(cfg)
		if err != nil {
			return err
		}
		client, err := dynamic.NewForConfig(cfg)
		if err != nil {
			return err
		}
		domains = newDomainChannels(domainMeta, newDaemonReports(client, kube.CoreV1(), c.driverNamespace))
	}
	m := newDataPlane(mokka, kube, c, domains) //nolint:contextcheck // RunWithContext uses the generated context-aware list and watch callbacks.
	return m.run(ctx, c)
}
