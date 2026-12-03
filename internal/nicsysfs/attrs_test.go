// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package nicsysfs

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	nicstate "github.com/NVIDIA/k8s-test-infra/internal/nic/state"
)

// A port's rate and a netdev's speed are its width times the lane rate the
// declaration accepts, fractional rates included, as the kernel reports them.
func TestRateAndSpeedFollowTheLaneRate(t *testing.T) {
	for _, tc := range []struct {
		width     int32
		speed     v1alpha1.LaneSpeed
		rate      string
		netdevMbs string
	}{
		{1, "SDR", "2.5 Gb/sec (1X SDR)", "2500"},
		{4, "SDR", "10 Gb/sec (4X SDR)", "10000"},
		{4, "FDR10", "40 Gb/sec (4X FDR10)", "40000"},
		{4, "NDR", "400 Gb/sec (4X NDR)", "400000"},
	} {
		dev := &nicstate.RDMADevice{Ports: []nicstate.Port{{Number: 1, Width: tc.width, LaneSpeed: tc.speed}}}
		require.Equal(t, tc.rate, valueOf(t, rdmaFiles(dev), "ports/1/rate"))
		nd := &nicstate.Netdev{Width: tc.width, LaneSpeed: tc.speed}
		require.Equal(t, tc.netdevMbs, valueOf(t, netdevFiles(nd), "speed"))
	}
}

func valueOf(t *testing.T, files []file, rel string) string {
	t.Helper()
	for _, f := range files {
		if f.rel == rel {
			return f.value
		}
	}
	require.Failf(t, "no file", "%s", rel)
	return ""
}
