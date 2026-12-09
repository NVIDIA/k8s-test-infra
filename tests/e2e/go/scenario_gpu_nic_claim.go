//go:build e2e

// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/pcidomain"
	nicstate "github.com/NVIDIA/k8s-test-infra/internal/nic/state"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/kube"
)

const (
	// dranetDriver is the DRA driver name dranet publishes its devices under.
	dranetDriver = "dra.net"

	// numaNodeAttribute and pcieRootAttribute are the standard device
	// attributes both drivers publish, and the ones the claims match on.
	numaNodeAttribute = "resource.kubernetes.io/numaNode"
	pcieRootAttribute = "resource.kubernetes.io/pcieRoot"

	// gpuNICPodImage has GNU stat: the RDMA check reads device numbers with
	// %Hr:%Lr, which BusyBox's stat lacks. The NRI scenario's pods use it too.
	gpuNICPodImage = "debian:bookworm-slim"
)

// gpuNICLeg is one way a profile's NICs run in the scenario.
type gpuNICLeg struct {
	// Name is the leg's label suffix: eth or ib.
	Name string
	// Technology is what the ports of a claimable NIC's RDMA device run.
	Technology v1alpha1.NICTechnology
}

// gpuNICLegs are the legs in the order they run. InfiniBand first: it is
// gb300's default, so that leg needs no Mokka rollout.
var gpuNICLegs = []gpuNICLeg{
	{Name: "ib", Technology: v1alpha1.NICTechnologyIB},
	{Name: "eth", Technology: v1alpha1.NICTechnologyRoCE},
}

// nicValues are the chart values a leg sets.
type nicValues struct {
	// Configurations are nics.configurations; empty runs the profile's
	// defaults.
	Configurations []v1alpha1.NICConfigurationChoice
	// RDMA is merged over nics.rdma: the RDMA software of the image the
	// profile's nodes run that way, where it isn't the profile's.
	RDMA map[string]any
}

// gpuNICLegValues is, per profile and leg, the values that run the profile's
// NICs that way. A leg missing here is one the profile's NIC profiles can't
// run; TestGPUNICConfigurationsMatchNICProfiles fails when a NIC profile
// gains a configuration for it.
var gpuNICLegValues = map[string]map[string]nicValues{
	// cx8-c8280z runs ib-xdr-4plane by default and declares eth-multiplane.
	"gb300": {
		"ib":  {},
		"eth": {Configurations: []v1alpha1.NICConfigurationChoice{{Slots: []string{"nic0", "nic1", "nic2", "nic3"}, Configuration: "eth-multiplane"}}},
	},
	// cx9-vr runs eth-1x200 by default, as the vr-nvl72 capture shows, and
	// declares ib-xdr-4plane. vrnvl72's image, captured on Ethernet, loads
	// neither ib_umad nor ib_ipoib; on InfiniBand it is assumed to load both,
	// as gb300's does.
	"vrnvl72": {
		"ib": {
			Configurations: []v1alpha1.NICConfigurationChoice{{
				Slots:         []string{"nic0", "nic1", "nic2", "nic3", "nic4", "nic5", "nic6", "nic7"},
				Configuration: "ib-xdr-4plane",
			}},
			RDMA: map[string]any{"umad": true, "ipoib": true},
		},
		"eth": {},
	},
}

// releaseValuesFor are the nvml-mock release's values for a leg: orig, the
// release's user values as the scenario found them, with nics.configurations
// set to the leg's and the leg's RDMA software merged over nics.rdma. A nil
// leg gives orig back. The release is upgraded with these and
// --reset-values, so the next leg, or the cleanup, drops what a leg set. The
// values are JSON, which Helm reads as YAML.
func releaseValuesFor(orig []byte, leg *nicValues) ([]byte, error) {
	values := map[string]any{}
	if err := yaml.Unmarshal(orig, &values); err != nil {
		return nil, fmt.Errorf("read the release's values: %w", err)
	}
	if values == nil {
		values = map[string]any{}
	}
	if leg != nil {
		nics, err := nicsValue(values)
		if err != nil {
			return nil, err
		}
		leg.applyTo(nics)
		values["nics"] = nics
	}
	return json.Marshal(values)
}

