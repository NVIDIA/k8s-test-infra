// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package provisioner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apixv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	kubeletapis "k8s.io/kubelet/pkg/apis"
	"sigs.k8s.io/yaml"

	mokkav1alpha1 "github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/inventory"
)

func TestNewNodeIsTheMEPExample(t *testing.T) {
	t.Parallel()

	inv := loadTestInventory()
	node, err := NewNode(inv, &inv.Spec.RackGroups[0], gb300Profile(), "x7k2p")
	require.NoError(t, err)

	requireNode(t, `
metadata:
  name: load-test-scale-x7k2p
  annotations:
    kwok.x-k8s.io/node: fake
    mokka.nvidia.com/labels-from-template: run.ai/simulated-gpu-node-pool,topology.kubernetes.io/zone
  labels:
    app.kubernetes.io/managed-by: mokka-kwok-provisioner
    mokka.nvidia.com/inventory: load-test
    mokka.nvidia.com/rack-group: scale
    mokka.nvidia.com/sgpu-node: "true"
    mokka.nvidia.com/node-type: KWOK
    run.ai/simulated-gpu-node-pool: scale
    topology.kubernetes.io/zone: zone-a
    nvidia.com/gpu.deploy.operands: "false"
    kubernetes.io/hostname: load-test-scale-x7k2p
    kubernetes.io/os: linux
    kubernetes.io/arch: arm64
    beta.kubernetes.io/os: linux
    beta.kubernetes.io/arch: arm64
  ownerReferences:
    - apiVersion: mokka.nvidia.com/v1alpha1
      kind: SGPUInventory
      name: load-test
      uid: 0b5c2f7e-8d1a-4c4e-9b0f-6a7d3e2c1f90
      blockOwnerDeletion: false
spec:
  taints:
    - key: kwok.x-k8s.io/node
      value: fake
      effect: NoSchedule
status:
  capacity:
    cpu: "144"
    memory: 960Gi
    pods: "250"
    ephemeral-storage: 1Ti
  allocatable:
    cpu: "144"
    memory: 960Gi
    pods: "250"
    ephemeral-storage: 1Ti
  nodeInfo:
    architecture: arm64
    operatingSystem: linux
    kubeletVersion: fake
`, node)
}

func TestNewNodeDefaultsWhatTheTemplateLeavesOut(t *testing.T) {
	t.Parallel()
	kwok := []corev1.Taint{{Key: "kwok.x-k8s.io/node", Value: "fake", Effect: corev1.TaintEffectNoSchedule}}

	for name, tc := range map[string]struct {
		template     *mokkav1alpha1.NodeTemplate
		wantTaints   []corev1.Taint
		wantCapacity corev1.ResourceList
	}{
		"no template": {
			template:     nil,
			wantTaints:   kwok,
			wantCapacity: capacity("144", "960Gi", "110"),
		},
		"an empty taints list": {
			template:     &mokkav1alpha1.NodeTemplate{Taints: []corev1.Taint{}},
			wantTaints:   []corev1.Taint{},
			wantCapacity: capacity("144", "960Gi", "110"),
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			inv := loadTestInventory()
			group := &inv.Spec.RackGroups[0]
			group.Node.Template = tc.template

			node, err := NewNode(inv, group, gb300Profile(), "x7k2p")
			require.NoError(t, err)
			require.Equal(t, map[string]string{"kwok.x-k8s.io/node": "fake"}, node.Annotations, "no labels come from the template")
			require.Equal(t, tc.wantTaints, node.Spec.Taints)
			requireSameQuantities(t, tc.wantCapacity, node.Status.Capacity)
			requireSameQuantities(t, tc.wantCapacity, node.Status.Allocatable)
		})
	}
}

