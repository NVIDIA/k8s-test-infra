//go:build e2e

// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Package helm wraps the `helm` CLI. Installs are --wait with an explicit
// timeout (no sleeps).
package helm

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/runner"
)

// Client runs helm against a specific kube context in the default kubeconfig.
type Client struct {
	Context string
}

// New returns a helm client. An empty context uses Helm's current context.
func New(context string) *Client { return &Client{Context: context} }

// Release describes a `helm install`.
type Release struct {
	Name            string
	Chart           string
	Version         string
	Namespace       string
	CreateNamespace bool
	HideOutput      bool
	ReuseValues     bool
	ValuesFiles     []string
	Set             map[string]string
	Wait            bool
	Timeout         time.Duration
	// ResetValues upgrades with the chart's defaults and the values given
	// only, dropping the release's earlier values.
	ResetValues bool
}

var (
	runCommand      = runner.Run
	runQuietCommand = runner.RunQuiet
)

func (c *Client) base() []string {
	if c.Context == "" {
		return nil
	}
	return []string{"--kube-context", c.Context}
}

// RepoAdd adds a helm repo.
func (c *Client) RepoAdd(ctx context.Context, name, url string) error {
	args := append(c.base(), "repo", "add", name, url, "--force-update")
	_, err := runner.Run(ctx, "helm", args...)
	return err
}

// RepoUpdate refreshes repo indexes.
func (c *Client) RepoUpdate(ctx context.Context) error {
	args := append(c.base(), "repo", "update")
	_, err := runner.Run(ctx, "helm", args...)
	return err
}

// Install runs `helm install` for rel.
func (c *Client) Install(ctx context.Context, rel Release) error {
	return c.run(ctx, "install", rel)
}

// UpgradeInstall runs `helm upgrade --install` for rel. Used to re-deploy the
// nvml-mock release with a different profile onto the SAME shared cluster
// (a chart upgrade, not a cluster rebuild).
func (c *Client) UpgradeInstall(ctx context.Context, rel Release) error {
	return c.run(ctx, "upgrade", rel, "--install")
}

//nolint:cyclop // existing complexity; refactor deferred
func (c *Client) run(ctx context.Context, verb string, rel Release, extra ...string) error {
	args := append(c.base(), verb, rel.Name, rel.Chart)
	args = append(args, extra...)
	if rel.Namespace != "" {
		args = append(args, "--namespace", rel.Namespace)
	}
	if rel.CreateNamespace {
		args = append(args, "--create-namespace")
	}
	if rel.Version != "" {
		args = append(args, "--version", rel.Version)
	}
	if rel.ReuseValues {
		args = append(args, "--reuse-values")
	}
	if rel.ResetValues {
		args = append(args, "--reset-values")
	}
	for _, vf := range rel.ValuesFiles {
		args = append(args, "-f", vf)
	}
	// Sort --set keys for deterministic command logging.
	keys := make([]string, 0, len(rel.Set))
	for k := range rel.Set {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		args = append(args, "--set", fmt.Sprintf("%s=%s", k, rel.Set[k]))
	}
	if rel.Wait {
		args = append(args, "--wait")
	}
	if rel.Timeout > 0 {
		args = append(args, "--timeout", rel.Timeout.String())
	}
	run := runCommand
	if rel.HideOutput {
		run = runQuietCommand
	}
	_, err := run(ctx, "helm", args...)
	return err
}

// UserValues returns, as YAML, the values a release was installed or last
// upgraded with, without the chart's defaults.
func (c *Client) UserValues(ctx context.Context, name, namespace string) ([]byte, error) {
	args := append(c.base(), "get", "values", name, "--output", "yaml")
	if namespace != "" {
		args = append(args, "--namespace", namespace)
	}
	res, err := runQuietCommand(ctx, "helm", args...)
	if err != nil {
		return nil, err
	}
	return []byte(res.Stdout), nil
}

// Uninstall removes a release.
func (c *Client) Uninstall(ctx context.Context, name, namespace string) error {
	args := append(c.base(), "uninstall", name)
	if namespace != "" {
		args = append(args, "--namespace", namespace)
	}
	_, err := runner.Run(ctx, "helm", args...)
	return err
}
