// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Package topograph holds what the Topograph e2e checks, apart from the
// cluster: the pinned Topograph release, the node agent's live ports, and the
// comparison of a published NodeNICTopology with the GB300 pairing. It has no
// build tag, so its unit tests run with `go test ./...`.
package topograph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/download"
)

// Lock is tests/e2e/topograph.lock.json: the Topograph release the e2e
// installs, its image and chart pinned by digest, and the API names that
// release uses. A bump changes them in this one file.
type Lock struct {
	Repo string `json:"repo"`
	// Tag is the release in Repo; the image is pinned at it.
	Tag   string `json:"tag"`
	Image Image  `json:"image"`
	Chart Chart  `json:"chart"`
	API   API    `json:"api"`
}

// Image is the release's image. The chart's default repository and tag would
// pull the same image, but a tag can move; the digest can't.
type Image struct {
	Repository string `json:"repository"`
	Digest     string `json:"digest"`
}

// Chart is the release's Helm chart in its repository, checked by the
// checksum of its archive, which the repository index also lists.
type Chart struct {
	Repo    string `json:"repo"`
	Name    string `json:"name"`
	Version string `json:"version"`
	SHA256  string `json:"sha256"`
}

// API names what the pinned Topograph publishes and how its chart turns it on.
type API struct {
	Group    string `json:"group"`
	Version  string `json:"version"`
	Kind     string `json:"kind"`
	Resource string `json:"resource"`
	// ValuesKey is the dotted chart values path of the addon, such as
	// addons.nicTopology.
	ValuesKey string `json:"valuesKey"`
	// PluginLabel is the key=value label on every object the addon publishes.
	PluginLabel string `json:"pluginLabel"`
	// LLDPDRelease is the lldpd release the broker's lldpcli and Mokka's
	// node lldpd must share: other releases answer with no neighbors.
	LLDPDRelease string `json:"lldpdRelease"`
}

var (
	sha256RE = regexp.MustCompile(`^[0-9a-f]{64}$`)
	digestRE = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

// LoadLock rejects a lock with a malformed digest or checksum, a chart
// repository that isn't https, or an empty name, so a half-finished bump fails before anything
// downloads.
func LoadLock(path string) (Lock, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Lock{}, err
	}
	var l Lock
	if err := json.Unmarshal(data, &l); err != nil {
		return Lock{}, fmt.Errorf("parse %s: %w", path, err)
	}
	if err := l.validate(); err != nil {
		return Lock{}, fmt.Errorf("%s: %w", path, err)
	}
	return l, nil
}

func (l Lock) validate() error {
	if err := l.validateRelease(); err != nil {
		return err
	}
	return l.API.validate()
}

func (l Lock) validateRelease() error {
	switch {
	case l.Tag == "":
		return errors.New("tag is empty")
	case l.Image.Repository == "":
		return errors.New("image.repository is empty")
	case !digestRE.MatchString(l.Image.Digest):
		return fmt.Errorf("image.digest %q is not a sha256 digest", l.Image.Digest)
	}
	return l.Chart.validate()
}

func (c Chart) validate() error {
	switch {
	case !sha256RE.MatchString(c.SHA256):
		return fmt.Errorf("chart.sha256 %q is not a sha256", c.SHA256)
	case c.Name == "" || c.Version == "":
		return errors.New("chart.name and chart.version must be set")
	}
	if u, err := url.Parse(c.Repo); err != nil || u.Scheme != "https" || u.Host == "" {
		return fmt.Errorf("chart.repo %q is not an https URL", c.Repo)
	}
	return nil
}

func (a API) validate() error {
	for name, v := range map[string]string{
		"group": a.Group, "version": a.Version, "kind": a.Kind, "resource": a.Resource,
		"valuesKey": a.ValuesKey, "pluginLabel": a.PluginLabel, "lldpdRelease": a.LLDPDRelease,
	} {
		if v == "" {
			return fmt.Errorf("api.%s is empty", name)
		}
	}
	if k, v, ok := strings.Cut(a.PluginLabel, "="); !ok || k == "" || v == "" {
		return fmt.Errorf("api.pluginLabel %q is not key=value", a.PluginLabel)
	}
	return nil
}

// ImageValues are the chart's image values for the pinned image. The chart
// renders repository:tag, so the digest rides in the tag.
func (l Lock) ImageValues() map[string]any {
	return map[string]any{"repository": l.Image.Repository, "tag": l.Tag + "@" + l.Image.Digest}
}

// ChartURL is where the chart repository serves the pinned archive.
func (c Chart) ChartURL() string {
	return strings.TrimSuffix(c.Repo, "/") + "/charts/" + c.Name + "-" + c.Version + ".tgz"
}

// FetchChart downloads the pinned chart archive into dir and returns its
// path once its checksum matches the lock's.
func (c Chart) FetchChart(ctx context.Context, dir string) (string, error) {
	f := download.File{Name: "the Topograph chart", URL: c.ChartURL(), SHA256: c.SHA256}
	body, err := f.Get(ctx, download.Retry{Attempts: 3, Backoff: time.Second})
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, c.Name+"-"+c.Version+".tgz")
	return path, os.WriteFile(path, body, 0o600)
}

// QualifiedResource is the resource as kubectl names it unambiguously, such
// as nodenictopologies.v1alpha1.topograph.run.
func (a API) QualifiedResource() string {
	return a.Resource + "." + a.Version + "." + a.Group
}

// CRDName is the name of the addon's CustomResourceDefinition, which
// uninstalling the chart may leave behind.
func (a API) CRDName() string { return a.Resource + "." + a.Group }

// AddonValues nests the addon's values under ValuesKey, ready to marshal into
// a chart values file.
func (a API) AddonValues(addon map[string]any) map[string]any {
	keys := strings.Split(a.ValuesKey, ".")
	out := addon
	for i := len(keys) - 1; i >= 0; i-- {
		out = map[string]any{keys[i]: out}
	}
	return out
}

// MergeValues merges src into dst key by key, recursing into maps both hold,
// so an addon nested under a key the e2e also sets, such as nodeDataBroker,
// keeps the e2e's values beside its own. src wins where both hold a value
// that isn't a map.
func MergeValues(dst, src map[string]any) {
	for k, v := range src {
		if sv, ok := v.(map[string]any); ok {
			if dv, ok := dst[k].(map[string]any); ok {
				MergeValues(dv, sv)
				continue
			}
		}
		dst[k] = v
	}
}
