// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package inventory

import (
	"maps"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	apimachineryvalidation "k8s.io/apimachinery/pkg/api/validation"
	metav1validation "k8s.io/apimachinery/pkg/apis/meta/v1/validation"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"

	mokkav1alpha1 "github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
)

// validateNodeTemplate refuses the labels, taints and capacity that the API
// server would refuse on the Nodes the KWOK provisioner creates from template,
// and Nodes without room for a Pod. The CRD can't check them: at the oldest
// supported Kubernetes, the regular expressions exceed the CEL cost budget, and
// CEL can't read quantities. Labels and capacity are checked in key order, so
// that the message is the same on every reconcile.
func validateNodeTemplate(template *mokkav1alpha1.NodeTemplate) error {
	if template == nil {
		return nil
	}

	path := field.NewPath("node", "template")
	var errs field.ErrorList
	for _, key := range slices.Sorted(maps.Keys(template.Labels)) {
		errs = append(errs, metav1validation.ValidateLabels(
			map[string]string{key: template.Labels[key]},
			path.Child("labels").Key(key),
		)...)
	}
	errs = append(errs, validateNodeTaints(template.Taints, path.Child("taints"))...)
	for _, name := range slices.Sorted(maps.Keys(template.Capacity)) {
		errs = append(errs, validateNodeQuantity(name, template.Capacity[name], path.Child("capacity").Key(string(name)))...)
	}
	if pods, set := template.Capacity[corev1.ResourcePods]; set && pods.IsZero() {
		errs = append(errs, field.Invalid(path.Child("capacity").Key("pods"), pods.String(), "must be at least 1"))
	}

	return errs.ToAggregate()
}

// nodeTaintEffects are the taint effects that a Node accepts.
var nodeTaintEffects = []corev1.TaintEffect{
	corev1.TaintEffectNoSchedule,
	corev1.TaintEffectPreferNoSchedule,
	corev1.TaintEffectNoExecute,
}

// validateNodeTaints mirrors validateNodeTaints and validateTaintEffect in
// Kubernetes v1.37 (pkg/apis/core/validation).
func validateNodeTaints(taints []corev1.Taint, path *field.Path) field.ErrorList {
	type keyAndEffect struct {
		key    string
		effect corev1.TaintEffect
	}

	var errs field.ErrorList
	seen := make(map[keyAndEffect]bool, len(taints))
	for i, taint := range taints {
		taintPath := path.Index(i)
		errs = append(errs, metav1validation.ValidateLabelName(taint.Key, taintPath.Child("key"))...)
		if msgs := validation.IsValidLabelValue(taint.Value); len(msgs) > 0 {
			errs = append(errs, field.Invalid(taintPath.Child("value"), taint.Value, strings.Join(msgs, ";")))
		}
		switch {
		case taint.Effect == "":
			errs = append(errs, field.Required(taintPath.Child("effect"), ""))
		case !slices.Contains(nodeTaintEffects, taint.Effect):
			errs = append(errs, field.NotSupported(taintPath.Child("effect"), taint.Effect, nodeTaintEffects))
		}

		id := keyAndEffect{key: taint.Key, effect: taint.Effect}
		if seen[id] {
			duplicate := field.Duplicate(taintPath, taint.ToString())
			duplicate.Detail = "taints must be unique by key and effect pair"
			errs = append(errs, duplicate)
		}
		seen[id] = true
	}

	return errs
}

// integerResources are the resources that Kubernetes counts in whole units,
// besides extended resources.
var integerResources = sets.New(
	corev1.ResourcePods,
	corev1.ResourceQuotas,
	corev1.ResourceServices,
	corev1.ResourceReplicationControllers,
	corev1.ResourceSecrets,
	corev1.ResourceConfigMaps,
	corev1.ResourcePersistentVolumeClaims,
	corev1.ResourceServicesNodePorts,
	corev1.ResourceServicesLoadBalancers,
)

// validateNodeQuantity mirrors ValidateResourceQuantityValue in Kubernetes
// v1.37 (pkg/apis/core/validation), which checks a Node's capacity and
// allocatable, with integerResources and isExtendedResource for
// IsIntegerResourceName (pkg/apis/core/helper).
func validateNodeQuantity(name corev1.ResourceName, quantity resource.Quantity, path *field.Path) field.ErrorList {
	var errs field.ErrorList
	if quantity.Sign() < 0 {
		errs = append(errs, field.Invalid(path, quantity.String(), apimachineryvalidation.IsNegativeErrorMsg))
	}
	if (integerResources.Has(name) || isExtendedResource(name)) && quantity.MilliValue()%1000 != 0 {
		errs = append(errs, field.Invalid(path, quantity.String(), "must be an integer"))
	}

	return errs
}

// isExtendedResource mirrors IsExtendedResourceName in Kubernetes v1.37
// (pkg/apis/core/helper): a name with a domain other than kubernetes.io/ that
// stays a qualified name with quota's requests. prefix.
func isExtendedResource(name corev1.ResourceName) bool {
	s := string(name)
	if !strings.Contains(s, "/") || strings.Contains(s, corev1.ResourceDefaultNamespacePrefix) ||
		strings.HasPrefix(s, corev1.DefaultResourceRequestsPrefix) {
		return false
	}

	return len(validation.IsQualifiedName(corev1.DefaultResourceRequestsPrefix+s)) == 0
}
