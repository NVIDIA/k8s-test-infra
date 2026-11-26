// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package dataplane

import (
	"errors"
	"fmt"
	"math"
	"net/url"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// Config selects the shard a replica serves and how it reaches the API server.
type Config struct {
	DriverNamespace string
	Features
	// Shard is the replica's name. The control plane writes it to the
	// mokka.nvidia.com/kwok-shard label of each rack it assigns to the replica.
	Shard           string
	Kubernetes      KubernetesConfig
	ControlPlaneURL string
	Batch           BatchConfig
}

// BatchConfig bounds the size, wait time, and concurrency of rack-state requests.
type BatchConfig struct {
	Size        int
	Window      time.Duration
	MaxInFlight int
}

// KubernetesConfig controls Kubernetes client construction.
type KubernetesConfig struct {
	// Kubeconfig is a kubeconfig path; empty uses in-cluster configuration.
	Kubeconfig string
	QPS        float64
	Burst      int
}

// DefaultConfig returns the values used when no flag overrides them.
func DefaultConfig() Config {
	return Config{
		DriverNamespace: "nvidia",
		Features:        Features{GPUPublishing: "DevicePlugin", GPUDriver: "gpu.nvidia.com"},
		Kubernetes:      KubernetesConfig{QPS: 50, Burst: 100},
		ControlPlaneURL: "http://nvml-mock-control-plane:8080",
		Batch:           BatchConfig{Size: 100, Window: time.Second, MaxInFlight: 2},
	}
}

func (c Config) validate() error {
	if errs := validation.IsDNS1123Label(c.Shard); len(errs) != 0 {
		return fmt.Errorf("invalid shard name %q: %s", c.Shard, errs[0])
	}

	if c.ComputeDomains && len(validation.IsDNS1123Label(c.DriverNamespace)) != 0 {
		return errors.New("expected a DNS label for --driver-namespace")
	}
	if err := c.Features.validate(); err != nil {
		return err
	}
	qps := c.Kubernetes.QPS
	if !(qps > 0 && qps <= math.MaxFloat32) || float32(qps) == 0 || c.Kubernetes.Burst < 1 {
		return errors.New("invalid Kubernetes API limits: QPS and burst must be positive and representable")
	}

	return c.validateRackClient()
}

func (c Config) validateRackClient() error {
	u, err := url.Parse(c.ControlPlaneURL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return errors.New("expected an http(s) --control-plane-url")
	}
	if c.Batch.Size < 1 {
		return fmt.Errorf("--batch-size must be at least 1, got %d", c.Batch.Size)
	}
	if c.Batch.Window <= 0 {
		return fmt.Errorf("--batch-window must be greater than zero, got %s", c.Batch.Window)
	}
	if c.Batch.MaxInFlight < 1 {
		return fmt.Errorf("--max-in-flight must be at least 1, got %d", c.Batch.MaxInFlight)
	}
	return nil
}

func (k KubernetesConfig) restConfig() (*rest.Config, error) {
	var (
		cfg *rest.Config
		err error
	)
	if k.Kubeconfig != "" {
		cfg, err = clientcmd.BuildConfigFromFlags("", k.Kubeconfig)
	} else {
		cfg, err = rest.InClusterConfig()
	}
	if err != nil {
		return nil, fmt.Errorf("load Kubernetes configuration: %w", err)
	}

	cfg.QPS = float32(k.QPS)
	cfg.Burst = k.Burst
	cfg.UserAgent = FieldManager

	return cfg, nil
}
