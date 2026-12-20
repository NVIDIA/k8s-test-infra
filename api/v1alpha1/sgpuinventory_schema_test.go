// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package v1alpha1

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apixv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/yaml"
)

const inventoryCRDFile = "mokka.nvidia.com_sgpuinventories.yaml"

func TestSGPUInventoryCRDRackGroupCountBound(t *testing.T) {
	t.Parallel()

	schema := loadSGPUInventoryCRD(t).Spec.Versions[0].Schema.OpenAPIV3Schema
	spec := schemaProperty(t, schema, "spec")
	rackGroups := schemaProperty(t, spec, "rackGroups")
	require.NotNil(t, rackGroups.Items)
	require.NotNil(t, rackGroups.Items.Schema)
	count := schemaProperty(t, rackGroups.Items.Schema, "count")
	require.NotNil(t, count.Minimum)
	require.NotNil(t, count.Maximum)
	require.InDelta(t, 1, *count.Minimum, 0)
	require.InDelta(t, 100_000, *count.Maximum, 0)
}

func TestSGPUInventoryCRDRackGroupNode(t *testing.T) {
	t.Parallel()

	schema := loadSGPUInventoryCRD(t).Spec.Versions[0].Schema.OpenAPIV3Schema
	group := schemaProperty(t, schemaProperty(t, schema, "spec"), "rackGroups").Items.Schema
	node := schemaProperty(t, group, "node")
	require.JSONEq(t, "{}", string(node.Default.Raw))
	kind := schemaProperty(t, node, "type")
	require.JSONEq(t, `"CPU"`, string(kind.Default.Raw))
	require.ElementsMatch(t, []apixv1.JSON{{Raw: []byte(`"CPU"`)}, {Raw: []byte(`"KWOK"`)}}, kind.Enum)
	require.Equal(t, "self == oldSelf", kind.XValidations[0].Rule)

	selector := schemaProperty(t, schemaProperty(t, group, "placement"), "nodeSelector")
	require.Len(t, selector.XValidations, 1)
	require.Contains(t, selector.XValidations[0].Rule, "!('mokka.nvidia.com/node-type' in self.matchLabels)")
	expressions := schemaProperty(t, selector, "matchExpressions")
	require.Equal(t, "self.key != 'mokka.nvidia.com/node-type'", expressions.Items.Schema.XValidations[0].Rule)
}

func TestSGPUInventoryCRDNodeDefaults(t *testing.T) {
	t.Parallel()
	server := newCRDAPIServer(t, inventoryCRDFile)

	inventory := provisionedInventory()
	inventory.Spec.RackGroups[0] = RackGroup{ID: "training", Count: 1, ProfileRef: ProfileReference{Name: "gb300-nvl72"}}

	stored := storedInventory(t, server, inventory)
	require.Equal(t, RackGroupNode{Type: NodeTypeCPU, Source: NodeSourceExternal}, stored.Spec.RackGroups[0].Node)
}

func TestSGPUInventoryCRDNodeTemplateDefaults(t *testing.T) {
	t.Parallel()
	server := newCRDAPIServer(t, inventoryCRDFile)
	kwok := []corev1.Taint{{Key: "kwok.x-k8s.io/node", Value: "fake", Effect: corev1.TaintEffectNoSchedule}}
	dedicated := []corev1.Taint{{Key: "dedicated", Value: "load-test", Effect: corev1.TaintEffectNoExecute}}

	for name, tc := range map[string]struct {
		template   NodeTemplate
		wantTaints []corev1.Taint
		wantPods   string
	}{
		"taints and capacity left out": {template: NodeTemplate{}, wantTaints: kwok, wantPods: "110"},
		"an empty taints list":         {template: NodeTemplate{Taints: []corev1.Taint{}}, wantTaints: []corev1.Taint{}, wantPods: "110"},
		"taints and capacity set": {
			template:   NodeTemplate{Taints: dedicated, Capacity: corev1.ResourceList{corev1.ResourcePods: resource.MustParse("250")}},
			wantTaints: dedicated,
			wantPods:   "250",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			inventory := provisionedInventory()
			inventory.Spec.RackGroups[0].Node.Template = &tc.template

			template := storedInventory(t, server, inventory).Spec.RackGroups[0].Node.Template
			require.Equal(t, tc.wantTaints, template.Taints)
			pods := template.Capacity[corev1.ResourcePods]
			require.Equal(t, tc.wantPods, pods.String())
		})
	}
}

