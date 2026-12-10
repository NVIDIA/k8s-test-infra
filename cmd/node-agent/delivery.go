// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/urfave/cli/v3"
	"go.uber.org/zap"
	"golang.org/x/sys/unix"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/source"
)

func agentSources(cmd *cli.Command, log *zap.Logger) (agent.StateSource, agent.DeliveredStateSource, error) {
	switch mode := cmd.String("config-source"); mode {
	case "file":
		path := cmd.String("config")
		if path == "" {
			return nil, nil, errors.New("--config is required in file mode")
		}
		return source.NewFileSource(path, cmd.String("topology"), cmd.Duration("resync-interval"), log), nil, nil
	case "control-plane":
		if cmd.Bool("numa-simulation") {
			return nil, nil, errors.New("--numa-simulation is not supported with --config-source=control-plane: kubelet restart recovery must not depend on the agent Pod")
		}
		if err := validateDeliveryRuntime(cmd); err != nil {
			return nil, nil, err
		}
		cp, err := controlPlaneSource(cmd)
		return nil, cp, err
	default:
		return nil, nil, fmt.Errorf("unsupported config source %q", mode)
	}
}

func controlPlaneSource(cmd *cli.Command) (*source.ControlPlaneSource, error) {
	name := os.Getenv("NODE_NAME")
	tokenPath := cmd.String("control-plane-token-file")
	dir := cmd.String("control-plane-checkpoint-dir")
	if name == "" || tokenPath == "" || dir == "" {
		return nil, errors.New("control-plane mode requires NODE_NAME, --control-plane-token-file, and --control-plane-checkpoint-dir")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil // do not send delivery traffic through ambient proxies
	if ca := cmd.String("control-plane-ca"); ca != "" {
		pem, err := os.ReadFile(ca)
		if err != nil {
			return nil, fmt.Errorf("read delivery CA: %w", err)
		}
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM(pem) {
			return nil, errors.New("delivery CA file contains no certificates")
		}
		transport.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	}
	client, err := source.NewDeliveryClient(cmd.String("control-plane-url"), &http.Client{Transport: transport}, deliveryToken(tokenPath))
	if err != nil {
		return nil, err
	}
	config, err := rest.InClusterConfig()
	if err != nil {
		return nil, fmt.Errorf("configure Kubernetes Node lookup: %w", err)
	}
	core, err := coreclient.NewForConfig(config)
	if err != nil {
		return nil, fmt.Errorf("create Kubernetes Node client: %w", err)
	}
	return source.NewControlPlaneSource(name, lookupNodeUID(core.Nodes()), client, dir, cmd.Duration("control-plane-poll-interval"))
}

func lookupNodeUID(nodes coreclient.NodeInterface) func(context.Context, string) (string, error) {
	return func(ctx context.Context, name string) (string, error) {
		node, err := nodes.Get(ctx, name, metav1.GetOptions{})
		switch {
		case apierrors.IsNotFound(err):
			return "", nil
		case err != nil:
			return "", err
		case node.DeletionTimestamp != nil:
			return "", nil
		case node.UID == "":
			return "", errors.New("API response missing the Node UID")
		default:
			return string(node.UID), nil
		}
	}
}

func deliveryToken(path string) func(context.Context) (string, error) {
	return func(ctx context.Context) (_ string, err error) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		// Follow projected Secret symlinks, but do not wait on a nonregular path.
		file, err := os.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK, 0)
		if err != nil {
			return "", err
		}
		defer func() { err = errors.Join(err, file.Close()) }()
		info, err := file.Stat()
		if err != nil {
			return "", err
		}
		if !info.Mode().IsRegular() {
			return "", errors.New("delivery token must be a regular file")
		}
		const limit = 16 << 10
		data, err := io.ReadAll(io.LimitReader(file, limit+1))
		if err != nil {
			return "", err
		}
		if len(data) > limit {
			return "", errors.New("delivery token file exceeds size limit")
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
		return strings.TrimSpace(string(data)), nil
	}
}
