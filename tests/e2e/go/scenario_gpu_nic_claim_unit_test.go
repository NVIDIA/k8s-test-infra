//go:build e2e

// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/pcidomain"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/source"
	"github.com/NVIDIA/k8s-test-infra/internal/nic/declaration"
	nicstate "github.com/NVIDIA/k8s-test-infra/internal/nic/state"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/kube"
)

func TestGPUNICSimulatedAddressesFollowTechnologyAndDomainMoves(t *testing.T) {
	t.Parallel()
	nics := nicstate.NICs{Devices: []nicstate.RDMADevice{
		{Name: "mlx5_0", Function: "00AA:01:00.0", Ports: []nicstate.Port{{Technology: v1alpha1.NICTechnologyIB}}},
		{Name: "mlx5_1", Function: "00bb:01:00.0", Ports: []nicstate.Port{{Technology: v1alpha1.NICTechnologyRoCE}}},
		{Name: "mlx5_2", Function: "00aa:01:00.0", Ports: []nicstate.Port{{Technology: v1alpha1.NICTechnologyIB}}},
		{Name: "mlx5_3", Function: "00cc:01:00.1", Ports: []nicstate.Port{
			{Technology: v1alpha1.NICTechnologyRoCE}, {Technology: v1alpha1.NICTechnologyIB},
		}},
	}}
	moved := pcidomain.MapOf(agent.PCIDomainState{Remaps: []agent.PCIDomainRemap{{From: "00aa", To: "00ee"}}})

	require.Equal(t, []string{"00cc:01:00.1", "00ee:01:00.0"}, simulatedNICAddresses(nics, v1alpha1.NICTechnologyIB, moved))
	require.Equal(t, []string{"00bb:01:00.0", "00cc:01:00.1"}, simulatedNICAddresses(nics, v1alpha1.NICTechnologyRoCE, moved))
	require.Empty(t, simulatedNICAddresses(nics, v1alpha1.NICTechnologyEFA, moved))
}

// gpuNICSlices is a synthetic node: two GPUs per NUMA node, Mokka's NICs on
// both, the node's own NIC on NUMA node 0, and a virtual device. Nothing
// shares a pcieRoot across GPUs and NICs.
const gpuNICSlices = `{"items":[
 {"spec":{"driver":"gpu.nvidia.com","nodeName":"node-a","pool":{"name":"node-a"},"devices":[
  {"name":"gpu-1","attributes":{"resource.kubernetes.io/numaNode":{"int":0},"resource.kubernetes.io/pcieRoot":{"string":"pci00a1:00"}}},
  {"name":"gpu-0","attributes":{"resource.kubernetes.io/numaNode":{"int":0},"resource.kubernetes.io/pcieRoot":{"string":"pci00a0:00"}}},
  {"name":"gpu-2","attributes":{"resource.kubernetes.io/numaNode":{"int":1},"resource.kubernetes.io/pcieRoot":{"string":"pci00b0:00"}}},
  {"name":"gpu-3","attributes":{"resource.kubernetes.io/numaNode":{"int":1},"resource.kubernetes.io/pcieRoot":{"string":"pci00b1:00"}}}]}},
 {"spec":{"driver":"gpu.nvidia.com","nodeName":"node-b","pool":{"name":"node-b"},"devices":[
  {"basic":{"attributes":{"resource.kubernetes.io/numaNode":{"int":0}}},"name":"gpu-0"}]}},
 {"spec":{"driver":"dra.net","nodeName":"node-a","pool":{"name":"node-a"},"devices":[
  {"name":"pci-00c0-01-00-0","attributes":{"dra.net/pciAddress":{"string":"00c0:01:00.0"},"dra.net/rdmaDevice":{"string":"mlx5_0"},"dra.net/ifName":{"string":"enP192p1s0np0"},"dra.net/mac":{"string":"02:00:00:00:00:01"},"resource.kubernetes.io/numaNode":{"int":0},"resource.kubernetes.io/pcieRoot":{"string":"pci00c0:00"}}},
  {"name":"pci-00d0-01-00-0","attributes":{"dra.net/pciAddress":{"string":"00d0:01:00.0"},"dra.net/rdmaDevice":{"string":"mlx5_1"},"resource.kubernetes.io/numaNode":{"int":1},"resource.kubernetes.io/pcieRoot":{"string":"pci00d0:00"}}},
  {"name":"pci-0000-00-02-0","attributes":{"dra.net/pciAddress":{"string":"0000:00:02.0"},"dra.net/rdmaDevice":{"string":"mlx5_2"},"resource.kubernetes.io/numaNode":{"int":0},"resource.kubernetes.io/pcieRoot":{"string":"pci0000:00"}}},
  {"name":"tunl0","attributes":{"dra.net/virtual":{"bool":true}}}]}}
]}`

