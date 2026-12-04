// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"testing"
	"time"
)

// SetRackStateReadTimeout shortens how long a rack state request's body may
// take, until the test ends. A test that calls it must not run in parallel.
func SetRackStateReadTimeout(t *testing.T, timeout time.Duration) {
	t.Helper()
	previous := rackStateReadTimeout
	rackStateReadTimeout = timeout
	t.Cleanup(func() { rackStateReadTimeout = previous })
}
