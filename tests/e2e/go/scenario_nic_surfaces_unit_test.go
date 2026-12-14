//go:build e2e

// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTapPortProblems(t *testing.T) {
	t.Parallel()
	require.Empty(t, tapPortProblems("enp3s0f0np0 up tun-type-tap\nenP22p1s0f0np0 up tun-type-tap\n", 2))
	require.Equal(t, []string{"not a tap with operstate up: enp3s0f0np0 up"},
		tapPortProblems("enp3s0f0np0 up \nenP22p1s0f0np0 up tun-type-tap\n", 2), "a veth has no tun type")
	require.Equal(t, []string{"not a tap with operstate up: enp3s0f0np0 unknown tun-type-tap"},
		tapPortProblems("enp3s0f0np0 unknown tun-type-tap\n", 1))
	require.Equal(t, []string{`1 links with Mokka's alias, want 2: "enp3s0f0np0 up tun-type-tap\n"`},
		tapPortProblems("enp3s0f0np0 up tun-type-tap\n", 2))
	require.Equal(t, []string{`0 links with Mokka's alias, want 2: ""`}, tapPortProblems("", 2))
	require.NotEmpty(t, tapPortProblems("enp3s0f0np0 up tun-type-tap\nenP22p1s0f0np0 up tun-type-tap\n", 1),
		"more links with Mokka's alias than declared ports")
}