func gpuNICTestDevices(t *testing.T) []kube.DRADevice {
	t.Helper()
	devs, err := kube.ParseResourceSliceDevices([]byte(gpuNICSlices))
	require.NoError(t, err)
	return devs
}

func TestGPUNICSliceDevicesPickTheNode(t *testing.T) {
	t.Parallel()
	devs := gpuNICTestDevices(t)

	gpus := devicesOn(devs, draGPUDriver, "node-a")
	require.Equal(t, []string{"gpu-0", "gpu-1", "gpu-2", "gpu-3"}, names(gpus), "sorted, node-a only")
	numa, ok := numaNode(gpus[2])
	require.True(t, ok)
	require.EqualValues(t, 1, numa)

	other := devicesOn(devs, draGPUDriver, "node-b")
	require.Len(t, other, 1)
	_, ok = numaNode(other[0])
	require.True(t, ok, "v1beta1 nests attributes under basic")
	require.Equal(t, []string{"gpu-0"}, missingTopology(other), "no pcieRoot")
	require.Empty(t, missingTopology(gpus))

	nics := claimableNICs(devs, "node-a", []string{"00c0:01:00.0", "00d0:01:00.0"})
	require.Equal(t, []string{"pci-00c0-01-00-0", "pci-00d0-01-00-0"}, names(nics), "the node's own NIC and virtual devices are left out")
	require.Equal(t, "dra.net pci-00c0-01-00-0 (NUMA 0, pcieRoot pci00c0:00, 00c0:01:00.0, mlx5_0, enP192p1s0np0)", describeDevice(nics[0]))
	require.Empty(t, claimableNICs(devs, "node-b", []string{"00c0:01:00.0"}))
}

func names(devs []kube.DRADevice) []string {
	out := make([]string, 0, len(devs))
	for _, d := range devs {
		out = append(out, d.Name)
	}
	return out
}

func TestGPUNICPinMakesTheConstraintMoveTheNIC(t *testing.T) {
	t.Parallel()
	devs := gpuNICTestDevices(t)
	gpus := devicesOn(devs, draGPUDriver, "node-a")
	nics := claimableNICs(devs, "node-a", []string{"00c0:01:00.0", "00d0:01:00.0"})

	pin, err := gpuNUMAPin(gpus, nics)
	require.NoError(t, err)
	require.EqualValues(t, 1, pin, "the first NIC is on NUMA node 0, so the GPU goes to 1")

	_, err = gpuNUMAPin(gpus, nics[:1])
	require.ErrorContains(t, err, "share NUMA node 0 only")
	_, err = gpuNUMAPin(gpus[:2], nics[1:])
	require.ErrorContains(t, err, "no GPU on NUMA node 1")
	_, err = gpuNUMAPin(gpus, nil)
	require.ErrorContains(t, err, "no claimable NIC")
}

func TestGPUNICSharedPCIeRoots(t *testing.T) {
	t.Parallel()
	devs := gpuNICTestDevices(t)
	gpus := devicesOn(devs, draGPUDriver, "node-a")
	nics := claimableNICs(devs, "node-a", []string{"00c0:01:00.0", "00d0:01:00.0"})
	require.Empty(t, sharedPCIeRoots(gpus, nics))

	own := claimableNICs(devs, "node-a", []string{"0000:00:02.0"})
	gpus[0].Attributes[pcieRootAttribute] = kube.DRAAttribute{String: ptr("pci0000:00")}
	require.Equal(t, []string{"pci0000:00"}, sharedPCIeRoots(gpus, append(nics, own...)))
}

func ptr[T any](v T) *T { return &v }

