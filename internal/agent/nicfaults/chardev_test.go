// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package nicfaults

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/internal/nicsysfs"
	"github.com/NVIDIA/k8s-test-infra/internal/syslayer"
)

func chardevDoc(devices ...string) string {
	var doc strings.Builder
	doc.WriteString("version: 3\nmissingCharDevices:\n")
	for _, d := range devices {
		doc.WriteString("  - device: " + d + "\n")
	}
	return doc.String()
}

// The sysfs layer applies a missing character device fault in the classes
// the node lacks; the Simulator only says which faults it can't apply: a
// device the node doesn't have, one without character devices, and a class
// the node's kernel has, which stays overlaid.
func TestAMissingCharDeviceFaultThatCantApplyIsAReason(t *testing.T) {
	t.Parallel()
	n := newNode(t)
	n.reconcile(true)
	entries, err := nicsysfs.RenderedCharDevices(n.root, "mlx5_0")
	require.NoError(t, err)
	require.Equal(t, map[string][]string{syslayer.ClassInfinibandVerbsRelPath: {"uverbs0"}}, entries)

	n.write(chardevDoc("mlx5_0"))
	require.Empty(t, n.sim.Reason(), "the node lacks the class: the layer applies it")
	require.True(t, n.src.Snapshot().Doc.CharDevicesMissing("mlx5_0"))

	require.NoError(t, os.MkdirAll(n.host.SysPath(syslayer.ClassInfinibandVerbsRelPath), 0o755))
	n.write(chardevDoc("mlx5_0", "mlx5_7"))
	require.Contains(t, n.sim.Reason(), "mlx5_0 character devices: kept in /sys/class/infiniband_verbs, which the node's kernel has")
	require.Contains(t, n.sim.Reason(), "mlx5_7 character devices: no such RDMA device on this node")

	require.NoError(t, os.Remove(filepath.Join(n.root, "sys", syslayer.ClassInfinibandVerbsRelPath, "uverbs1")))
	n.write(chardevDoc("mlx5_1"))
	require.Equal(t, "NIC faults not fully applied: device mlx5_1: the node renders no umad, issm or uverbs entry for it", n.sim.Reason())

	n.write("")
	require.Empty(t, n.sim.Reason())
}

// The source tells followers when the devices change, and only then.
func TestSourceSignalsAChangeOfTheMissingCharDevices(t *testing.T) {
	t.Parallel()
	n := newNode(t)
	n.write(chardevDoc("mlx5_0"))
	require.Equal(t, []string{"mlx5_0"}, n.src.Snapshot().MissingCharDevices())
	<-n.src.Changed()
	require.NoError(t, os.WriteFile(n.doc, []byte(chardevDoc("mlx5_0", "mlx5_1")), 0o644))
	require.True(t, n.src.Refresh())
	require.Equal(t, []string{"mlx5_0", "mlx5_1"}, n.src.Snapshot().MissingCharDevices())
	require.Nil(t, Snapshot{}.MissingCharDevices(), "none before a document parsed")
}
