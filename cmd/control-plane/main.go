// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// control-plane serves probes and reconciles declarative sGPU inventory.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/urfave/cli/v3"
	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"

	"github.com/NVIDIA/k8s-test-infra/internal/controlplane"
	"github.com/NVIDIA/k8s-test-infra/internal/controlplane/controller"
	"github.com/NVIDIA/k8s-test-infra/internal/features"
	"github.com/NVIDIA/k8s-test-infra/internal/logging"
	"github.com/NVIDIA/k8s-test-infra/internal/version"
)

func main() {
	if err := newCLI().Run(context.Background(), os.Args); err != nil {
		fmt.Fprintf(os.Stderr, "control-plane: %v\n", err)
		os.Exit(1)
	}
}

func newCLI() *cli.Command {
	defaults := controlplane.DefaultConfig()
	return &cli.Command{
		Name:  "control-plane",
		Usage: "Mokka Control Plane",
		Flags: []cli.Flag{
			features.CLIFlag(),
			&cli.StringFlag{
				Name:    "listen-addr",
				Value:   defaults.Server.ListenAddr,
				Sources: cli.EnvVars("MOKKA_CP_LISTEN_ADDR"),
				Usage:   "address for the HTTP server, e.g. :8080",
			},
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
			&cli.DurationFlag{
				Name:    "shutdown-timeout",
				Value:   defaults.Server.ShutdownTimeout,
				Sources: cli.EnvVars("MOKKA_CP_SHUTDOWN_TIMEOUT"),
				Usage:   "maximum time to wait for in-flight requests to drain on SIGINT/SIGTERM",
			},
			&cli.IntFlag{
				Name:    "rack-api-max-concurrent-batches",
				Value:   defaults.Server.RackAPI.MaxConcurrentBatches,
				Sources: cli.EnvVars("MOKKA_CP_RACK_API_MAX_CONCURRENT_BATCHES"),
				Usage:   "rack state batches one replica serves at once; beyond it, requests get 429",
			},
			&cli.IntFlag{
				Name:    "rack-api-max-racks-per-batch",
				Value:   defaults.Server.RackAPI.MaxRacksPerBatch,
				Sources: cli.EnvVars("MOKKA_CP_RACK_API_MAX_RACKS_PER_BATCH"),
				Usage:   "racks one rack state request may name; a request with more gets 400",
			},
			&cli.StringFlag{
				Name: "kubeconfig", Value: defaults.Kubernetes.Kubeconfig,
				Sources: cli.EnvVars("MOKKA_CP_KUBECONFIG"),
				Usage:   "path to a kubeconfig; empty uses in-cluster configuration",
			},
			&cli.StringFlag{
				Name: "leader-election-namespace", Value: defaults.LeaderElection.Namespace,
				Sources: cli.EnvVars("MOKKA_CP_LEADER_ELECTION_NAMESPACE"),
				Usage:   "namespace containing the leader-election Lease",
			},
			&cli.StringFlag{
				Name: "leader-election-name", Value: defaults.LeaderElection.Name,
				Sources: cli.EnvVars("MOKKA_CP_LEADER_ELECTION_NAME"),
				Usage:   "name of the leader-election Lease",
			},
			&cli.DurationFlag{
				Name: "leader-election-lease-duration", Value: defaults.LeaderElection.LeaseDuration,
			},
			&cli.DurationFlag{
				Name: "leader-election-renew-deadline", Value: defaults.LeaderElection.RenewDeadline,
			},
			&cli.DurationFlag{
				Name: "leader-election-retry-period", Value: defaults.LeaderElection.RetryPeriod,
			},
			&cli.BoolFlag{Name: "kwok-wait-for-cleanup", Usage: "hold KWOK rack slots until the data plane finishes release"},
			&cli.StringFlag{Name: "kwok-shard-name", Value: defaults.Controller.KWOKShardName, Usage: "data-plane replica assigned to KWOK racks"},
			&cli.IntFlag{
				Name: "workers", Value: defaults.Controller.Workers, Usage: "workers per controller queue",
			},
			&cli.DurationFlag{
				Name: "status-debounce", Value: defaults.Controller.StatusDebounce,
				Usage: "quiet period before an aggregate status update",
			},
			&cli.DurationFlag{
				Name: "status-progress-interval", Value: defaults.Controller.StatusProgressInterval,
				Usage: "maximum aggregate status staleness during continuous changes",
			},
			&cli.DurationFlag{
				Name: "live-node-get-timeout", Value: defaults.Controller.LiveNodeGetTimeout,
				Sources: cli.EnvVars("MOKKA_CP_LIVE_NODE_GET_TIMEOUT"),
				Usage:   "timeout for an exact Node GET after it leaves the filtered cache",
			},
			&cli.FloatFlag{Name: "kube-api-qps", Value: defaults.Kubernetes.QPS},
			&cli.IntFlag{Name: "kube-api-burst", Value: defaults.Kubernetes.Burst},
		},
		Action: run,
	}
}

func configFrom(cmd *cli.Command) controlplane.Config {
	return controlplane.Config{
		Server: controlplane.ServerConfig{
			ListenAddr:      cmd.String("listen-addr"),
			ShutdownTimeout: cmd.Duration("shutdown-timeout"),
			RackAPI: controlplane.RackAPIConfig{
				MaxConcurrentBatches: cmd.Int("rack-api-max-concurrent-batches"),
				MaxRacksPerBatch:     cmd.Int("rack-api-max-racks-per-batch"),
			},
		},
		Kubernetes: controlplane.KubernetesConfig{
			Kubeconfig: cmd.String("kubeconfig"),
			QPS:        cmd.Float("kube-api-qps"),
			Burst:      cmd.Int("kube-api-burst"),
		},
		LeaderElection: controlplane.LeaderElectionConfig{
			Namespace:     cmd.String("leader-election-namespace"),
			Name:          cmd.String("leader-election-name"),
			LeaseDuration: cmd.Duration("leader-election-lease-duration"),
			RenewDeadline: cmd.Duration("leader-election-renew-deadline"),
			RetryPeriod:   cmd.Duration("leader-election-retry-period"),
		},
		Controller: controller.Options{
			Workers:                cmd.Int("workers"),
			KWOKWaitForCleanup:     cmd.Bool("kwok-wait-for-cleanup"),
			KWOKShardName:          cmd.String("kwok-shard-name"),
			StatusDebounce:         cmd.Duration("status-debounce"),
			StatusProgressInterval: cmd.Duration("status-progress-interval"),
			LiveNodeGetTimeout:     cmd.Duration("live-node-get-timeout"),
		},
	}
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
	zap.L().Info("Starting Mokka control plane", zap.String("version", version.Version),
		zap.String("commit", version.GitCommit))

	if err := features.ConfigureFromCLI(cmd, logger); err != nil {
		return err
	}

	cfg := configFrom(cmd)
	manager, err := controlplane.NewManager(cfg)
	if err != nil {
		return err
	}

	signalCtx, cancel := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	// Group ctx fires on SIGTERM upstream OR when either process returns.
	g, gctx := errgroup.WithContext(signalCtx)
	server := controlplane.NewServer(cfg.Server, controlplane.NewRouter(cfg.Server, manager))

	g.Go(func() error { return server.Run(gctx) })
	g.Go(func() error { return manager.Run(gctx) })

	return g.Wait()
}
