// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

// Command mokka-kwok runs the rack-scoped KWOK data plane.
package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"os/signal"
	"syscall"

	"github.com/urfave/cli/v3"
	"go.uber.org/zap"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/NVIDIA/k8s-test-infra/internal/logging"
	mokkaclient "github.com/NVIDIA/k8s-test-infra/pkg/generated/clientset/versioned"
)

const fieldManager = "mokka-kwok-data-plane"

type config struct {
	kubeQPS   float64
	kubeBurst int
	shard     string
	listen    string
}

func (c config) validate() error {
	if len(validation.IsDNS1123Label(c.shard)) != 0 {
		return errors.New("expected a DNS label for --shard-name")
	}
	if !(c.kubeQPS > 0 && c.kubeQPS <= math.MaxFloat32) || float32(c.kubeQPS) == 0 || c.kubeBurst < 1 {
		return errors.New("Kubernetes API QPS and burst must be positive and representable")
	}
	if _, _, err := net.SplitHostPort(c.listen); err != nil {
		return fmt.Errorf("invalid listen address: %w", err)
	}
	return nil
}

func newCLI() *cli.Command {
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
				&cli.StringFlag{Name: "shard-name", Usage: "replica name on assigned racks"},
				&cli.StringFlag{Name: "listen-addr", Value: ":8080", Usage: "health and readiness listener"},
				&cli.FloatFlag{Name: "kube-api-qps", Value: 50, Usage: "sustained requests per second per Kubernetes client"},
				&cli.IntFlag{Name: "kube-api-burst", Value: 100, Usage: "maximum request burst per Kubernetes client"},
			},
			Action: run,
		}},
	}
}

func configFrom(cmd *cli.Command) (config, error) {
	var c config
	c.shard = cmd.String("shard-name")
	c.listen = cmd.String("listen-addr")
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
	m := newModel(mokka, kube, c.shard) //nolint:contextcheck // RunWithContext uses the generated context-aware list and watch callbacks.
	return m.run(ctx, c)
}

func main() {
	logger := logging.NewLogger(logging.Config{Level: logging.LevelInfo, Format: logging.FormatJSON})
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	if err := newCLI().Run(ctx, os.Args); err != nil {
		zap.L().Error("KWOK data plane stopped", zap.Error(err))
		_ = logger.Sync()
		os.Exit(1)
	}
}