// The KWOK provisioner gives a group without a template the Nodes that the API
// server's defaults make of an empty one.
func TestTemplateWithDefaultsMatchesTheCRD(t *testing.T) {
	t.Parallel()
	server := newCRDAPIServer(t, inventoryCRDFile)

	inventory := provisionedInventory()
	inventory.Spec.RackGroups[0].Node.Template = &NodeTemplate{}
	stored := storedInventory(t, server, inventory).Spec.RackGroups[0].Node.Template

	want := new(RackGroupNode).TemplateWithDefaults()
	require.Equal(t, templateFields(t, &want), templateFields(t, stored))
}

func TestSGPUInventoryCRDNodeSourceRules(t *testing.T) {
	t.Parallel()
	server := newCRDAPIServer(t, inventoryCRDFile)
	const (
		mokkaOnCPU         = "node source Mokka requires node type KWOK"
		templateNeedsMokka = "node template is allowed only with node source Mokka"
		reservedLabel      = "node template labels cannot use keys under mokka.nvidia.com/, nvidia.com/ or feature.node.kubernetes.io/"
		placementLabel     = "node template labels cannot set a label that placement selects"
		matchLabelsOnly    = "a rack group with node source Mokka selects its Nodes by matchLabels only"
		cpuOrMemory        = "node template capacity cannot set cpu or memory"
		gpuCapacity        = "node template capacity cannot set nvidia.com/ resources"
		pods               = "node template capacity must set pods to a whole number of at least 1"
		taintEffect        = "node template taints must have the effect NoSchedule, PreferNoSchedule or NoExecute"
		nodeNameTooLong    = "the inventory name and the ID of a rack group with node source Mokka have at most 56 characters together"
		external           = NodeSourceExternal
	)

	for name, tc := range map[string]struct {
		mutate func(inventory *SGPUInventory, group *RackGroup)
		err    string // empty when the API server accepts the inventory
	}{
		"as MEP-0008 shows it":   {mutate: func(*SGPUInventory, *RackGroup) {}},
		"Mokka without template": {mutate: func(_ *SGPUInventory, g *RackGroup) { g.Node.Template = nil }},
		"Mokka on CPU Nodes":     {mutate: func(_ *SGPUInventory, g *RackGroup) { g.Node.Type = NodeTypeCPU }, err: mokkaOnCPU},
		"template for external Nodes": {
			mutate: func(_ *SGPUInventory, g *RackGroup) { g.Node.Source = external },
			err:    templateNeedsMokka,
		},
		"label under mokka.nvidia.com/": {
			mutate: func(_ *SGPUInventory, g *RackGroup) { g.Node.Template.Labels["mokka.nvidia.com/pool"] = "scale" },
			err:    reservedLabel,
		},
		"label under nvidia.com/": {
			mutate: func(_ *SGPUInventory, g *RackGroup) { g.Node.Template.Labels["nvidia.com/gpu.product"] = "A100" },
			err:    reservedLabel,
		},
		"label under feature.node.kubernetes.io/": {
			mutate: func(_ *SGPUInventory, g *RackGroup) {
				g.Node.Template.Labels["feature.node.kubernetes.io/pci-10de.present"] = "true"
			},
			err: reservedLabel,
		},
		"label that placement selects": {
			mutate: func(_ *SGPUInventory, g *RackGroup) {
				g.Node.Template.Labels["run.ai/simulated-gpu-node-pool"] = "scale"
			},
			err: placementLabel,
		},
		"placement by expression": {
			mutate: func(_ *SGPUInventory, g *RackGroup) { g.Placement.NodeSelector.MatchExpressions = poolExists() },
			err:    matchLabelsOnly,
		},
		"external Nodes placed by expression": {
			mutate: func(_ *SGPUInventory, g *RackGroup) {
				g.Node.Source, g.Node.Template = external, nil
				g.Placement.NodeSelector.MatchExpressions = poolExists()
			},
		},
		"cpu capacity": {
			mutate: func(_ *SGPUInventory, g *RackGroup) {
				g.Node.Template.Capacity[corev1.ResourceCPU] = resource.MustParse("8")
			},
			err: cpuOrMemory,
		},
		"memory capacity": {
			mutate: func(_ *SGPUInventory, g *RackGroup) {
				g.Node.Template.Capacity[corev1.ResourceMemory] = resource.MustParse("64Gi")
			},
			err: cpuOrMemory,
		},
		"GPU capacity": {
			mutate: func(_ *SGPUInventory, g *RackGroup) {
				g.Node.Template.Capacity["nvidia.com/gpu"] = resource.MustParse("4")
			},
			err: gpuCapacity,
		},
		"capacity without pods": {
			mutate: func(_ *SGPUInventory, g *RackGroup) { delete(g.Node.Template.Capacity, corev1.ResourcePods) },
			err:    pods,
		},
		"no pods":             {mutate: setPods("0"), err: pods},
		"a fraction of a pod": {mutate: setPods("500m"), err: pods},
		// Kubernetes 1.28 has no quantity() in CEL, so pods must be written out.
		"pods in thousands": {mutate: setPods("1k"), err: pods},
		"one pod":           {mutate: setPods("1")},
		"every taint effect of a Node": {
			mutate: func(_ *SGPUInventory, g *RackGroup) {
				g.Node.Template.Taints = []corev1.Taint{
					{Key: "a", Effect: corev1.TaintEffectNoSchedule},
					{Key: "b", Effect: corev1.TaintEffectPreferNoSchedule},
					{Key: "c", Effect: corev1.TaintEffectNoExecute},
				}
			},
		},
		"misspelled taint effect": {mutate: setTaintEffect("NoSchedul"), err: taintEffect},
		"empty taint effect":      {mutate: setTaintEffect(""), err: taintEffect},
		// Without a bound, the effect rule exceeds the CEL cost budget.
		"65 taints": {
			mutate: func(_ *SGPUInventory, g *RackGroup) {
				for i := range 65 {
					g.Node.Template.Taints = append(g.Node.Template.Taints,
						corev1.Taint{Key: fmt.Sprintf("t%d", i), Effect: corev1.TaintEffectNoSchedule})
				}
			},
			err: "must have at most 64 items",
		},
		// A Node's name is <inventory>-<group ID>-<5 random characters>.
		"Node names of 63 characters": {
			mutate: func(i *SGPUInventory, g *RackGroup) { i.Name, g.ID = strings.Repeat("i", 28), strings.Repeat("g", 28) },
		},
		"Node names of 64 characters": {
			mutate: func(i *SGPUInventory, g *RackGroup) { i.Name, g.ID = strings.Repeat("i", 29), strings.Repeat("g", 28) },
			err:    nodeNameTooLong,
		},
		"long names for external Nodes": {
			mutate: func(i *SGPUInventory, g *RackGroup) {
				i.Name, g.ID = strings.Repeat("i", 29), strings.Repeat("g", 28)
				g.Node.Source, g.Node.Template = external, nil
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			inventory := provisionedInventory()
			tc.mutate(inventory, &inventory.Spec.RackGroups[0])

			_, err := server.create(t, inventory)
			if tc.err == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.err)
		})
	}
}