func TestGPUNICClaimManifest(t *testing.T) {
	t.Parallel()
	c := gpuNICClaim{
		Name: "gpu-nic-eth", Namespace: "default", Node: "node-a",
		Constraint: numaNodeAttribute, GPUNUMA: 1, NICAddresses: []string{"00c0:01:00.0", "00d0:01:00.0"},
		GPUClass: "gpu.nvidia.com", NICClass: "dranet",
	}
	docs := bytes.Split(c.Manifest(), []byte("\n---\n"))
	require.Len(t, docs, 2)

	var tmpl struct {
		APIVersion string `json:"apiVersion"`
		Kind       string
		Metadata   struct{ Name, Namespace string }
		Spec       struct {
			Spec struct {
				Devices struct {
					Requests []struct {
						Name    string
						Exactly struct {
							DeviceClassName string `json:"deviceClassName"`
							Count           int
							Selectors       []struct {
								CEL struct{ Expression string } `json:"cel"`
							}
						}
					}
					Constraints []struct {
						MatchAttribute string `json:"matchAttribute"`
					}
				}
			}
		}
	}
	require.NoError(t, yaml.UnmarshalStrict(docs[0], &tmpl))
	require.Equal(t, "ResourceClaimTemplate", tmpl.Kind)
	require.Equal(t, "gpu-nic-eth", tmpl.Metadata.Name)
	reqs := tmpl.Spec.Spec.Devices.Requests
	require.Len(t, reqs, 2)
	require.Equal(t, "gpu", reqs[0].Name)
	require.Equal(t, "gpu.nvidia.com", reqs[0].Exactly.DeviceClassName)
	require.Equal(t, 1, reqs[0].Exactly.Count)
	require.Equal(t,
		`"numaNode" in device.attributes["resource.kubernetes.io"] && device.attributes["resource.kubernetes.io"].numaNode == 1`,
		reqs[0].Exactly.Selectors[0].CEL.Expression)
	require.Equal(t, "nic", reqs[1].Name)
	require.Equal(t, "dranet", reqs[1].Exactly.DeviceClassName)
	require.Equal(t,
		`"pciAddress" in device.attributes["dra.net"] && device.attributes["dra.net"].pciAddress in ["00c0:01:00.0", "00d0:01:00.0"]`,
		reqs[1].Exactly.Selectors[0].CEL.Expression)
	require.Equal(t, numaNodeAttribute, tmpl.Spec.Spec.Devices.Constraints[0].MatchAttribute)

	var pod struct {
		Kind string
		Spec struct {
			Affinity struct {
				NodeAffinity struct {
					Required struct {
						Terms []struct {
							MatchFields []struct{ Values []string } `json:"matchFields"`
						} `json:"nodeSelectorTerms"`
					} `json:"requiredDuringSchedulingIgnoredDuringExecution"`
				} `json:"nodeAffinity"`
			}
			ResourceClaims []struct {
				Name                      string
				ResourceClaimTemplateName string `json:"resourceClaimTemplateName"`
			} `json:"resourceClaims"`
		}
	}
	require.NoError(t, yaml.Unmarshal(docs[1], &pod))
	require.Equal(t, "Pod", pod.Kind)
	require.Equal(t, []string{"node-a"}, pod.Spec.Affinity.NodeAffinity.Required.Terms[0].MatchFields[0].Values)
	require.Equal(t, "gpu-nic-eth", pod.Spec.ResourceClaims[0].ResourceClaimTemplateName)

	c.Constraint = pcieRootAttribute
	require.Contains(t, string(c.Manifest()), "matchAttribute: "+pcieRootAttribute)
}

func TestGPUNICAllocatedFromMatchesThePool(t *testing.T) {
	t.Parallel()
	devs := gpuNICTestDevices(t)
	nic, ok := allocatedFrom(devs, kube.DRAAllocatedDevice{Request: "nic", Driver: "dra.net", Pool: "node-a", Device: "pci-00d0-01-00-0"})
	require.True(t, ok)
	require.Equal(t, "mlx5_1", nic.StringAttribute(dranetDriver+"/rdmaDevice"))
	_, ok = allocatedFrom(devs, kube.DRAAllocatedDevice{Driver: "dra.net", Pool: "node-b", Device: "pci-00d0-01-00-0"})
	require.False(t, ok, "a device is matched on its pool too")
}

