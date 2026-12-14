//go:build e2e

// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"cmp"
	"encoding/json"
	"maps"
	"slices"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/yaml"

	nicstate "github.com/NVIDIA/k8s-test-infra/internal/nic/state"
	"github.com/NVIDIA/k8s-test-infra/internal/nri/inject"
)

const (
	// nicVendor is the PCI vendor the Network Operator's NodeFeatureRule
	// nvidia-nics-rules matches, together with nicClasses.
	nicVendor = "15b3"
	// nfdLabelNamespace is the prefix NFD gives the labels it owns by default.
	nfdLabelNamespace = "feature.node.kubernetes.io/"
)

// podSelectorJSON is one entry of nri.hostSys.podSelectors, kept as the JSON
// the release holds, so putting the list back changes no entry.
type podSelectorJSON = json.RawMessage

// selects reports whether the NRI plugin applies s to a pod carrying
// podLabels. It reads s with the plugin's own parser, so a selector the
// plugin ignores, such as one without a positive term, selects nothing here
// either.
func selects(s podSelectorJSON, podLabels map[string]string) bool {
	parsed, err := inject.ParseHostSysPodSelectors("[" + string(s) + "]")
	return err == nil && len(parsed) == 1 && parsed[0].Matches(labels.Set(podLabels))
}

// hostSysValues returns Mokka chart values whose nri.hostSys.podSelectors
// are sels. An empty list selects no pod. The values are JSON, which Helm
// reads as YAML.
func hostSysValues(sels []podSelectorJSON) ([]byte, error) {
	if sels == nil {
		sels = []podSelectorJSON{}
	}
	return json.Marshal(map[string]any{
		"nri": map[string]any{"hostSys": map[string]any{"podSelectors": sels}},
	})
}

// podSelectorsWithout returns the nri.hostSys.podSelectors of a Mokka
// release's values, as `helm get values` prints them, without those that
// select a pod carrying podLabels. A run that stopped before its cleanup leaves
// such a selector, and the scenario puts back the list from before it.
func podSelectorsWithout(values []byte, podLabels map[string]string) ([]podSelectorJSON, error) {
	var v struct {
		NRI struct {
			HostSys struct {
				PodSelectors []podSelectorJSON `json:"podSelectors"`
			} `json:"hostSys"`
		} `json:"nri"`
	}
	if err := yaml.Unmarshal(values, &v); err != nil {
		return nil, err
	}
	return slices.DeleteFunc(v.NRI.HostSys.PodSelectors, func(s podSelectorJSON) bool { return selects(s, podLabels) }), nil
}

// withPodSelectors returns a Mokka release's values, as `helm get values`
// prints them, with nri.hostSys.podSelectors set to sels where the values
// set it. Values that don't set it are returned as they are.
func withPodSelectors(values []byte, sels []podSelectorJSON) ([]byte, error) {
	var v map[string]any
	if err := yaml.Unmarshal(values, &v); err != nil {
		return nil, err
	}
	nri, _ := v["nri"].(map[string]any)
	hostSys, _ := nri["hostSys"].(map[string]any)
	if _, ok := hostSys["podSelectors"]; !ok {
		return values, nil
	}
	if sels == nil {
		sels = []podSelectorJSON{}
	}
	hostSys["podSelectors"] = sels
	return yaml.Marshal(v)
}

// withSelector returns sels with one more selector for pods carrying podLabels,
// leaving sels as it is.
func withSelector(sels []podSelectorJSON, podLabels map[string]string) []podSelectorJSON {
	sel, err := json.Marshal(metav1.LabelSelector{MatchLabels: podLabels})
	if err != nil {
		panic(err) // a map of strings always encodes
	}
	return append(slices.Clone(sels), sel)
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

// holdsAll reports whether NFD's scan holds every function Mokka renders,
// each at least as often as it is rendered.
func holdsAll(scan, rendered map[pciFunction]int) bool {
	for f, n := range rendered {
		if scan[f] < n {
			return false
		}
	}
	return true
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

// podList is the part of a pod list the scenario reads.
type podList struct {
	Items []struct {
		Metadata struct {
			Name            string           `json:"name"`
			OwnerReferences []ownerReference `json:"ownerReferences"`
		} `json:"metadata"`
		Spec struct {
			NodeName string `json:"nodeName"`
		} `json:"spec"`
		Status struct {
			ContainerStatuses []struct {
				RestartCount int `json:"restartCount"`
			} `json:"containerStatuses"`
		} `json:"status"`
	} `json:"items"`
}

// ownerReference names the object that owns a pod.
type ownerReference struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

// daemonPod is a pod of a DaemonSet: its name, its node and how often its
// containers restarted. A pod the DaemonSet replaces gets a new name.
type daemonPod struct {
	Name     string
	Node     string
	Restarts int
}

// ofDaemonSet returns the pods the DaemonSet named ds owns, sorted by node
// and name.
func (l podList) ofDaemonSet(ds string) []daemonPod {
	var out []daemonPod
	for _, p := range l.Items {
		owner := ownerReference{Kind: "DaemonSet", Name: ds}
		if !slices.Contains(p.Metadata.OwnerReferences, owner) {
			continue
		}
		dp := daemonPod{Name: p.Metadata.Name, Node: p.Spec.NodeName}
		for _, c := range p.Status.ContainerStatuses {
			dp.Restarts += c.RestartCount
		}
		out = append(out, dp)
	}
	slices.SortFunc(out, func(a, b daemonPod) int {
		return cmp.Or(cmp.Compare(a.Node, b.Node), cmp.Compare(a.Name, b.Name))
	})
	return out
}

// podNodes lists the nodes of pods in order, once each. A pod not yet
// scheduled has no node and is left out.
func podNodes(pods []daemonPod) []string {
	var out []string
	for _, p := range pods {
		if p.Node != "" && !slices.Contains(out, p.Node) {
			out = append(out, p.Node)
		}
	}
	return out
}

// hostnameKey is the node label a split pins each Mokka release to.
const hostnameKey = "kubernetes.io/hostname"

// unpinned returns release values without a nodeSelector on hostnameKey, so
// the release runs on every worker again. A run stopped after the split
// leaves that pin in the values the next run starts from.
func unpinned(values []byte) ([]byte, error) {
	var v map[string]any
	if err := yaml.Unmarshal(values, &v); err != nil {
		return nil, err
	}
	sel, ok := v["nodeSelector"].(map[string]any)
	if !ok {
		return values, nil
	}
	delete(sel, hostnameKey)
	if len(sel) == 0 {
		delete(v, "nodeSelector")
	}
	return yaml.Marshal(v)
}