// sameValues reports whether a and b, Helm values as YAML or JSON, hold the
// same values, whatever the order of their keys; no values and an empty map
// are the same.
func sameValues(a, b []byte) (bool, error) {
	var maps [2]map[string]any
	for i, data := range [][]byte{a, b} {
		if err := yaml.Unmarshal(data, &maps[i]); err != nil {
			return false, fmt.Errorf("read the values: %w", err)
		}
		if maps[i] == nil {
			maps[i] = map[string]any{}
		}
	}
	return reflect.DeepEqual(maps[0], maps[1]), nil
}

// nicsValue is a copy of the nics map of a release's values, empty when they
// have none.
func nicsValue(values map[string]any) (map[string]any, error) {
	switch nics := values["nics"].(type) {
	case nil:
		return map[string]any{}, nil
	case map[string]any:
		return maps.Clone(nics), nil
	default:
		return nil, fmt.Errorf("the release's nics value is a %T, not a map", nics)
	}
}

// applyTo sets the leg's values in nics, a release's nics map: its
// configurations, or none so the profile's defaults run, and its RDMA
// software over nics.rdma.
func (v nicValues) applyTo(nics map[string]any) {
	if len(v.Configurations) > 0 {
		nics["configurations"] = v.Configurations
	} else {
		delete(nics, "configurations")
	}
	if len(v.RDMA) == 0 {
		return
	}
	rdma, _ := nics["rdma"].(map[string]any)
	rdma = maps.Clone(rdma)
	if rdma == nil {
		rdma = map[string]any{}
	}
	maps.Copy(rdma, v.RDMA)
	nics["rdma"] = rdma
}

