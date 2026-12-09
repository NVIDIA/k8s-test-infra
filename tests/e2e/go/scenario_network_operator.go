//go:build e2e

// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"

	nicstate "github.com/NVIDIA/k8s-test-infra/internal/nic/state"
)

const (
	// nicVendor is the PCI vendor the Network Operator's NodeFeatureRule
	// nvidia-nics-rules matches, together with nicClasses.
	nicVendor = "15b3"
	// nfdLabelNamespace is the prefix NFD gives the labels it owns by default.
	nfdLabelNamespace = "feature.node.kubernetes.io/"
	// hostSysPodSelectorsArg is the node agent flag the Mokka chart renders
	// nri.hostSys.podSelectors into.
	hostSysPodSelectorsArg = "--host-sys-pod-selectors="
)

// labelSelector is a Kubernetes label selector in nri.hostSys.podSelectors.
// The scenario sets matchLabels only.
type labelSelector struct {
	MatchLabels      map[string]string `json:"matchLabels,omitempty"`
	MatchExpressions []json.RawMessage `json:"matchExpressions,omitempty"`
}

// selects reports whether s selects a pod carrying labels: every label it
// matches is on the pod with that value. A selector with expressions is not
// read, and the scenario never writes one.
func (s labelSelector) selects(labels map[string]string) bool {
	if len(s.MatchExpressions) > 0 {
		return false
	}
	for k, v := range s.MatchLabels {
		if got, ok := labels[k]; !ok || got != v {
			return false
		}
	}
	return true
}

// hostSysValues returns Mokka chart values whose nri.hostSys.podSelectors
// select the pods carrying each of selectors. With none it selects no pod. The
// values are JSON, which Helm reads as YAML.
func hostSysValues(selectors ...map[string]string) ([]byte, error) {
	sels := make([]labelSelector, 0, len(selectors))
	for _, s := range selectors {
		sels = append(sels, labelSelector{MatchLabels: s})
	}
	return json.Marshal(map[string]any{
		"nri": map[string]any{"hostSys": map[string]any{"podSelectors": sels}},
	})
}

// hostSysArgsSelect reports whether the node agent's args select a pod carrying
// labels for the merged /sys. The args are what the running node agent was
// started with, so they show a selection an earlier run left, including one
// written with fewer labels.
func hostSysArgsSelect(args []string, labels map[string]string) bool {
	for _, a := range args {
		v, ok := strings.CutPrefix(a, hostSysPodSelectorsArg)
		if !ok {
			continue
		}
		var sels []labelSelector
		if json.Unmarshal([]byte(v), &sels) != nil {
			return false
		}
		if slices.ContainsFunc(sels, func(s labelSelector) bool { return s.selects(labels) }) {
			return true
		}
	}
	return false
}

// nicClasses are the PCI classes nvidia-nics-rules matches: Ethernet and
// InfiniBand controllers.
var nicClasses = []string{"0200", "0207"}

// pciFunction is a PCI function as NFD's pci.device feature records it. NFD
// keeps no address, so functions are told apart only by class and device.
type pciFunction struct {
	// Class is the base class and subclass, four hex digits such as "0207".
	Class string
	// Device is the device ID, four hex digits such as "1023".
	Device string
}

// nodeFeature is the part of an NFD NodeFeature object the scenario reads.
type nodeFeature struct {
	Spec struct {
		// Labels are the labels the worker derives itself, those from feature
		// files included. NFD's master adds NodeFeatureRule labels to the
		// node only, so they never appear here.
		Labels   map[string]string `json:"labels"`
		Features struct {
			Instances map[string]struct {
				Elements []struct {
					Attributes map[string]string `json:"attributes"`
				} `json:"elements"`
			} `json:"instances"`
		} `json:"features"`
	} `json:"spec"`
}

// nicFunctions counts the functions in NFD's pci.device feature that
// nvidia-nics-rules matches.
func (nf nodeFeature) nicFunctions() map[pciFunction]int {
	out := map[pciFunction]int{}
	for _, e := range nf.Spec.Features.Instances["pci.device"].Elements {
		a := e.Attributes
		if a["vendor"] == nicVendor && slices.Contains(nicClasses, a["class"]) {
			out[pciFunction{Class: a["class"], Device: a["device"]}]++
		}
	}
	return out
}

// renderedNICFunctions counts the functions Mokka renders that
// nvidia-nics-rules matches, keyed the way NFD records them.
func renderedNICFunctions(nics nicstate.NICs) map[pciFunction]int {
	out := map[pciFunction]int{}
	for _, f := range nics.Functions {
		class := strings.ToLower(strings.TrimPrefix(f.Class, "0x"))
		if len(class) < 4 {
			continue
		}
		class = class[:4]
		if f.PCI.VendorID == nicVendor && slices.Contains(nicClasses, class) {
			out[pciFunction{Class: class, Device: f.PCI.DeviceID}]++
		}
	}
	return out
}

// addCounts adds b to a copy of a: NFD's scan must hold the node's own
// functions as well as the ones Mokka renders.
func addCounts(a, b map[pciFunction]int) map[pciFunction]int {
	out := maps.Clone(a)
	if out == nil {
		out = map[pciFunction]int{}
	}
	for k, n := range b {
		out[k] += n
	}
	return out
}

// nfdLabels keeps the labels under NFD's default namespace. The node's other
// labels come from Kubernetes, Kind or the operator itself, and the scenario
// does not check them.
func nfdLabels(labels map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range labels {
		if strings.HasPrefix(k, nfdLabelNamespace) {
			out[k] = v
		}
	}
	return out
}

// lostLabels lists, sorted, the NFD labels of before that after lacks or
// carries with another value.
func lostLabels(before, after map[string]string) []string {
	var lost []string
	for k, v := range nfdLabels(before) {
		if got, ok := after[k]; !ok || got != v {
			lost = append(lost, k+"="+v)
		}
	}
	slices.Sort(lost)
	return lost
}
