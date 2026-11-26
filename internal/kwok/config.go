// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package kwok

import (
	"errors"
	"fmt"
	"math"
	"net"
	"net/url"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"
)

type config struct {
	kubeQPS   float64
	kubeBurst int
	features
	shard        string
	listen       string
	controlPlane string
	batch        batchOptions
}

func defaultConfig() config {
	return config{
		features:     features{gpuPublishing: "DevicePlugin", gpuDriver: "gpu.nvidia.com"},
		listen:       ":8080",
		controlPlane: "http://nvml-mock-control-plane:8080",
		batch:        batchOptions{size: 100, window: time.Second, workers: 2},
		kubeQPS:      50,
		kubeBurst:    100,
	}
}

func (c config) validate() error {
	if len(validation.IsDNS1123Label(c.shard)) != 0 {
		return errors.New("expected a DNS label for --shard-name")
	}
	if c.gpuPublishing != "DevicePlugin" && c.gpuPublishing != "DRA" {
		return errors.New("expected DevicePlugin or DRA for --gpu-publishing")
	}
	if len(validation.IsDNS1123Subdomain(c.gpuDriver)) != 0 || len(c.gpuDriver) > 63 {
		return errors.New("expected a DNS subdomain of at most 63 characters for --gpu-driver")
	}
	if !(c.kubeQPS > 0 && c.kubeQPS <= math.MaxFloat32) || float32(c.kubeQPS) == 0 || c.kubeBurst < 1 {
		return errors.New("invalid Kubernetes API limits: QPS and burst must be positive and representable")
	}
	if _, _, err := net.SplitHostPort(c.listen); err != nil {
		return fmt.Errorf("invalid listen address: %w", err)
	}
	return c.validateRackClient()
}

func (c config) validateRackClient() error {
	u, err := url.Parse(c.controlPlane)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return errors.New("expected an http(s) --control-plane-url")
	}
	if c.batch.size < 1 || c.batch.size > 100 {
		return fmt.Errorf("--batch-size must be between 1 and 100, got %d", c.batch.size)
	}
	if c.batch.window <= 0 {
		return fmt.Errorf("--batch-window must be greater than zero, got %s", c.batch.window)
	}
	if c.batch.workers < 1 {
		return fmt.Errorf("--max-in-flight must be at least 1, got %d", c.batch.workers)
	}
	return nil
}
