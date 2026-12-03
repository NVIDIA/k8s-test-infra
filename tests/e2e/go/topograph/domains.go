// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package topograph

import (
	"fmt"
	"regexp"
	"strings"

	"sigs.k8s.io/yaml"
)

// DomainMovesFile is where the node agent records, on the node, the PCI
// domains it renders as others because the host uses them. The resolved NIC
// state holds the declared addresses; every surface Topograph reads shows the
// moved ones.
const DomainMovesFile = "/var/lib/nvml-mock/pci-domains.yaml"

var domainRE = regexp.MustCompile(`^[0-9a-f]{4}$`)

// ParseDomainMoves reads the record's remaps into a map from declared to
// rendered domain, four lowercase hex digits each. An empty record moves
// nothing.
func ParseDomainMoves(data []byte) (map[string]string, error) {
	var record struct {
		Remaps []struct {
			From string `json:"from"`
			To   string `json:"to"`
		} `json:"remaps"`
	}
	if err := yaml.Unmarshal(data, &record); err != nil {
		return nil, fmt.Errorf("parse %s: %w", DomainMovesFile, err)
	}
	moves := make(map[string]string, len(record.Remaps))
	for _, r := range record.Remaps {
		from, to := strings.ToLower(r.From), strings.ToLower(r.To)
		if !domainRE.MatchString(from) || !domainRE.MatchString(to) {
			return nil, fmt.Errorf("%s: remap %q to %q is not two four-digit domains", DomainMovesFile, r.From, r.To)
		}
		moves[from] = to
	}
	return moves, nil
}

// MoveDomain is addr as the node renders it: in normalized form, with its
// domain replaced when moves moves it.
func MoveDomain(addr string, moves map[string]string) string {
	addr = NormalizeBusID(addr)
	if dom, rest, ok := strings.Cut(addr, ":"); ok {
		if to, moved := moves[dom]; moved {
			return to + ":" + rest
		}
	}
	return addr
}