// simulatedNICAddresses are the PCI addresses, as the node renders them after
// its domain moves, of the NIC functions whose RDMA device has a port running
// tech. dranet publishes a device per PCI function at these addresses; a
// claim limited to them never takes the node's own NIC.
func simulatedNICAddresses(nics nicstate.NICs, tech v1alpha1.NICTechnology, moved pcidomain.Map) []string {
	var out []string
	for _, d := range nics.Devices {
		if slices.ContainsFunc(d.Ports, func(p nicstate.Port) bool { return p.Technology == tech }) {
			out = append(out, strings.ToLower(moved.Addr(d.Function)))
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func numaNode(d kube.DRADevice) (int64, bool) { return d.IntAttribute(numaNodeAttribute) }

// describeDevice names the device and where it sits, for messages and
// reports.
func describeDevice(d kube.DRADevice) string {
	numa := "none"
	if n, ok := numaNode(d); ok {
		numa = strconv.FormatInt(n, 10)
	}
	s := fmt.Sprintf("%s %s (NUMA %s, pcieRoot %s", d.Driver, d.Name, numa, d.StringAttribute(pcieRootAttribute))
	if a := d.StringAttribute(dranetDriver + "/pciAddress"); a != "" {
		s += ", " + a
	}
	if r := d.StringAttribute(dranetDriver + "/rdmaDevice"); r != "" {
		s += ", " + r
	}
	if i := d.StringAttribute(dranetDriver + "/ifName"); i != "" {
		s += ", " + i
	}
	return s + ")"
}

// devicesOn are the devices driver publishes for node. They are sorted by
// name, as the ResourceSlices list them in no set order and a failure message
// should read the same on every run.
func devicesOn(devs []kube.DRADevice, driver, node string) []kube.DRADevice {
	var out []kube.DRADevice
	for _, d := range devs {
		if d.Driver == driver && d.Node == node {
			out = append(out, d)
		}
	}
	slices.SortFunc(out, func(a, b kube.DRADevice) int { return cmp.Compare(a.Name, b.Name) })
	return out
}

// claimableNICs are the dranet devices of node at addrs, the simulated
// functions whose ports run the leg's technology. dranet also publishes the
// node's own interfaces and, on gb300, functions of the other technology,
// which a claim of this leg must not get.
func claimableNICs(devs []kube.DRADevice, node string, addrs []string) []kube.DRADevice {
	return slices.DeleteFunc(devicesOn(devs, dranetDriver, node), func(d kube.DRADevice) bool {
		return !slices.Contains(addrs, d.StringAttribute(dranetDriver+"/pciAddress"))
	})
}

// missingTopology lists the devices that publish no NUMA node or pcieRoot.
func missingTopology(devs []kube.DRADevice) []string {
	var out []string
	for _, d := range devs {
		if _, ok := numaNode(d); !ok || d.StringAttribute(pcieRootAttribute) == "" {
			out = append(out, d.Name)
		}
	}
	return out
}

// gpuNUMAPin picks the NUMA node the claim pins its GPU to. Without a pin the
// allocator takes the first GPU and the first NIC, which share a NUMA node on
// both trays, so a claim that dropped the constraint would still pass. Pinned
// to a NUMA node other than the first NIC's, the constraint has to move the
// NIC. The node must have a GPU and a NIC there, and on the first NIC's.
func gpuNUMAPin(gpus, nics []kube.DRADevice) (int64, error) {
	if len(nics) == 0 {
		return 0, errors.New("no claimable NIC")
	}
	first, ok := numaNode(nics[0])
	if !ok {
		return 0, fmt.Errorf("%s publishes no NUMA node", nics[0].Name)
	}
	both := map[int64]bool{}
	for _, g := range gpus {
		n, ok := numaNode(g)
		if !ok {
			continue
		}
		if slices.ContainsFunc(nics, func(d kube.DRADevice) bool {
			m, ok := numaNode(d)
			return ok && m == n
		}) {
			both[n] = true
		}
	}
	if !both[first] {
		return 0, fmt.Errorf("no GPU on NUMA node %d, the first NIC's", first)
	}
	for _, n := range slices.Sorted(maps.Keys(both)) {
		if n != first {
			return n, nil
		}
	}
	return 0, fmt.Errorf("GPUs and claimable NICs share NUMA node %d only, so the constraint can't be told from no constraint", first)
}

// sharedPCIeRoots lists, sorted, the pcieRoots a GPU and a NIC both have. The
// pcieRoot claim can only stay pending for its constraint when there is none.
func sharedPCIeRoots(gpus, nics []kube.DRADevice) []string {
	roots := map[string]bool{}
	for _, g := range gpus {
		if r := g.StringAttribute(pcieRootAttribute); r != "" {
			roots[r] = true
		}
	}
	var out []string
	for _, n := range nics {
		if r := n.StringAttribute(pcieRootAttribute); roots[r] && !slices.Contains(out, r) {
			out = append(out, r)
		}
	}
	slices.Sort(out)
	return out
}

// celStringList renders ss as a CEL list literal.
func celStringList(ss []string) string {
	quoted := make([]string, len(ss))
	for i, s := range ss {
		quoted[i] = strconv.Quote(s)
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

// gpuNICClaim is one claim template and the pod that uses it.
type gpuNICClaim struct {
	// Name names the template and the pod.
	Name, Namespace string
	// Node is the node the pod is pinned to.
	Node string
	// Constraint is the attribute both devices must share.
	Constraint string
	// GPUNUMA is the NUMA node the GPU request selects.
	GPUNUMA int64
	// NICAddresses are the PCI addresses the NIC request may take.
	NICAddresses []string
	// GPUClass and NICClass are the device classes of the two requests.
	GPUClass, NICClass string
}

// Manifest renders the template and the pod. The pod is placed by node
// affinity, not nodeName, so the scheduler allocates the claim. Each selector
// tests that an attribute is there before reading it: CEL fails the whole
// claim on a device without it rather than skipping that device.
func (c gpuNICClaim) Manifest() []byte {
	gpuSel := fmt.Sprintf(`"numaNode" in device.attributes["resource.kubernetes.io"] && device.attributes["resource.kubernetes.io"].numaNode == %d`, c.GPUNUMA)
	nicSel := fmt.Sprintf(`"pciAddress" in device.attributes[%q] && device.attributes[%q].pciAddress in %s`,
		dranetDriver, dranetDriver, celStringList(c.NICAddresses))
	return []byte(fmt.Sprintf(`apiVersion: resource.k8s.io/v1
kind: ResourceClaimTemplate
metadata:
  name: %[1]s
  namespace: %[2]s
spec:
  spec:
    devices:
      requests:
        - name: gpu
          exactly:
            deviceClassName: %[3]s
            count: 1
            selectors:
              - cel:
                  expression: %[4]s
        - name: nic
          exactly:
            deviceClassName: %[5]s
            count: 1
            selectors:
              - cel:
                  expression: %[6]s
      constraints:
        - matchAttribute: %[7]s
---
apiVersion: v1
kind: Pod
metadata:
  name: %[1]s
  namespace: %[2]s
spec:
  restartPolicy: Never
  # The TERM trap lets the pod go in a second, so a moved port comes back
  # without waiting out the default grace.
  terminationGracePeriodSeconds: 1
  affinity:
    nodeAffinity:
      requiredDuringSchedulingIgnoredDuringExecution:
        nodeSelectorTerms:
          - matchFields:
              - key: metadata.name
                operator: In
                values: [%[8]q]
  containers:
    - name: app
      image: %[9]s
      command: ["/bin/sh", "-c"]
      args: ["trap 'exit 0' TERM; sleep 3600 & wait"]
      resources:
        claims:
          - name: devices
  resourceClaims:
    - name: devices
      resourceClaimTemplateName: %[1]s
`, c.Name, c.Namespace, c.GPUClass, strconv.Quote(gpuSel), c.NICClass, strconv.Quote(nicSel), c.Constraint, c.Node, gpuNICPodImage))
}

// rdmaFilesScript lists, under the node's rendered /sys/class at classDir,
// the uverbs, umad and issm entries of RDMA device ibdev as
// "<name> <major>:<minor>", from their dev files.
func rdmaFilesScript(classDir, ibdev string) string {
	return "cd " + classDir + " && for d in infiniband_verbs/uverbs* infiniband_mad/umad* infiniband_mad/issm*; do " +
		`[ -r "$d/dev" ] && [ "$(cat "$d/ibdev" 2>/dev/null)" = ` + strconv.Quote(ibdev) + ` ] && echo "${d##*/} $(cat "$d/dev")"; ` +
		"done | LC_ALL=C sort"
}

// portsAway reads how many simulated ports netdev reports in another network
// namespace from its reason, "N network ports[, M in another network
// namespace]"; false when the reason is not of that form.
func portsAway(reason string) (int, bool) {
	head, tail, found := strings.Cut(reason, ", ")
	if _, ok := strings.CutSuffix(head, " network ports"); !ok {
		return 0, false
	}
	if !found {
		return 0, true
	}
	n, ok := strings.CutSuffix(tail, " in another network namespace")
	if !ok {
		return 0, false
	}
	m, err := strconv.Atoi(n)
	if err != nil {
		return 0, false
	}
	return m, true
}

// allocatedFrom is the device of devs a claim was allocated, and false when it
// got one outside them.
func allocatedFrom(devs []kube.DRADevice, a kube.DRAAllocatedDevice) (kube.DRADevice, bool) {
	i := slices.IndexFunc(devs, func(d kube.DRADevice) bool { return d.Is(a) })
	if i < 0 {
		return kube.DRADevice{}, false
	}
	return devs[i], true
}
