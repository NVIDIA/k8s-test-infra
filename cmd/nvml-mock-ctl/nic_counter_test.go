// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/internal/nic/faults"
	"github.com/NVIDIA/k8s-test-infra/internal/nicsysfs"
)

func counterFault(t *testing.T, root string, key faults.CounterFault) (faults.CounterFault, bool) {
	t.Helper()
	return loadFaults(t, root).Counter(key)
}

var symbolError = faults.CounterFault{Device: "mlx5_0", Port: 1, Name: "symbol_error"}

// Each action changes one thing: --value and --add the value, keeping any
// growth; --rate the growth from the current value; --clear stops the
// growth and keeps the value; --reset ends the fault.
func TestNICCounterActions(t *testing.T) {
	t.Parallel()
	root := nicRootDir(t)
	counter := func(args ...string) string {
		t.Helper()
		out, errOut, code := runNIC(t, root, append([]string{"counter", "--device", "mlx5_0", "--name", "symbol_error"}, args...)...)
		require.Equalf(t, 0, code, "%v: %s", args, errOut)
		return out
	}

	require.Equal(t, "ok: mlx5_0 port 1 counter symbol_error set to 5\n", counter("--value", "5"))
	f, ok := counterFault(t, root, symbolError)
	require.True(t, ok)
	require.Equal(t, uint64(5), f.Value)
	require.Equal(t, 2, versionOf(t, root), "a counter fault needs version 2")

	require.Equal(t, "ok: mlx5_0 port 1 counter symbol_error at 8 (+3)\n", counter("--add", "3"))

	before := time.Now()
	require.Equal(t, "ok: mlx5_0 port 1 counter symbol_error growing 1000/s from 8\n", counter("--rate", "1000"))
	f, _ = counterFault(t, root, symbolError)
	require.Equal(t, uint64(8), f.Value)
	require.InDelta(t, 1000, f.RatePerSecond, 0)
	require.False(t, f.Since.Before(before.Truncate(time.Second)))
	rateSince := f.Since

	out := counter("--add", "1")
	require.Contains(t, out, ", growing 1000/s", "--add keeps the growth")
	f, _ = counterFault(t, root, symbolError)
	require.Greater(t, f.Value, uint64(8), "--add adds to the grown value")
	require.InDelta(t, 1000, f.RatePerSecond, 0)
	require.True(t, f.Since.After(rateSince), "--add restarts the growth from the new value")

	counter("--clear")
	f, _ = counterFault(t, root, symbolError)
	require.False(t, f.Growing())
	require.GreaterOrEqual(t, f.Value, uint64(9), "--clear keeps the value")

	out = counter("--reset")
	require.Equal(t, "ok: mlx5_0 port 1 counter symbol_error reset to 0\n", out)
	require.NoFileExists(t, filepath.Join(root, faults.RelPath), "no fault left, no document")
}

// A counter only goes up: --value below the current value is refused, and
// says how to start again from 0.
func TestNICCounterNeverGoesDown(t *testing.T) {
	t.Parallel()
	root := nicRootDir(t)
	_, _, code := runNIC(t, root, "counter", "--device", "mlx5_0", "--name", "symbol_error", "--value", "10")
	require.Equal(t, 0, code)
	_, errOut, code := runNIC(t, root, "counter", "--device", "mlx5_0", "--name", "symbol_error", "--value", "9")
	require.Equal(t, exitUsage, code)
	require.Contains(t, errOut, "a counter only goes up")
	require.Contains(t, errOut, "--reset")
	f, _ := counterFault(t, root, symbolError)
	require.Equal(t, uint64(10), f.Value)

	// Without a fault, the current value is what the node shows, such as
	// the carrier changes a port fault counted.
	require.NoError(t, nicsysfs.WriteRuntime(root, nicsysfs.Netdev, "enp1s0f0np0", "carrier_changes", "4"))
	_, errOut, code = runNIC(t, root, "counter", "--netdev", "enp1s0f0np0", "--name", "carrier_changes", "--value", "3")
	require.Equalf(t, exitUsage, code, "stderr: %s", errOut)
	out, errOut, code := runNIC(t, root, "counter", "--netdev", "enp1s0f0np0", "--name", "carrier_changes", "--add", "2")
	require.Equalf(t, 0, code, "stderr: %s", errOut)
	require.Equal(t, "ok: interface enp1s0f0np0 counter carrier_changes at 6 (+2)\n", out)
}

// A counter the kernel reads at a fixed width can't be set or added to
// past its maximum, as on hardware.
func TestNICCounterStopsAtItsMaximum(t *testing.T) {
	t.Parallel()
	root := nicRootDir(t)
	linkDowned := func(args ...string) (string, string, int) {
		return runNIC(t, root, append([]string{"counter", "--device", "mlx5_0", "--name", "link_downed"}, args...)...)
	}
	_, errOut, code := linkDowned("--value", "256")
	require.Equal(t, exitUsage, code)
	require.Contains(t, errOut, "link_downed is an 8-bit counter: at most 255")
	require.NoFileExists(t, filepath.Join(root, faults.RelPath), "a refused value writes nothing")

	out, errOut, code := linkDowned("--value", "255")
	require.Equalf(t, 0, code, "stderr: %s", errOut)
	require.Equal(t, "ok: mlx5_0 port 1 counter link_downed set to 255\n", out)
	_, errOut, code = linkDowned("--add", "1")
	require.Equal(t, exitUsage, code)
	require.Contains(t, errOut, "at most 255")
	f, _ := counterFault(t, root, faults.CounterFault{Device: "mlx5_0", Port: 1, Name: "link_downed"})
	require.Equal(t, uint64(255), f.Value)

	// A 64-bit counter takes up to the largest 64-bit value.
	_, _, code = runNIC(t, root, "counter", "--device", "mlx5_0", "--name", "rnr_nak_retry_err", "--value", "18446744073709551615")
	require.Equal(t, 0, code)
	_, errOut, code = runNIC(t, root, "counter", "--device", "mlx5_0", "--name", "rnr_nak_retry_err", "--add", "1")
	require.Equal(t, exitUsage, code)
	require.Contains(t, errOut, "rnr_nak_retry_err is a 64-bit counter")
}

