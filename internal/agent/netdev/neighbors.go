// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package netdev

import (
	"encoding/json"
	"fmt"
)

// neighborsJSON is what `lldpcli -f json0 show neighbors` prints: json0 keeps
// every value in a list, so the shape doesn't change with the count.
type neighborsJSON struct {
	LLDP []struct {
		Interface []struct {
			Name    string `json:"name"`
			Chassis []struct {
				Name []struct {
					Value string `json:"value"`
				} `json:"name"`
			} `json:"chassis"`
			Port []struct {
				ID []struct {
					Value string `json:"value"`
				} `json:"id"`
			} `json:"port"`
		} `json:"interface"`
	} `json:"lldp"`
}

// neighbor is the switch port lldpd hears on one of the node's ports.
type neighbor struct {
	Switch, Port string
}

// parseNeighbors reads lldpcli's json0 output into each port's neighbors.
func parseNeighbors(out []byte) (map[string][]neighbor, error) {
	var doc neighborsJSON
	if err := json.Unmarshal(out, &doc); err != nil {
		return nil, fmt.Errorf("lldpcli output: %w", err)
	}
	got := map[string][]neighbor{}
	for _, l := range doc.LLDP {
		for _, i := range l.Interface {
			var n neighbor
			if len(i.Chassis) > 0 && len(i.Chassis[0].Name) > 0 {
				n.Switch = i.Chassis[0].Name[0].Value
			}
			if len(i.Port) > 0 && len(i.Port[0].ID) > 0 {
				n.Port = i.Port[0].ID[0].Value
			}
			got[i.Name] = append(got[i.Name], n)
		}
	}
	return got, nil
}