func TestNewNodeNeedsAValidHost(t *testing.T) {
	t.Parallel()
	cpu := &mokkav1alpha1.HostCPU{Architecture: "arm64", Cores: 144}
	memory := &mokkav1alpha1.HostMemory{Capacity: resource.MustParse("960Gi")}

	for name, tc := range map[string]struct {
		host    *mokkav1alpha1.SGPUHost
		wantErr string
	}{
		"no host":             {host: nil, wantErr: "sets no node.host.cpu.architecture or node.host.cpu.cores or node.host.memory: "},
		"no CPU":              {host: &mokkav1alpha1.SGPUHost{Memory: memory}, wantErr: "sets no node.host.cpu.architecture or node.host.cpu.cores: "},
		"no CPU architecture": {host: &mokkav1alpha1.SGPUHost{CPU: &mokkav1alpha1.HostCPU{Product: "Grace", Cores: 144}, Memory: memory}, wantErr: "sets no node.host.cpu.architecture: "},
		"a CPU architecture that no label can hold": {
			host:    &mokkav1alpha1.SGPUHost{CPU: &mokkav1alpha1.HostCPU{Architecture: "arm64 ", Cores: 144}, Memory: memory},
			wantErr: `sets node.host.cpu.architecture to "arm64 ", which can't be a Node's kubernetes.io/arch label: `,
		},
		"no CPU cores":       {host: &mokkav1alpha1.SGPUHost{CPU: &mokkav1alpha1.HostCPU{Architecture: "arm64"}, Memory: memory}, wantErr: "sets no node.host.cpu.cores: "},
		"negative CPU cores": {host: &mokkav1alpha1.SGPUHost{CPU: &mokkav1alpha1.HostCPU{Architecture: "arm64", Cores: -1}, Memory: memory}, wantErr: "sets no node.host.cpu.cores: "},
		"no memory":          {host: &mokkav1alpha1.SGPUHost{CPU: cpu}, wantErr: "sets no node.host.memory: "},
		"zero memory":        {host: &mokkav1alpha1.SGPUHost{CPU: cpu, Memory: &mokkav1alpha1.HostMemory{Capacity: resource.MustParse("0")}}, wantErr: "sets no node.host.memory: "},
		"negative memory":    {host: &mokkav1alpha1.SGPUHost{CPU: cpu, Memory: &mokkav1alpha1.HostMemory{Capacity: resource.MustParse("-1Gi")}}, wantErr: "sets no node.host.memory: "},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			profile := gb300Profile()
			profile.Spec.Node.Host = tc.host
			inv := loadTestInventory()

			node, err := NewNode(inv, &inv.Spec.RackGroups[0], profile, "x7k2p")
			require.ErrorIs(t, err, ErrInvalidHost)
			require.ErrorContains(t, err, "rack profile gb300-nvl72 "+tc.wantErr)
			require.Nil(t, node)
		})
	}
}

// The inventory CRD refuses these template labels. The builder replaces them
// anyway, because the provisioner and the control plane find its Nodes by their
// ManagedByLabel.
func TestNewNodeKeepsMokkasLabels(t *testing.T) {
	t.Parallel()

	inv := loadTestInventory()
	group := &inv.Spec.RackGroups[0]
	group.Node.Template.Labels = map[string]string{
		inventory.ManagedByLabel: "kwokctl",
		corev1.LabelHostname:     "elsewhere",
		corev1.LabelArchStable:   "amd64",
		kubeletapis.LabelOS:      "windows",
		kubeletapis.LabelArch:    "amd64",
	}

	node, err := NewNode(inv, group, gb300Profile(), "x7k2p")
	require.NoError(t, err)
	require.Subset(t, node.Labels, map[string]string{
		inventory.ManagedByLabel: "mokka-kwok-provisioner",
		corev1.LabelHostname:     "load-test-scale-x7k2p",
		corev1.LabelArchStable:   "arm64",
		kubeletapis.LabelOS:      "linux",
		kubeletapis.LabelArch:    "arm64",
	})
}

// A template can't set a label that the builder sets: the inventory CRD's rules
// name each key or its prefix.
// TestSGPUInventoryCRDKeepsTheKWOKProvisionersLabels runs the rules.
func TestTheInventoryCRDRefusesTheLabelsNewNodeSets(t *testing.T) {
	t.Parallel()

	inv := loadTestInventory()
	group := &inv.Spec.RackGroups[0]
	group.Node.Template = nil
	node, err := NewNode(inv, group, gb300Profile(), "x7k2p")
	require.NoError(t, err)

	var rules strings.Builder
	for _, rule := range templateLabelsSchema(t).XValidations {
		rules.WriteString(rule.Rule + "\n")
	}
	for key := range node.Labels {
		prefix, _, _ := strings.Cut(key, "/")
		if !strings.Contains(rules.String(), "startsWith('"+prefix+"/')") {
			require.Contains(t, rules.String(), "'"+key+"'", "the CRD lets a node template set %s", key)
		}
	}
}

// The provisioner builds Nodes from its informers' cached objects, which it
// must never change.
func TestNewNodeSharesNothingWithItsInputs(t *testing.T) {
	t.Parallel()

	inv, profile := loadTestInventory(), gb300Profile()
	node, err := NewNode(inv, &inv.Spec.RackGroups[0], profile, "x7k2p")
	require.NoError(t, err)

	node.Labels["topology.kubernetes.io/zone"] = "zone-b"
	node.Labels["run.ai/simulated-gpu-node-pool"] = "other"
	node.Spec.Taints[0].Value = "real"
	node.Status.Capacity[corev1.ResourcePods] = resource.MustParse("1")
	node.Status.Allocatable[corev1.ResourceEphemeralStorage] = resource.MustParse("1Gi")

	require.Equal(t, loadTestInventory(), inv)
	require.Equal(t, gb300Profile(), profile)
}

