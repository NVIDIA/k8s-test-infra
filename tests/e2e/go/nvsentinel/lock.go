// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Package nvsentinel holds what the NVSentinel e2e checks, apart from the
// cluster: the pinned charts it installs, and how NVSentinel reports a NIC
// check on a node. It has no build tag, so its unit tests run with
// `go test ./...`.
package nvsentinel

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strings"
)

// Lock is tests/e2e/nvsentinel.lock.json: the NVSentinel release the e2e
// installs and the charts it installs beside it, each pinned by version and
// by the digest of its OCI artifact. A bump changes them in this one file.
type Lock struct {
	NVSentinel   Chart `json:"nvsentinel"`
	NodeExporter Chart `json:"nodeExporter"`
	CertManager  Chart `json:"certManager"`
}

// Chart is a Helm chart published to an OCI registry, as its users install
// it.
type Chart struct {
	// Repo is the project's source repository, where its release notes are.
	Repo string `json:"repo"`
	// Chart is the chart's OCI reference without a tag, such as
	// oci://ghcr.io/nvidia/nvsentinel.
	Chart   string `json:"chart"`
	Version string `json:"version"`
	// Digest is the OCI manifest digest Helm prints on a pull of Version.
	Digest string `json:"digest"`
}

var digestRE = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// LoadLock rejects a lock with a chart that isn't an oci:// reference, a
// malformed digest or an empty version, so a half-finished bump fails before
// anything is pulled.
func LoadLock(path string) (Lock, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Lock{}, err
	}
	var l Lock
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&l); err != nil {
		return Lock{}, fmt.Errorf("parse %s: %w", path, err)
	}
	for name, c := range map[string]Chart{"nvsentinel": l.NVSentinel, "nodeExporter": l.NodeExporter, "certManager": l.CertManager} {
		if err := c.validate(); err != nil {
			return Lock{}, fmt.Errorf("%s: %s: %w", path, name, err)
		}
	}
	return l, nil
}

func (c Chart) validate() error {
	switch {
	case c.Version == "":
		return errors.New("version is empty")
	case strings.ContainsAny(c.Version, ":@"):
		return fmt.Errorf("version %q holds a tag or digest separator", c.Version)
	case !digestRE.MatchString(c.Digest):
		return fmt.Errorf("digest %q is not a sha256 digest", c.Digest)
	}
	if !validChartRef(c.Chart) {
		return fmt.Errorf("chart %q is not an oci:// reference without a tag", c.Chart)
	}
	if !validRepo(c.Repo) {
		return fmt.Errorf("repo %q is not an https URL", c.Repo)
	}
	return nil
}

// validChartRef reports whether chart is an oci:// reference with a path
// and no tag or digest, which Ref adds.
func validChartRef(chart string) bool {
	u, err := url.Parse(chart)
	return err == nil && u.Scheme == "oci" && u.Host != "" && strings.Trim(u.Path, "/") != "" &&
		!strings.ContainsAny(u.Path, ":@")
}

// validRepo reports whether repo, the project's source repository, is an
// https URL.
func validRepo(repo string) bool {
	u, err := url.Parse(repo)
	return err == nil && u.Scheme == "https" && u.Host != ""
}

// Ref is the chart reference Helm pulls: the version's tag pinned by its
// digest. Helm refuses the chart when the registry serves another digest for
// the tag.
func (c Chart) Ref() string { return c.Chart + ":" + c.Version + "@" + c.Digest }
