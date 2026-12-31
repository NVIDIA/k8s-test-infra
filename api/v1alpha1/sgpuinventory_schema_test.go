// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package v1alpha1

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	apixv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"
)

const inventoryCRDFile = "mokka.nvidia.com_sgpuinventories.yaml"

func TestSGPUInventoryCRDRackGroupFields(t *testing.T) {
	t.Parallel()

	schema := loadSGPUInventoryCRD(t).Spec.Versions[0].Schema.OpenAPIV3Schema
	for _, section := range []string{"spec", "status"} {
		groups := schemaProperty(t, schemaProperty(t, schema, section), "rackGroups")
		require.Equal(t, []string{"name"}, groups.XListMapKeys, section)
		require.NotNil(t, groups.Items, section)
		group := groups.Items.Schema
		require.NotNil(t, group, section)
		require.Contains(t, group.Required, "name", section)
		require.NotContains(t, group.Properties, "id", section)
	}

	group := schemaProperty(t, schemaProperty(t, schema, "spec"), "rackGroups").Items.Schema
	require.Contains(t, group.Required, "racks")
	require.NotContains(t, group.Properties, "count")
	racks := schemaProperty(t, group, "racks")
	require.NotNil(t, racks.Minimum)
	require.NotNil(t, racks.Maximum)
	require.InDelta(t, 1, *racks.Minimum, 0)
	require.InDelta(t, 100_000, *racks.Maximum, 0)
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

func loadSGPUInventoryCRD(t *testing.T) *apixv1.CustomResourceDefinition {
	t.Helper()

	path := filepath.Join("..", "..", "deployments", "mokka-crds", "helm", "mokka-crds", "templates", inventoryCRDFile)
	data, err := os.ReadFile(path)
	require.NoError(t, err)

	var crd apixv1.CustomResourceDefinition
	require.NoError(t, yaml.Unmarshal(data, &crd))
	return &crd
}