func TestGPUNICPortsAway(t *testing.T) {
	t.Parallel()
	for reason, want := range map[string]int{
		"18 network ports": 0,
		"18 network ports, 1 in another network namespace": 1,
		"12 network ports, 3 in another network namespace": 3,
	} {
		got, ok := portsAway(reason)
		require.True(t, ok, reason)
		require.Equal(t, want, got, reason)
	}
	for _, reason := range []string{"", "off: no NIC slots", "1 of 18 network ports not created: x", "18 network ports, x in another network namespace"} {
		_, ok := portsAway(reason)
		require.False(t, ok, reason)
	}
}

func TestGPUNICLegValuesStartFromTheRelease(t *testing.T) {
	t.Parallel()
	const release = "gpu:\n  profile: vrnvl72\nnics:\n  rdma: {umadMode: \"666\"}\n  configurations: [{slots: [nic0], configuration: eth-1x200}]\n"
	decode := func(data []byte, err error) map[string]any {
		t.Helper()
		require.NoError(t, err)
		var v map[string]any
		require.NoError(t, json.Unmarshal(data, &v))
		return v
	}

	ib := gpuNICLegValues["vrnvl72"]["ib"]
	got := decode(releaseValuesFor([]byte(release), &ib))
	require.Equal(t, map[string]any{"profile": "vrnvl72"}, got["gpu"], "the release's other values stay")
	nics := got["nics"].(map[string]any)
	require.Equal(t, map[string]any{"umadMode": "666", "umad": true, "ipoib": true}, nics["rdma"],
		"the leg's RDMA software merges over the release's")
	require.Len(t, nics["configurations"], 1)
	require.Equal(t, "ib-xdr-4plane", nics["configurations"].([]any)[0].(map[string]any)["configuration"])

	eth := gpuNICLegValues["vrnvl72"]["eth"]
	got = decode(releaseValuesFor([]byte(release), &eth))
	nics = got["nics"].(map[string]any)
	require.NotContains(t, nics, "configurations", "a leg without choices runs the defaults")
	require.Equal(t, map[string]any{"umadMode": "666"}, nics["rdma"], "an earlier leg's RDMA software goes")

	got = decode(releaseValuesFor([]byte(release), nil))
	want := map[string]any{}
	require.NoError(t, yaml.Unmarshal([]byte(release), &want))
	require.Equal(t, want, got, "no leg gives the release's values back")

	for _, release := range []string{"", "null\n"} {
		require.Equal(t, map[string]any{}, decode(releaseValuesFor([]byte(release), nil)), "%q", release)
		got = decode(releaseValuesFor([]byte(release), &ib))
		require.Equal(t, map[string]any{"umad": true, "ipoib": true}, got["nics"].(map[string]any)["rdma"], "%q", release)
	}
	_, err := releaseValuesFor([]byte("nics: [1]\n"), &eth)
	require.Error(t, err)
}

// TestGPUNICLegValuesMatchWhatHelmReturns checks the comparison the scenario
// makes after each upgrade: helm get values returns the values it was given
// as YAML with sorted keys, which must match them, and a leaked value must
// not.
func TestGPUNICLegValuesMatchWhatHelmReturns(t *testing.T) {
	t.Parallel()
	ib := gpuNICLegValues["vrnvl72"]["ib"]
	data, err := releaseValuesFor([]byte("gpu:\n  profile: vrnvl72\n"), &ib)
	require.NoError(t, err)
	// As helm get values --output yaml prints them: keys sorted.
	const returned = "gpu:\n  profile: vrnvl72\nnics:\n  configurations:\n  - configuration: ib-xdr-4plane\n    slots: [nic0, nic1, nic2, nic3, nic4, nic5, nic6, nic7]\n  rdma:\n    ipoib: true\n    umad: true\n"
	same, err := sameValues([]byte(returned), data)
	require.NoError(t, err)
	require.True(t, same, "%s", data)

	same, err = sameValues([]byte(returned+"    umadMode: \"666\"\n"), data)
	require.NoError(t, err)
	require.False(t, same, "a value the leg didn't set")

	same, err = sameValues([]byte("null\n"), []byte("{}"))
	require.NoError(t, err)
	require.True(t, same, "no values are an empty map")
}

