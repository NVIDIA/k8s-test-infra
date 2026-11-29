// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package main

import (
	"errors"
	"fmt"
	"math"
	"net"

	"k8s.io/apimachinery/pkg/util/validation"
)

type config struct {
	kubeQPS   float64
	kubeBurst int
	shard     string
	listen    string
}

func defaultConfig() config {
	return config{
		listen:    ":8080",
		kubeQPS:   50,
		kubeBurst: 100,
	}
}

func (c config) validate() error {
	if len(validation.IsDNS1123Label(c.shard)) != 0 {
		return errors.New("expected a DNS label for --shard-name")
	}
	if !(c.kubeQPS > 0 && c.kubeQPS <= math.MaxFloat32) || float32(c.kubeQPS) == 0 || c.kubeBurst < 1 {
		return errors.New("invalid Kubernetes API limits: QPS and burst must be positive and representable")
	}
	if _, _, err := net.SplitHostPort(c.listen); err != nil {
		return fmt.Errorf("invalid listen address: %w", err)
	}
	return nil
}
