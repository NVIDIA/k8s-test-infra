// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Package topograph holds what the Topograph e2e checks, apart from the
// cluster: the pinned Topograph release, the node agent's live ports, and the
// comparison of a published NodeNICTopology with the GB300 pairing. It has no
// build tag, so its unit tests run with `go test ./...`.
package topograph

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
)

// Lock is tests/e2e/topograph.lock.json: the Topograph commit the e2e builds
// and the API names that commit uses. Topograph's PR renamed its API while
// open, so a bump changes the commit and these names in one file.
type Lock struct {
	Repo    string  `json:"repo"`
	PR      int     `json:"pr"`
	Commit  string  `json:"commit"`
	Archive Archive `json:"archive"`
	API     API     `json:"api"`
}

// Archive pins the downloaded source by checksum as well as commit: the
// image is built from the archive, which nothing else verifies.
type Archive struct {
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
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
	commitRE = regexp.MustCompile(`^[0-9a-f]{40}$`)
	sha256RE = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// LoadLock rejects a lock with a short commit, a malformed checksum or an
// empty API name, so a half-finished bump fails before anything downloads.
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
	switch {
	case !commitRE.MatchString(l.Commit):
		return fmt.Errorf("commit %q is not a full commit hash", l.Commit)
	case !sha256RE.MatchString(l.Archive.SHA256):
		return fmt.Errorf("archive sha256 %q is not a sha256", l.Archive.SHA256)
	case !strings.Contains(l.Archive.URL, l.Commit):
		return fmt.Errorf("archive URL %q is not for commit %s", l.Archive.URL, l.Commit)
	}
	a := l.API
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
