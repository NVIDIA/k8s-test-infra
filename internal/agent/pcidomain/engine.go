// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package pcidomain

import (
	"bytes"
	"fmt"

	yaml "go.yaml.in/yaml/v3"
)

// enginePaths are the engine config's PCI addresses, which mock NVML reports
// as PCI info, the PCIe topology and NVLink remote bus IDs. "*" is every item
// of a sequence.
var enginePaths = [][]string{
	{"device_defaults", "pci", "bus_id"},
	{"devices", "*", "pci", "bus_id"},
	{"pcie_topology", "root_complexes", "*", "id"},
	{"pcie_topology", "root_complexes", "*", "devices", "*"},
	{"nvlink", "switches", "*", "bdf"},
	{"nvlink", "links", "*", "remote_pci_bus_id"},
	{"nvlink", "device_links", "*", "links", "*", "remote_pci_bus_id"},
}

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
		rewrite(doc.Content[0], path, m)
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

// rewrite applies m to every scalar at path below n.
func rewrite(n *yaml.Node, path []string, m Map) {
	for n.Kind == yaml.AliasNode {
		n = n.Alias
	}
	if len(path) == 0 {
		if n.Kind == yaml.ScalarNode {
			n.Value = m.Addr(n.Value)
		}
		return
	}
	switch {
	case path[0] == "*" && n.Kind == yaml.SequenceNode:
		for _, item := range n.Content {
			rewrite(item, path[1:], m)
		}
	case n.Kind == yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			if n.Content[i].Value == path[0] {
				rewrite(n.Content[i+1], path[1:], m)
			}
		}
	}
}