// TestGPUNICLegsRunTheirTechnology renders the chart with each leg's values
// and checks that the node it declares has NICs to claim on that leg's
// technology, and umad files and IPoIB sysfs entries on an InfiniBand leg, as gb300
// has.
func TestGPUNICLegsRunTheirTechnology(t *testing.T) {
	t.Parallel()
	// The NIC functions each leg can claim. On InfiniBand, a PF per
	// ConnectX NIC: gb300's four ConnectX-8s, vrnvl72's eight ConnectX-9s.
	// On Ethernet, the BlueFields' network PFs too: gb300's four ConnectX-8s
	// with a PF per plane and the BlueField-3's two; vrnvl72's eight
	// ConnectX-9s and the BlueField-4s' four.
	claimableNICs := map[string]int{"gb300/ib": 4, "gb300/eth": 18, "vrnvl72/ib": 8, "vrnvl72/eth": 12}
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("no helm")
	}
	chart := filepath.Join("..", "..", "..", "deployments", "nvml-mock", "helm", "nvml-mock")
	for _, leg := range gpuNICLegs {
		for profile, legs := range gpuNICLegValues {
			v, ok := legs[leg.Name]
			if !ok {
				continue
			}
			t.Run(profile+"/"+leg.Name, func(t *testing.T) {
				t.Parallel()
				data, err := releaseValuesFor([]byte("gpu:\n  profile: "+profile+"\n"), &v)
				require.NoError(t, err)
				values := filepath.Join(t.TempDir(), "values.json")
				require.NoError(t, os.WriteFile(values, data, 0o600))
				var stderr bytes.Buffer
				cmd := exec.CommandContext(t.Context(), "helm", "template", "t", chart, "-f", values,
					"--show-only", "templates/configmap.yaml")
				cmd.Stderr = &stderr
				out, err := cmd.Output()
				require.NoError(t, err, stderr.String())
				var cm struct {
					Data map[string]string `json:"data"`
				}
				require.NoError(t, yaml.Unmarshal(out, &cm))
				nics, err := source.ResolveNICs([]byte(cm.Data["config.yaml"]), "node-a")
				require.NoError(t, err)
				require.Len(t, simulatedNICAddresses(nics, leg.Technology, nil), claimableNICs[profile+"/"+leg.Name], "NICs to claim")
				if leg.Technology == v1alpha1.NICTechnologyIB {
					require.True(t, nics.RDMA.UMAD, "umad files, as on gb300")
					require.True(t, slices.ContainsFunc(nics.Netdevs, func(n nicstate.Netdev) bool {
						return n.LinkLayer == nicstate.LinkLayerInfiniBand
					}), "IPoIB sysfs entries, as on gb300")
					// The e2e requires no issm on these legs, which holds only
					// while every InfiniBand port has planes.
					for _, d := range nics.Devices {
						for _, p := range d.Ports {
							if p.Technology == v1alpha1.NICTechnologyIB {
								require.NotZero(t, p.Planes, "%s port %d: an InfiniBand port without planes renders an issm", d.Name, p.Number)
							}
						}
					}
				}
			})
		}
	}
}

// TestGPUNICConfigurationsMatchNICProfiles reads the chart's GPU and NIC
// profiles: each leg's choices name configurations the slots' NIC profiles
// declare and leave some slot with a port of the leg's technology, and a leg
// left out is one no NIC profile of the GPU profile can run.
func TestGPUNICConfigurationsMatchNICProfiles(t *testing.T) {
	t.Parallel()
	for gpuProfile, legs := range gpuNICLegValues {
		t.Run(gpuProfile, func(t *testing.T) {
			t.Parallel()
			slots, nicProfiles := chartNICSlots(t, gpuProfile)
			for _, leg := range gpuNICLegs {
				values, ok := legs[leg.Name]
				if !ok {
					for name, p := range nicProfiles {
						for _, c := range p.Spec.Configurations {
							require.False(t, runsTechnology(c, leg.Technology),
								"%s's configuration %s runs %s: add a %s leg for %s to gpuNICLegValues", name, c.Name, leg.Technology, leg.Name, gpuProfile)
						}
					}
					continue
				}
				found := false
				for _, c := range slotConfigurations(t, slots, nicProfiles, values.Configurations) {
					found = found || runsTechnology(c, leg.Technology)
				}
				require.True(t, found, "%s leg: no slot of %s runs a %s port", leg.Name, gpuProfile, leg.Technology)
			}
		})
	}
}

