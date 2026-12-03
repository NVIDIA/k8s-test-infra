//go:build e2e

// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package pod

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"
)

// The capped grace period is the one rendered property the e2e run cannot check
// for itself, so it is tested explicitly here. Most other properties fail
// loudly: a wrong image or command breaks the spec that uses it, and an unquoted
// annotation value is rejected by the API server. An uncapped grace period keeps
// the suite green and merely makes it slower, blocking each `kubectl delete` for
// the 30s default. Asserted on the rendered value rather than the constant, so
// neither dropping the field from the template nor raising the default can pass.
func TestRenderCapsGracePeriod(t *testing.T) {
	manifest := Spec{Name: "probe", Image: "debian:bookworm-slim"}.Render()

	var rendered corev1.Pod
	require.NoError(t, yaml.UnmarshalStrict(manifest, &rendered), "manifest:\n%s", manifest)

	require.NotNil(t, rendered.Spec.TerminationGracePeriodSeconds,
		"no terminationGracePeriodSeconds means the API server applies its 30s default")
	require.LessOrEqual(t, *rendered.Spec.TerminationGracePeriodSeconds, int64(1),
		"a grace period above 1s puts pod teardown back on the suite's critical path")
}

// Privileged is opt-in: an unprivileged spec must not carry a security context,
// which would override what the runtime applies by default.
func TestRenderPrivileged(t *testing.T) {
	for _, privileged := range []bool{false, true} {
		manifest := Spec{Name: "probe", Image: "debian:bookworm-slim", Privileged: privileged}.Render()

		var rendered corev1.Pod
		require.NoError(t, yaml.UnmarshalStrict(manifest, &rendered), "manifest:\n%s", manifest)

		securityContext := rendered.Spec.Containers[0].SecurityContext
		if !privileged {
			require.Nil(t, securityContext)
			continue
		}
		require.NotNil(t, securityContext)
		require.NotNil(t, securityContext.Privileged)
		require.True(t, *securityContext.Privileged)
	}
}

func TestRenderGuaranteedResources(t *testing.T) {
	t.Parallel()
	manifest := Spec{Name: "numa-probe", Image: "debian:bookworm-slim", CPU: "1", Memory: "64Mi", GPUs: 1}.Render()
	var rendered corev1.Pod
	require.NoError(t, yaml.UnmarshalStrict(manifest, &rendered))
	resources := rendered.Spec.Containers[0].Resources
	require.Equal(t, "1", resources.Requests.Cpu().String())
	require.Equal(t, "64Mi", resources.Requests.Memory().String())
	require.Equal(t, resources.Requests.Cpu().String(), resources.Limits.Cpu().String())
	require.Equal(t, resources.Requests.Memory().String(), resources.Limits.Memory().String())
	gpu := resources.Limits["nvidia.com/gpu"]
	require.Equal(t, "1", gpu.String())
}

// A read-only host path pairs a hostPath volume with a read-only mount at the
// same path, which is what the NRI plugin's node-daemon rule looks for.
func TestRenderReadOnlyHostPaths(t *testing.T) {
	t.Parallel()
	manifest := Spec{Name: "daemon", Image: "debian:bookworm-slim", ReadOnlyHostPaths: []string{"/sys"}}.Render()
	var rendered corev1.Pod
	require.NoError(t, yaml.UnmarshalStrict(manifest, &rendered), "manifest:\n%s", manifest)

	require.Len(t, rendered.Spec.Volumes, 1)
	volume := rendered.Spec.Volumes[0]
	require.NotNil(t, volume.HostPath)
	require.Equal(t, "/sys", volume.HostPath.Path)
	require.Equal(t, []corev1.VolumeMount{{Name: volume.Name, MountPath: "/sys", ReadOnly: true}},
		rendered.Spec.Containers[0].VolumeMounts)
}