// The KWOK provisioner puts these labels on its Nodes last, so they replace
// placement and template labels with the same key. In a template such a label
// would have no effect, and in a placement it would stop the group from
// binding its own Nodes.
func TestSGPUInventoryCRDKeepsTheKWOKProvisionersLabels(t *testing.T) {
	t.Parallel()
	server := newCRDAPIServer(t, inventoryCRDFile)
	const (
		setsProvisionerLabel    = "node template labels cannot set app.kubernetes.io/managed-by, kubernetes.io/hostname, kubernetes.io/os, kubernetes.io/arch, beta.kubernetes.io/os or beta.kubernetes.io/arch, which the KWOK provisioner sets"
		reservedLabel           = "node template labels cannot use keys under mokka.nvidia.com/, nvidia.com/ or feature.node.kubernetes.io/"
		selectsProvisionerLabel = "a rack group with node source Mokka cannot select app.kubernetes.io/managed-by, kubernetes.io/hostname, kubernetes.io/os, kubernetes.io/arch, beta.kubernetes.io/os, beta.kubernetes.io/arch, mokka.nvidia.com/inventory, mokka.nvidia.com/rack-group, mokka.nvidia.com/sgpu-node or nvidia.com/gpu.deploy.operands, which the KWOK provisioner sets"
		selectsNodeType         = "use node.type instead of selecting mokka.nvidia.com/node-type"
	)

	for key, refusal := range map[string]struct{ template, placement string }{
		"app.kubernetes.io/managed-by":   {template: setsProvisionerLabel, placement: selectsProvisionerLabel},
		"kubernetes.io/hostname":         {template: setsProvisionerLabel, placement: selectsProvisionerLabel},
		"kubernetes.io/os":               {template: setsProvisionerLabel, placement: selectsProvisionerLabel},
		"kubernetes.io/arch":             {template: setsProvisionerLabel, placement: selectsProvisionerLabel},
		"beta.kubernetes.io/os":          {template: setsProvisionerLabel, placement: selectsProvisionerLabel},
		"beta.kubernetes.io/arch":        {template: setsProvisionerLabel, placement: selectsProvisionerLabel},
		"mokka.nvidia.com/inventory":     {template: reservedLabel, placement: selectsProvisionerLabel},
		"mokka.nvidia.com/rack-group":    {template: reservedLabel, placement: selectsProvisionerLabel},
		"mokka.nvidia.com/sgpu-node":     {template: reservedLabel, placement: selectsProvisionerLabel},
		"mokka.nvidia.com/node-type":     {template: reservedLabel, placement: selectsNodeType},
		"nvidia.com/gpu.deploy.operands": {template: reservedLabel, placement: selectsProvisionerLabel},
	} {
		t.Run(key, func(t *testing.T) {
			t.Parallel()

			templated := provisionedInventory()
			templated.Spec.RackGroups[0].Node.Template.Labels[key] = "x"
			_, err := server.create(t, templated)
			require.ErrorContains(t, err, refusal.template)

			placed := provisionedInventory()
			placed.Spec.RackGroups[0].Placement.NodeSelector.MatchLabels[key] = "x"
			_, err = server.create(t, placed)
			require.ErrorContains(t, err, refusal.placement)

			// An External group chooses among Nodes that others label.
			external := provisionedInventory()
			group := &external.Spec.RackGroups[0]
			group.Node.Source, group.Node.Template = NodeSourceExternal, nil
			group.Placement.NodeSelector.MatchLabels[key] = "x"
			_, err = server.create(t, external)
			if refusal.placement == selectsNodeType {
				require.ErrorContains(t, err, selectsNodeType)
				return
			}
			require.NoError(t, err)
		})
	}
}

