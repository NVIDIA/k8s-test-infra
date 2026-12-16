// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package rackstate_test

import (
	"cmp"
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	mokkav1alpha1 "github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/rackstate"
)

func TestRackFieldsDoNotHideTheProfilesRackShape(t *testing.T) {
	t.Parallel()

	shape := jsonNames(reflect.TypeFor[mokkav1alpha1.SGPURackShape]())

	for name := range jsonNames(reflect.TypeFor[rackstate.Rack]()) {
		require.NotContains(t, shape, name,
			"encoding/json drops a field of the embedded rack shape when a Rack field has the same JSON name")
	}
}

// jsonNames returns the JSON names of a struct type's own fields, without the
// fields of the structs it embeds.
func jsonNames(typ reflect.Type) map[string]bool {
	names := make(map[string]bool)

	for field := range typ.Fields() {
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if !field.IsExported() || name == "-" || field.Anonymous && name == "" {
			continue
		}
		names[cmp.Or(name, field.Name)] = true
	}

	return names
}