// --clear and --reset of a counter without a fault change nothing.
func TestNICCounterClearAndResetWithoutAFault(t *testing.T) {
	t.Parallel()
	root := nicRootDir(t)
	out, _, code := runNIC(t, root, "counter", "--device", "mlx5_0", "--name", "link_downed", "--clear")
	require.Equal(t, 0, code)
	require.Equal(t, "ok: mlx5_0 port 1 counter link_downed is not growing; it keeps 0\n", out)
	out, _, code = runNIC(t, root, "counter", "--device", "mlx5_0", "--name", "link_downed", "--reset")
	require.Equal(t, 0, code)
	require.Equal(t, "ok: mlx5_0 port 1 counter link_downed has no fault to reset; it keeps 0\n", out)
	require.NoFileExists(t, filepath.Join(root, faults.RelPath))
}

func TestNICCounterRejectsBadInvocations(t *testing.T) {
	t.Parallel()
	root := nicRootDir(t)
	for _, tc := range []struct {
		args []string
		says string
	}{
		{[]string{"--device", "mlx5_0", "--name", "symbol_errors", "--value", "1"}, `"symbol_errors" is not a counter Mokka renders for a port; it renders port_xmit_data`},
		{[]string{"--netdev", "enp1s0f0np0", "--name", "symbol_error", "--value", "1"}, "for an interface; it renders carrier_changes"},
		{[]string{"--device", "mlx5_0", "--name", "symbol_error"}, "give one of --value, --add, --rate, --clear or --reset; got 0"},
		{[]string{"--device", "mlx5_0", "--name", "symbol_error", "--value", "1", "--rate", "2"}, "got 2 (--value --rate)"},
		{[]string{"--name", "symbol_error", "--value", "1"}, "--device"},
		{[]string{"--device", "mlx5_0", "--netdev", "enp1s0f0np0", "--name", "carrier_changes", "--value", "1"}, "--device"},
		{[]string{"--netdev", "enp1s0f0np0", "--port", "1", "--name", "carrier_changes", "--value", "1"}, "--netdev alone"},
		{[]string{"--device", "mlx5_0", "--name", "symbol_error", "--rate", "-1"}, "counts per second"},
		{[]string{"--device", "mlx5_0", "--name", "symbol_error", "--value", "-1"}, ""},
		{[]string{"--device", "mlx5_7", "--name", "symbol_error", "--value", "1"}, "no such port"},
		{[]string{"--device", "mlx5_0", "--port", "2", "--name", "symbol_error", "--value", "1"}, "no such port"},
		{[]string{"--netdev", "eth9", "--name", "carrier_changes", "--value", "1"}, "no such interface"},
		{[]string{"--device", "mlx5_0", "--name", "symbol_error", "--value", "1", "extra"}, "takes no arguments"},
	} {
		_, errOut, code := runNIC(t, root, append([]string{"counter"}, tc.args...)...)
		require.Equalf(t, exitUsage, code, "%v: %s", tc.args, errOut)
		require.Containsf(t, errOut, tc.says, "%v", tc.args)
	}
	require.NoFileExists(t, filepath.Join(root, faults.RelPath))
}

// status shows each counter fault, its value now and what the node shows.
func TestNICStatusShowsCounters(t *testing.T) {
	t.Parallel()
	root := nicRootDir(t)
	_, _, code := runNIC(t, root, "counter", "--device", "mlx5_0", "--name", "link_downed", "--value", "1")
	require.Equal(t, 0, code)
	_, _, code = runNIC(t, root, "counter", "--netdev", "enp2s0f0np0", "--name", "carrier_changes", "--rate", "2")
	require.Equal(t, 0, code)
	require.NoError(t, nicsysfs.WriteRuntime(root, nicsysfs.RDMA, "mlx5_0", "ports/1/counters/link_downed", "1"))

	out, _, code := runNIC(t, root, "status")
	require.Equal(t, 0, code)
	require.Contains(t, out, "mlx5_0 port 1 counter link_downed: 1, not growing, the node shows 1\n")
	require.Contains(t, out, "interface enp2s0f0np0 counter carrier_changes: ")
	require.Contains(t, out, ", growing 2/s, the node shows 0\n")

	// nic clear removes counter faults with the rest.
	_, _, code = runNIC(t, root, "clear")
	require.Equal(t, 0, code)
	require.NoFileExists(t, filepath.Join(root, faults.RelPath))
}

func versionOf(t *testing.T, root string) int {
	t.Helper()
	return loadFaults(t, root).Version
}
