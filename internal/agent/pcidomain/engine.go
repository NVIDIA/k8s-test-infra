// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package pcidomain

import (
	"bytes"
	"fmt"
	"slices"

	yaml "go.yaml.in/yaml/v3"
)

// busPaths are the engine config's addresses of functions on the node's PCIe
// bus, which mock NVML reports as PCI info and the PCIe topology. "*" is
// every item of a sequence.
var busPaths = [][]string{
	{"device_defaults", "pci", "bus_id"},
	{"devices", "*", "pci", "bus_id"},
	{"pcie_topology", "root_complexes", "*", "id"},
	{"pcie_topology", "root_complexes", "*", "devices", "*"},
}

// nvlinkPaths are the engine config's NVLink addresses: NVSwitches and the
// remote bus IDs of links. On a rack-scale profile the NVSwitches sit in
// switch trays, off the node's PCIe bus, and render in no /sys.
var nvlinkPaths = [][]string{
	{"nvlink", "switches", "*", "bdf"},
	{"nvlink", "links", "*", "remote_pci_bus_id"},
	{"nvlink", "device_links", "*", "links", "*", "remote_pci_bus_id"},
}

// enginePaths are every PCI address in the engine config.
var enginePaths = slices.Concat(busPaths, nvlinkPaths)

// applyEngine rewrites the PCI addresses in the engine config by m. It edits
// the YAML in place, so every other key, including ones the engine's types
// don't know, keeps its exact value.
func applyEngine(raw []byte, m Map) ([]byte, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("parse engine config: %w", err)
	}
	if len(doc.Content) == 0 {
		return raw, nil
	}
	for _, path := range enginePaths {
		walk(doc.Content[0], path, func(n *yaml.Node) { n.Value = m.Addr(n.Value) })
	}
	var out bytes.Buffer
	enc := yaml.NewEncoder(&out)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return nil, fmt.Errorf("write engine config: %w", err)
	}
	if err := enc.Close(); err != nil {
		return nil, fmt.Errorf("write engine config: %w", err)
	}
	return out.Bytes(), nil
}

// engineAddrs are the PCI addresses at paths in the engine config; with
// enginePaths, the ones applyEngine rewrites. A config that doesn't parse has
// none.
func engineAddrs(raw []byte, paths [][]string) []string {
	var doc yaml.Node
	if yaml.Unmarshal(raw, &doc) != nil || len(doc.Content) == 0 {
		return nil
	}
	var out []string
	for _, path := range paths {
		walk(doc.Content[0], path, func(n *yaml.Node) { out = append(out, n.Value) })
	}
	return out
}

// walk is the one traversal of the engine config: Declared counts the
// addresses it finds and the rewrite moves the same ones, so a path added for
// one can't be missed by the other.
func walk(n *yaml.Node, path []string, fn func(*yaml.Node)) {
	n = resolveAlias(n)
	if len(path) == 0 {
		if n.Kind == yaml.ScalarNode {
			fn(n)
		}
		return
	}
	switch {
	case path[0] == "*" && n.Kind == yaml.SequenceNode:
		for _, item := range n.Content {
			walk(item, path[1:], fn)
		}
	case n.Kind == yaml.MappingNode:
		for _, v := range mapValues(n, path[0]) {
			walk(v, path[1:], fn)
		}
	}
}

// mapValues are key's values in mapping n: every one n sets itself, since a
// parser that allows a repeated key may take any, or, when n sets none, the
// one from the mappings n merges with `<<`, the first that sets it winning as
// YAML merges do. It is empty when nothing sets key.
func mapValues(n *yaml.Node, key string) []*yaml.Node {
	var own, merges []*yaml.Node
	for i := 0; i+1 < len(n.Content); i += 2 {
		switch n.Content[i].Value {
		case key:
			own = append(own, n.Content[i+1])
		case "<<":
			merges = append(merges, mergeSources(n.Content[i+1])...)
		}
	}
	if len(own) > 0 {
		return own
	}
	for _, src := range merges {
		if got := mapValues(src, key); len(got) > 0 {
			return got
		}
	}
	return nil
}

// mergeSources are the mappings a `<<` value merges: one mapping, or a
// sequence of them, each possibly an alias.
func mergeSources(v *yaml.Node) []*yaml.Node {
	v = resolveAlias(v)
	items := []*yaml.Node{v}
	if v.Kind == yaml.SequenceNode {
		items = v.Content
	}
	var out []*yaml.Node
	for _, item := range items {
		if item = resolveAlias(item); item.Kind == yaml.MappingNode {
			out = append(out, item)
		}
	}
	return out
}

func resolveAlias(n *yaml.Node) *yaml.Node {
	for n.Kind == yaml.AliasNode {
		n = n.Alias
	}
	return n
}