// loadTestInventory returns MEP-0008's example inventory as the API server
// stores it, with its taints defaulted.
func loadTestInventory() *mokkav1alpha1.SGPUInventory {
	return &mokkav1alpha1.SGPUInventory{
		Name: "load-test",
		UID:  "0b5c2f7e-8d1a-4c4e-9b0f-6a7d3e2c1f90",
		Spec: mokkav1alpha1.SGPUInventorySpec{RackGroups: []mokkav1alpha1.RackGroup{{
			ID:         "scale",
			Count:      100,
			ProfileRef: mokkav1alpha1.ProfileReference{Name: "gb300-nvl72"},
			Node: mokkav1alpha1.RackGroupNode{
				Type:   mokkav1alpha1.NodeTypeKWOK,
				Source: mokkav1alpha1.NodeSourceMokka,
				Template: &mokkav1alpha1.NodeTemplate{
					Labels: map[string]string{
						"run.ai/simulated-gpu-node-pool": "scale",
						"topology.kubernetes.io/zone":    "zone-a",
					},
					Taints: []corev1.Taint{{Key: "kwok.x-k8s.io/node", Value: "fake", Effect: corev1.TaintEffectNoSchedule}},
					Capacity: corev1.ResourceList{
						corev1.ResourcePods:             resource.MustParse("250"),
						corev1.ResourceEphemeralStorage: resource.MustParse("1Ti"),
					},
				},
			},
		}}},
	}
}

// gb300Profile returns a rack profile with the host of MEP-0008's example Node.
func gb300Profile() *mokkav1alpha1.SGPURackProfile {
	return &mokkav1alpha1.SGPURackProfile{
		Name: "gb300-nvl72",
		Spec: mokkav1alpha1.SGPURackProfileSpec{Node: mokkav1alpha1.SGPUNode{Host: &mokkav1alpha1.SGPUHost{
			CPU:    &mokkav1alpha1.HostCPU{Vendor: "nvidia.com", Product: "Grace", Architecture: "arm64", Cores: 144},
			Memory: &mokkav1alpha1.HostMemory{Capacity: resource.MustParse("960Gi")},
		}}},
	}
}

// templateLabelsSchema returns the schema of a node template's labels in the
// generated SGPUInventory CRD.
func templateLabelsSchema(t *testing.T) apixv1.JSONSchemaProps {
	t.Helper()

	data, err := os.ReadFile(filepath.Join("..", "..", "..", "deployments", "mokka-crds", "helm", "mokka-crds", "templates", "mokka.nvidia.com_sgpuinventories.yaml"))
	require.NoError(t, err)
	var crd apixv1.CustomResourceDefinition
	require.NoError(t, yaml.Unmarshal(data, &crd))

	rackGroups := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].Properties["rackGroups"]
	require.NotNil(t, rackGroups.Items)
	require.NotNil(t, rackGroups.Items.Schema)
	return rackGroups.Items.Schema.Properties["node"].Properties["template"].Properties["labels"]
}

func capacity(cpu, memory, pods string) corev1.ResourceList {
	return corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse(cpu),
		corev1.ResourceMemory: resource.MustParse(memory),
		corev1.ResourcePods:   resource.MustParse(pods),
	}
}

// requireNode checks that node is the Node that want describes in YAML. Both
// go through the typed Node, so quantities compare by value and fields that
// want leaves out must be empty.
func requireNode(t *testing.T, want string, node *corev1.Node) {
	t.Helper()

	var wantNode corev1.Node
	require.NoError(t, yaml.UnmarshalStrict([]byte(want), &wantNode))
	wantYAML, err := yaml.Marshal(&wantNode)
	require.NoError(t, err)
	gotYAML, err := yaml.Marshal(node)
	require.NoError(t, err)
	require.YAMLEq(t, string(wantYAML), string(gotYAML))
}

func requireSameQuantities(t *testing.T, want, got corev1.ResourceList) {
	t.Helper()

	require.Len(t, got, len(want))
	for name, quantity := range want {
		require.Contains(t, got, name)
		require.Zero(t, quantity.Cmp(got[name]), "%s: want %s, got %s", name, quantity.String(), new(got[name]).String())
	}
}