// TestSGPUInventoryCRDNodeTemplatePodsAsInteger covers pods written as a YAML
// integer, which reaches the API server as a number rather than a string.
func TestSGPUInventoryCRDNodeTemplatePodsAsInteger(t *testing.T) {
	t.Parallel()
	server := newCRDAPIServer(t, inventoryCRDFile)

	for pods, valid := range map[int64]bool{250: true, 0: false} {
		raw := toUnstructured(t, provisionedInventory())
		group := raw["spec"].(map[string]any)["rackGroups"].([]any)[0].(map[string]any)
		group["node"].(map[string]any)["template"].(map[string]any)["capacity"] = map[string]any{"pods": pods}

		_, err := server.admit(t, raw, nil)
		if valid {
			require.NoError(t, err, "pods: %d", pods)
			continue
		}
		require.ErrorContains(t, err, "node template capacity must set pods to a whole number of at least 1", "pods: %d", pods)
	}
}

func TestSGPUInventoryCRDNodeSourceIsImmutable(t *testing.T) {
	t.Parallel()
	server := newCRDAPIServer(t, inventoryCRDFile)

	provisioned := provisionedInventory()
	external := provisionedInventory()
	external.Spec.RackGroups[0].Node.Source = NodeSourceExternal
	external.Spec.RackGroups[0].Node.Template = nil

	_, err := server.update(t, external, provisioned)
	require.ErrorContains(t, err, "node source is immutable")
	_, err = server.update(t, provisioned, external)
	require.ErrorContains(t, err, "node source is immutable")

	retemplated := provisionedInventory()
	retemplated.Spec.RackGroups[0].Node.Template.Labels["topology.kubernetes.io/zone"] = "zone-b"
	_, err = server.update(t, provisioned, retemplated)
	require.NoError(t, err)

	// A group added in front takes the first position but keeps its own
	// source: the rule compares groups with the same ID.
	grown := provisionedInventory()
	cpu := RackGroup{ID: "training", Count: 1, ProfileRef: ProfileReference{Name: "gb300-nvl72"}}
	grown.Spec.RackGroups = append([]RackGroup{cpu}, grown.Spec.RackGroups...)
	_, err = server.update(t, provisioned, grown)
	require.NoError(t, err)
}

