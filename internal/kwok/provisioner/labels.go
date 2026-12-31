// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package provisioner

import (
	"maps"
	"slices"
	"strings"
)

// TemplateLabelsAnnotation lists the keys of the labels that a Node has from its
// rack group's template, separated by commas. It is how the provisioner knows
// which labels to remove from the Node once they leave the template, and which
// ones others have put there.
const TemplateLabelsAnnotation = "mokka.nvidia.com/labels-from-template"

// joinLabelKeys returns the TemplateLabelsAnnotation of a Node that has the
// labels of template.
func joinLabelKeys(template map[string]string) string {
	return strings.Join(slices.Sorted(maps.Keys(template)), ",")
}
