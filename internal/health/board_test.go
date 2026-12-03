// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package health

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBoardMergeOverridesAndNeverFlipsOK(t *testing.T) {
	t.Parallel()
	b := NewBoard()

	empty := Probe{OK: true}
	b.Merge(&empty)
	require.Equal(t, Probe{OK: true}, empty, "an empty board adds nothing")

	b.Set("netdev", Probe{Reason: "1 of 2 network ports not created"})
	b.Set("lldp", Probe{OK: true, Reason: "off: no port has a switch"})
	b.Set("netdev", Probe{Reason: "2 of 2 network ports not created"})

	up := Probe{OK: true, Components: map[string]Probe{"netdev": {OK: true}, "gpudriver": {OK: true}}}
	b.Merge(&up)
	require.True(t, up.OK, "a degraded entry never fails the probe")
	require.Equal(t, map[string]Probe{
		"netdev":    {Reason: "2 of 2 network ports not created"},
		"lldp":      {OK: true, Reason: "off: no port has a switch"},
		"gpudriver": {OK: true},
	}, up.Components)

	down := Probe{}
	b.Merge(&down)
	require.False(t, down.OK, "an OK entry never passes a failing probe")
	require.Len(t, down.Components, 2)

	b.Remove("lldp")
	b.Remove("absent")
	gone := Probe{OK: true}
	b.Merge(&gone)
	require.Equal(t, map[string]Probe{"netdev": {Reason: "2 of 2 network ports not created"}}, gone.Components)
}