// provisionedInventory returns MEP-0008's example of a KWOK rack group whose
// Nodes the KWOK provisioner creates.
func provisionedInventory() *SGPUInventory {
	return &SGPUInventory{
		Name: "load-test",
		Spec: SGPUInventorySpec{RackGroups: []RackGroup{{
			ID:         "scale",
			Count:      100,
			ProfileRef: ProfileReference{Name: "gb300-nvl72"},
			Node: RackGroupNode{
				Type:   NodeTypeKWOK,
				Source: NodeSourceMokka,
				Template: &NodeTemplate{
					Labels: map[string]string{"topology.kubernetes.io/zone": "zone-a"},
					Capacity: corev1.ResourceList{
						corev1.ResourcePods:             resource.MustParse("250"),
						corev1.ResourceEphemeralStorage: resource.MustParse("1Ti"),
					},
				},
			},
			Placement: &RackPlacement{NodeSelector: &RackNodeSelector{
				MatchLabels: map[string]string{"run.ai/simulated-gpu-node-pool": "scale"},
			}},
		}}},
	}
}

func setPods(pods string) func(*SGPUInventory, *RackGroup) {
	return func(_ *SGPUInventory, g *RackGroup) {
		g.Node.Template.Capacity[corev1.ResourcePods] = resource.MustParse(pods)
	}
}

func setTaintEffect(effect corev1.TaintEffect) func(*SGPUInventory, *RackGroup) {
	return func(_ *SGPUInventory, g *RackGroup) {
		g.Node.Template.Taints = []corev1.Taint{{Key: "dedicated", Effect: effect}}
	}
}

func poolExists() []metav1.LabelSelectorRequirement {
	return []metav1.LabelSelectorRequirement{{Key: "pool", Operator: metav1.LabelSelectorOpExists}}
}

// storedInventory returns inventory as the API server would store it.
func storedInventory(t *testing.T, server *crdAPIServer, inventory *SGPUInventory) *SGPUInventory {
	t.Helper()

	raw, err := server.create(t, inventory)
	require.NoError(t, err)
	var stored SGPUInventory
	require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(raw, &stored))
	return &stored
}

// templateFields returns template as JSON values, which compare quantities by
// value rather than by how they were built.
func templateFields(t *testing.T, template *NodeTemplate) map[string]any {
	t.Helper()

	fields, err := runtime.DefaultUnstructuredConverter.ToUnstructured(template)
	require.NoError(t, err)
	return fields
}

func loadSGPUInventoryCRD(t *testing.T) *apixv1.CustomResourceDefinition {
	t.Helper()

	path := filepath.Join("..", "..", "deployments", "mokka-crds", "helm", "mokka-crds", "templates", inventoryCRDFile)
	data, err := os.ReadFile(path)
	require.NoError(t, err)

	var crd apixv1.CustomResourceDefinition
	require.NoError(t, yaml.Unmarshal(data, &crd))
	return &crd
}
