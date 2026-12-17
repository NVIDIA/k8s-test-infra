// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package netdev

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/nicfaults"
	"github.com/NVIDIA/k8s-test-infra/internal/nic/faults"
	nicstate "github.com/NVIDIA/k8s-test-infra/internal/nic/state"
)

// newFaultSim is newSim reading the NIC faults from the document at the
// returned path.
func newFaultSim(t *testing.T) (*Simulator, *fakeLinks, string) {
	t.Helper()
	s, fake, _ := newSim(t, true)
	path := filepath.Join(t.TempDir(), faults.RelPath)
	s.opts.Faults = nicfaults.NewSource(path)
	return s, fake, path
}

// rdmaState is ethernetState with the scale-out port on mlx5_0's port 1 and
// the front-end port on mlx5_1's.
func rdmaState() *agent.State {
	st := ethernetState()
	st.NICs.Devices = []nicstate.RDMADevice{
		{Name: "mlx5_0", Ports: []nicstate.Port{{Number: 1, Netdev: "enp3s0f0np0"}}},
		{Name: "mlx5_1", Ports: []nicstate.Port{{Number: 1, Netdev: "enP22p1s0f0np0"}}},
	}
	return st
}

func writeFaults(t *testing.T, path, doc string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(doc), 0o644))
}

const mlx50Down = "version: 1\nports:\n  - device: mlx5_0\n    port: 1\n    state: down\n"

// An agent that starts with a fault in force creates the faulted port down,
// so it never shows up; the healthy port comes up as before.
func TestAPortAFaultHoldsIsCreatedDown(t *testing.T) {
	t.Parallel()
	s, fake, path := newFaultSim(t)
	writeFaults(t, path, mlx50Down)

	require.NoError(t, s.Stage(t.Context(), rdmaState()))

	require.ElementsMatch(t, []string{"create enp3s0f0np0 down", "create enP22p1s0f0np0"}, fake.ops)
}

// An interface fault holds its port's tap down too.
func TestAnInterfaceAFaultHoldsIsCreatedDown(t *testing.T) {
	t.Parallel()
	s, fake, path := newFaultSim(t)
	writeFaults(t, path, "version: 1\nnetdevs:\n  - name: enP22p1s0f0np0\n    operstate: down\n")

	require.NoError(t, s.Stage(t.Context(), rdmaState()))

	require.ElementsMatch(t, []string{"create enp3s0f0np0", "create enP22p1s0f0np0 down"}, fake.ops)
}

// A port created again while the agent runs, as after something deleted its
// tap, reads the faults then.
func TestAPortCreatedAgainKeepsItsFault(t *testing.T) {
	t.Parallel()
	s, fake, path := newFaultSim(t)
	require.NoError(t, s.Stage(t.Context(), rdmaState()))
	writeFaults(t, path, mlx50Down)

	require.NoError(t, fake.Delete("enp3s0f0np0"))
	s.checkPorts(t.Context())

	require.Equal(t, "create enp3s0f0np0 down", fake.ops[len(fake.ops)-1])
}

// Without a fault source, without a document, or with one that can't be
// read, every port comes up: a fault never keeps the node's ports from
// being made.
func TestPortsComeUpWithoutReadableFaults(t *testing.T) {
	t.Parallel()
	up := []string{"create enp3s0f0np0", "create enP22p1s0f0np0"}
	for name, doc := range map[string]string{
		"no document":    "",
		"unparsable":     "ports: [not a list",
		"newer version":  "version: 99\nports: []\n",
		"no source used": "-",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, fake, path := newFaultSim(t)
			switch doc {
			case "":
			case "-":
				s.opts.Faults = nil
			default:
				writeFaults(t, path, doc)
			}
			require.NoError(t, s.Stage(t.Context(), rdmaState()))
			require.ElementsMatch(t, up, fake.ops)
		})
	}
}

// An unreadable document read after a good one keeps the faults last read
// in force, as the fault applier does, so a bad edit never heals a port.
func TestABadEditKeepsTheFaultsLastRead(t *testing.T) {
	t.Parallel()
	s, fake, path := newFaultSim(t)
	writeFaults(t, path, mlx50Down)
	require.NoError(t, s.Stage(t.Context(), rdmaState()))
	writeFaults(t, path, "ports: [not a list")

	require.NoError(t, fake.Delete("enp3s0f0np0"))
	s.checkPorts(t.Context())

	require.Equal(t, "create enp3s0f0np0 down", fake.ops[len(fake.ops)-1])
	require.Error(t, s.opts.Faults.Snapshot().Err)
}
