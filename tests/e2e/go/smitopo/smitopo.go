// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Package smitopo reads the matrix `nvidia-smi topo -m` prints and lists how
// two of them differ, so the e2e can hold a simulated node's matrix to a
// captured tray's. It has no build tag, so its unit tests run with
// `go test ./...`.
package smitopo

import (
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// The columns after the device columns, as nvidia-smi names them.
const (
	CPUAffinity  = "CPU Affinity"
	NUMAAffinity = "NUMA Affinity"
	GPUNUMAID    = "GPU NUMA ID"
)

const (
	legendHeading    = "Legend:"
	nicLegendHeading = "NIC Legend:"
)

var (
	ansiEscape  = regexp.MustCompile("\x1b\\[[0-9;]*m")
	deviceLabel = regexp.MustCompile(`^(GPU|NIC)[0-9]+$`)
	nicLegend   = regexp.MustCompile(`^(NIC[0-9]+):\s*(\S+)$`)
)

// Matrix is one `nvidia-smi topo -m` output.
type Matrix struct {
	// Devices are the device columns in order: GPU0, GPU1, ..., NIC0, ...
	Devices []string
	// Cells holds each cell by row and column label: Cells["GPU0"]["NIC3"].
	// The diagonal reads "X".
	Cells map[string]map[string]string
	// Affinity holds each GPU's affinity columns by name: CPUAffinity,
	// NUMAAffinity, GPUNUMAID. NIC rows leave them empty.
	Affinity map[string]map[string]string
	// Legend is the legend's lines, trimmed, in order.
	Legend []string
	// NICs maps each NIC column to the RDMA device the NIC legend names.
	NICs map[string]string
}

// Parse reads out, the output of `nvidia-smi topo -m`.
func Parse(out string) (Matrix, error) {
	lines := strings.Split(ansiEscape.ReplaceAllString(out, ""), "\n")
	header := slices.IndexFunc(lines, func(l string) bool {
		f := strings.Split(l, "\t")
		return len(f) > 1 && strings.TrimSpace(f[0]) == "" && strings.TrimSpace(f[1]) == "GPU0"
	})
	if header < 0 {
		return Matrix{}, errors.New("no matrix header: no line starts with a GPU0 column")
	}
	m := Matrix{Cells: map[string]map[string]string{}, Affinity: map[string]map[string]string{}, NICs: map[string]string{}}
	extra := m.parseHeader(lines[header])
	rest := lines[header+1:]
	for len(rest) > 0 {
		f := strings.Split(rest[0], "\t")
		if !deviceLabel.MatchString(strings.TrimSpace(f[0])) {
			break
		}
		if err := m.parseRow(f, extra); err != nil {
			return Matrix{}, err
		}
		rest = rest[1:]
	}
	if len(m.Cells) != len(m.Devices) {
		return Matrix{}, fmt.Errorf("%d rows for %d device columns", len(m.Cells), len(m.Devices))
	}
	if err := m.parseLegends(rest); err != nil {
		return Matrix{}, err
	}
	return m, nil
}

// parseHeader reads the device columns into m and returns the names of the
// columns after them.
func (m *Matrix) parseHeader(line string) (extra []string) {
	for _, h := range strings.Split(line, "\t")[1:] {
		switch h = strings.TrimSpace(h); {
		case deviceLabel.MatchString(h):
			m.Devices = append(m.Devices, h)
		case h != "":
			extra = append(extra, h)
		}
	}
	return extra
}

// parseRow reads one device's row, split at tabs, whose columns after the
// device columns are named extra.
func (m *Matrix) parseRow(f, extra []string) error {
	label, n := strings.TrimSpace(f[0]), len(m.Devices)
	if len(f) < n+1 {
		return fmt.Errorf("row %s has %d cells, want %d", label, len(f)-1, n)
	}
	row := map[string]string{}
	for j, col := range m.Devices {
		if row[col] = strings.TrimSpace(f[j+1]); row[col] == "" {
			return fmt.Errorf("row %s has no cell for %s", label, col)
		}
	}
	m.Cells[label] = row
	// nvidia-smi pads the affinity columns with empty fields unevenly (two
	// tabs before GPU NUMA ID), so the non-empty ones are matched to the
	// header in order.
	var values []string
	for _, v := range f[n+1:] {
		if v = strings.TrimSpace(v); v != "" {
			values = append(values, v)
		}
	}
	if len(values) == 0 {
		return nil
	}
	if len(values) != len(extra) {
		return fmt.Errorf("row %s has %d affinity values %q for columns %q", label, len(values), values, extra)
	}
	m.Affinity[label] = map[string]string{}
	for k, name := range extra {
		m.Affinity[label][name] = values[k]
	}
	return nil
}

// parseLegends reads the lines after the matrix: the legend and the NIC
// legend, which must name every NIC column.
func (m *Matrix) parseLegends(lines []string) error {
	section := ""
	for _, l := range lines {
		l = strings.TrimSpace(l)
		switch {
		case l == "":
		case l == legendHeading || l == nicLegendHeading:
			section = l
		case section == legendHeading:
			m.Legend = append(m.Legend, l)
		case section == nicLegendHeading:
			sub := nicLegend.FindStringSubmatch(l)
			if sub == nil {
				return fmt.Errorf("NIC legend line %q", l)
			}
			m.NICs[sub[1]] = sub[2]
		}
	}
	return m.checkNICLegend()
}

func (m *Matrix) checkNICLegend() error {
	for _, d := range m.Devices {
		if _, ok := m.NICs[d]; strings.HasPrefix(d, "NIC") && !ok {
			return fmt.Errorf("the NIC legend does not name %s", d)
		}
	}
	return nil
}

// name is how Diff identifies a device across two matrices: a GPU by its
// column, a NIC by the RDMA device the legend names, since the NICs are
// numbered in PCI address order and an address can move between nodes.
func (m Matrix) name(device string) string {
	if nic, ok := m.NICs[device]; ok {
		return nic
	}
	return device
}

// byName keys the cells by name, so a NIC that moved column still meets
// itself.
func (m Matrix) byName() map[string]map[string]string {
	out := map[string]map[string]string{}
	for row, cells := range m.Cells {
		named := map[string]string{}
		for col, v := range cells {
			named[m.name(col)] = v
		}
		out[m.name(row)] = named
	}
	return out
}

// Diff lists every way got differs from want: the devices, each cell between
// two of them, the affinity columns other than those in ignore, the legend,
// and the NIC legend, which numbers the NICs. It is empty when the two match.
func Diff(want, got Matrix, ignore ...string) []string {
	var out []string
	wantCells, gotCells := want.byName(), got.byName()
	wantNames, gotNames := slices.Sorted(maps.Keys(wantCells)), slices.Sorted(maps.Keys(gotCells))
	if !slices.Equal(wantNames, gotNames) {
		out = append(out, fmt.Sprintf("devices: got %v, want %v", gotNames, wantNames))
	}
	for _, row := range wantNames {
		for _, col := range wantNames {
			g, ok := gotCells[row][col]
			if w := wantCells[row][col]; ok && g != w {
				out = append(out, fmt.Sprintf("%s-%s: got %s, want %s", row, col, g, w))
			}
		}
	}
	out = append(out, diffAffinity(want, got, wantNames, ignore)...)
	if !slices.Equal(want.Legend, got.Legend) {
		out = append(out, fmt.Sprintf("legend: got %q, want %q", got.Legend, want.Legend))
	}
	if !maps.Equal(want.NICs, got.NICs) {
		out = append(out, fmt.Sprintf("NIC legend: got %v, want %v", got.NICs, want.NICs))
	}
	return out
}

func diffAffinity(want, got Matrix, devices, ignore []string) []string {
	var out []string
	for _, gpu := range devices {
		for _, column := range slices.Sorted(maps.Keys(want.Affinity[gpu])) {
			if slices.Contains(ignore, column) {
				continue
			}
			if g, w := got.Affinity[gpu][column], want.Affinity[gpu][column]; g != w {
				out = append(out, fmt.Sprintf("%s %s: got %q, want %q", gpu, column, g, w))
			}
		}
	}
	return out
}