// gpuProfileSlot is one NIC slot of a chart GPU profile.
type gpuProfileSlot struct {
	Slot    string `json:"slot"`
	Profile string `json:"profile"`
}

// chartNICSlots reads the NIC slots of the chart's GPU profile and the NIC
// profiles they name.
func chartNICSlots(t *testing.T, gpuProfile string) ([]gpuProfileSlot, map[string]*v1alpha1.SNICProfile) {
	t.Helper()
	profiles := filepath.Join("..", "..", "..", "deployments", "nvml-mock", "helm", "nvml-mock", "profiles")
	data, err := os.ReadFile(filepath.Join(profiles, gpuProfile+".yaml"))
	require.NoError(t, err)
	var doc struct {
		NICs struct {
			Slots []gpuProfileSlot `json:"slots"`
		} `json:"nics"`
	}
	require.NoError(t, yaml.Unmarshal(data, &doc))
	require.NotEmpty(t, doc.NICs.Slots, "%s declares no NIC slots", gpuProfile)
	nicProfiles := map[string]*v1alpha1.SNICProfile{}
	for _, s := range doc.NICs.Slots {
		if nicProfiles[s.Profile] != nil {
			continue
		}
		data, err := os.ReadFile(filepath.Join(profiles, "nics", s.Profile+".yaml"))
		require.NoError(t, err)
		nicProfiles[s.Profile], err = declaration.DecodeProfile(data)
		require.NoError(t, err, s.Profile)
	}
	return doc.NICs.Slots, nicProfiles
}

// slotConfigurations is the configuration each slot runs under choices: the
// one a choice names, else its profile's default. It fails on a name the
// slot's profile doesn't declare.
func slotConfigurations(t *testing.T, slots []gpuProfileSlot, nicProfiles map[string]*v1alpha1.SNICProfile,
	choices []v1alpha1.NICConfigurationChoice,
) []v1alpha1.NICConfiguration {
	t.Helper()
	chosen := map[string]string{}
	for _, c := range choices {
		for _, slot := range c.Slots {
			chosen[slot] = c.Configuration
		}
	}
	out := make([]v1alpha1.NICConfiguration, 0, len(slots))
	for _, s := range slots {
		p := nicProfiles[s.Profile]
		name, ok := chosen[s.Slot]
		if !ok {
			name = p.Spec.DefaultConfiguration
		}
		i := slices.IndexFunc(p.Spec.Configurations, func(c v1alpha1.NICConfiguration) bool { return c.Name == name })
		require.GreaterOrEqual(t, i, 0, "slot %s's profile %s declares no configuration %s", s.Slot, s.Profile, name)
		out = append(out, p.Spec.Configurations[i])
	}
	return out
}

func runsTechnology(c v1alpha1.NICConfiguration, tech v1alpha1.NICTechnology) bool {
	return slices.ContainsFunc(c.Ports, func(p v1alpha1.NICPort) bool { return p.Technology == tech })
}

func TestGPUNICRDMAFilesScriptListsOneDevice(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	dir := t.TempDir()
	entry := func(class, name, ibdev, dev string) {
		p := filepath.Join(dir, class, name)
		require.NoError(t, os.MkdirAll(p, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(p, "ibdev"), []byte(ibdev+"\n"), 0o644))
		if dev != "" {
			require.NoError(t, os.WriteFile(filepath.Join(p, "dev"), []byte(dev+"\n"), 0o644))
		}
	}
	entry("infiniband_verbs", "uverbs0", "mlx5_0", "120:192")
	entry("infiniband_verbs", "uverbs1", "mlx5_1", "120:193")
	entry("infiniband_verbs", "uverbs10", "mlx5_10", "120:202")
	entry("infiniband_mad", "umad1", "mlx5_1", "120:1")
	entry("infiniband_mad", "issm1", "mlx5_1", "120:65")
	entry("infiniband_mad", "umad2", "mlx5_1", "")

	out, err := exec.Command("sh", "-c", rdmaFilesScript(dir, "mlx5_1")).CombinedOutput()
	require.NoError(t, err, string(out))
	require.Equal(t, []string{"issm1 120:65", "umad1 120:1", "uverbs1 120:193"}, strings.Split(strings.TrimSpace(string(out)), "\n"),
		"mlx5_1's entries with a dev file, sorted, and not mlx5_10's")
}
