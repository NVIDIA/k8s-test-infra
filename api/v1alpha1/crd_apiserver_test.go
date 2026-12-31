// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package v1alpha1

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apixv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	structuralschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel/model"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/defaulting"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/listtype"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/apimachinery/pkg/util/version"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"k8s.io/apiserver/pkg/cel/environment"
)

// crdAPIServer stores objects of one generated CRD as the API server does: it
// applies the schema's defaults, then checks the result against the OpenAPI
// schema and list types and, once those accept it, the CEL rules, transition
// rules included.
type crdAPIServer struct {
	structural *structuralschema.Structural
	schema     validation.SchemaValidator
	rules      *cel.Validator
}

func newCRDAPIServer(t *testing.T, file string) *crdAPIServer {
	t.Helper()

	schema := internalSchema(t, loadCRD(t, file))
	structural, err := structuralschema.NewStructural(schema)
	require.NoError(t, err)
	schemaValidator, _, err := validation.NewSchemaValidator(schema)
	require.NoError(t, err)

	return &crdAPIServer{
		structural: structural,
		schema:     schemaValidator,
		rules:      cel.NewValidator(structural, true, celconfig.PerCallLimit),
	}
}

// create returns obj as the API server would store it, or why it refuses it.
func (s *crdAPIServer) create(t *testing.T, obj runtime.Object) (map[string]any, error) {
	t.Helper()
	return s.admit(t, toUnstructured(t, obj), nil)
}

// update returns obj as the API server would store it in place of old, or why
// it refuses the change.
func (s *crdAPIServer) update(t *testing.T, old, obj runtime.Object) (map[string]any, error) {
	t.Helper()

	stored := toUnstructured(t, old)
	defaulting.Default(stored, s.structural)
	return s.admit(t, toUnstructured(t, obj), stored)
}

func (s *crdAPIServer) admit(t *testing.T, obj, old map[string]any) (map[string]any, error) {
	t.Helper()

	defaulting.Default(obj, s.structural)
	errs := validation.ValidateCustomResource(nil, obj, s.schema)
	errs = append(errs, listtype.ValidateListSetsAndMaps(nil, s.structural, obj)...)
	if len(errs) == 0 && s.rules != nil {
		ruleErrs, _ := s.rules.Validate(t.Context(), nil, s.structural, obj, old, celconfig.RuntimeCELCostBudget)
		errs = append(errs, ruleErrs...)
	}
	return obj, errs.ToAggregate()
}

// toUnstructured renders obj as a typed client sends it.
func toUnstructured(t *testing.T, obj runtime.Object) map[string]any {
	t.Helper()

	u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	require.NoError(t, err)
	return u
}

func internalSchema(t *testing.T, crd *apixv1.CustomResourceDefinition) *apiextensions.JSONSchemaProps {
	t.Helper()

	var schema apiextensions.JSONSchemaProps
	require.NoError(t, apixv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(
		crd.Spec.Versions[0].Schema.OpenAPIV3Schema, &schema, nil))
	return &schema
}

// TestCRDsInstallOnTheOldestSupportedKubernetes checks what the API server
// checks when it creates a CRD, beyond the objects it later stores: every
// default passes the schema and its CEL rules, without the defaults below it,
// and every rule compiles in the environment that Kubernetes 1.28, the charts'
// kubeVersion floor, gives a new rule. That is its 1.27 environment, without
// quantity(), optional fields or sets, built here from this module's CEL
// libraries. It can't check the limits on the cost of the rules, which Kubernetes
// 1.28 estimates differently: make helm-crds-install-test does.
func TestCRDsInstallOnTheOldestSupportedKubernetes(t *testing.T) {
	t.Parallel()

	oldest := environment.MustBaseEnvSet(version.MajorMinor(1, 27))
	for _, file := range crdFiles(t) {
		t.Run(file, func(t *testing.T) {
			t.Parallel()

			structural, err := structuralschema.NewStructural(internalSchema(t, loadCRD(t, file)))
			require.NoError(t, err)

			errs, err := defaulting.ValidateDefaults(t.Context(), field.NewPath("openAPIV3Schema"), structural, true, true)
			require.NoError(t, err)
			require.Empty(t, errs)

			forEachSchema(structural, true, func(s *structuralschema.Structural, isResourceRoot bool) {
				results, err := cel.Compile(s, model.SchemaDeclType(s, isResourceRoot), celconfig.PerCallLimit, oldest, cel.NewExpressionsEnvLoader())
				require.NoError(t, err)
				for i, result := range results {
					require.Nil(t, result.Error, "rule %q", s.XValidations[i].Rule)
				}
			})
		})
	}
}

// Typed clients read quantities with Go's parser. One object with a quantity that
// it can't read would keep them from listing any object of that kind.
func TestCRDsAdmitOnlyQuantitiesThatGoCanRead(t *testing.T) {
	t.Parallel()

	var patterns []string
	for _, file := range crdFiles(t) {
		structural, err := structuralschema.NewStructural(internalSchema(t, loadCRD(t, file)))
		require.NoError(t, err)
		forEachSchema(structural, true, func(s *structuralschema.Structural, _ bool) {
			if s.XIntOrString && s.ValueValidation.Pattern != "" {
				patterns = append(patterns, s.ValueValidation.Pattern)
			}
		})
	}
	require.NotEmpty(t, patterns)

	for _, pattern := range patterns {
		for _, quantity := range []string{"0", "250", "+1", "-1", "1.", ".5", "1.5Gi", "1Ti", "500m", "100n", "1k", "1e3", "1E+3", "1e-3"} {
			_, err := resource.ParseQuantity(quantity)
			require.NoError(t, err, quantity)
			require.Regexp(t, pattern, quantity)
		}
		for _, quantity := range []string{"1e1.5", "1e.5", "1E1.", "1e99999999999999999999"} {
			_, err := resource.ParseQuantity(quantity)
			require.Error(t, err, quantity)
			require.NotRegexp(t, pattern, quantity)
		}
		require.NotRegexp(t, pattern, "1e-99999999", "Go can read it, but needs tens of seconds")
	}
}

// crdFiles returns the file names of all generated CRDs.
func crdFiles(t *testing.T) []string {
	t.Helper()

	files, err := filepath.Glob(filepath.Join("..", "..", "deployments", "mokka-crds", "helm", "mokka-crds", "templates", "mokka.nvidia.com_*.yaml"))
	require.NoError(t, err)
	require.NotEmpty(t, files)

	for i, file := range files {
		files[i] = filepath.Base(file)
	}
	return files
}

// forEachSchema calls visit for s and for every schema below it.
func forEachSchema(s *structuralschema.Structural, isResourceRoot bool, visit func(*structuralschema.Structural, bool)) {
	visit(s, isResourceRoot)
	for _, property := range s.Properties {
		forEachSchema(&property, property.XEmbeddedResource, visit)
	}
	if s.Items != nil {
		forEachSchema(s.Items, s.Items.XEmbeddedResource, visit)
	}
	if s.AdditionalProperties != nil && s.AdditionalProperties.Structural != nil {
		forEachSchema(s.AdditionalProperties.Structural, s.AdditionalProperties.Structural.XEmbeddedResource, visit)
	}
}
