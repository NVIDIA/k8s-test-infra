// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package dataplane

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"go.uber.org/zap"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"
)

// Features selects GPU publishing and optional Kubernetes APIs.
type Features struct {
	GPUPublishing, GPUDriver             string
	ComputeDomains, NodeResourceTopology bool
}

func (f Features) validate() error {
	if f.GPUPublishing != "DevicePlugin" && f.GPUPublishing != "DRA" {
		return errors.New("expected DevicePlugin or DRA for --gpu-publishing")
	}
	if len(validation.IsDNS1123Subdomain(f.GPUDriver)) != 0 || len(f.GPUDriver) > 63 {
		return errors.New("expected a DNS subdomain of at most 63 characters for --gpu-driver")
	}
	return nil
}

type requiredAPI struct {
	version   string
	resources []string
}

func (f Features) requiredAPIs() []requiredAPI {
	var apis []requiredAPI
	if f.GPUPublishing == "DRA" || f.ComputeDomains {
		resources := []string{"resourceslices", "resourceclaims"}
		if f.GPUPublishing == "DRA" {
			resources = append(resources, "deviceclasses")
		}
		apis = append(apis, requiredAPI{"resource.k8s.io/v1", resources})
	}
	if f.ComputeDomains {
		apis = append(apis, requiredAPI{"resource.nvidia.com/v1beta1", []string{"computedomains", "computedomaincliques"}})
	}
	if f.NodeResourceTopology {
		apis = append(apis, requiredAPI{"topology.node.k8s.io/v1alpha2", []string{"noderesourcetopologies"}})
	}
	return apis
}

func (f Features) checkAPIs(ctx context.Context, kube kubernetes.Interface) error {
	for _, api := range f.requiredAPIs() {
		list, err := kube.Discovery().ServerResourcesForGroupVersion(api.version)
		if err != nil {
			return fmt.Errorf("discover %s: %w", api.version, err)
		}
		for _, name := range api.resources {
			if !slices.ContainsFunc(list.APIResources, func(r metav1.APIResource) bool { return r.Name == name }) {
				return fmt.Errorf("cluster does not serve %s/%s", api.version, name)
			}
		}
	}
	if f.GPUPublishing == "DRA" {
		class, err := kube.ResourceV1().DeviceClasses().Get(ctx, f.GPUDriver, metav1.GetOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("read GPU DeviceClass %s: %w", f.GPUDriver, err)
		}
		if apierrors.IsNotFound(err) || ptr.Deref(class.Spec.ExtendedResourceName, "") != gpuResource {
			zap.L().Warn("GPU DeviceClass is missing or does not advertise nvidia.com/gpu; Pods requesting the extended resource cannot use these Nodes", zap.String("deviceClass", f.GPUDriver))
		}
	}
	return nil
}

func (f Features) waitForAPIs(ctx context.Context, kube kubernetes.Interface, interval time.Duration, report func(string)) bool {
	var lastError string
	err := wait.PollUntilContextCancel(ctx, interval, true, func(ctx context.Context) (bool, error) {
		err := f.checkAPIs(ctx, kube)
		if err == nil {
			report("")
			return true, nil
		}
		if ctx.Err() == nil && err.Error() != lastError {
			report(err.Error())
			zap.L().Warn("Waiting for KWOK data plane APIs", zap.Error(err))
			lastError = err.Error()
		}
		return false, nil
	})
	return err == nil
}
