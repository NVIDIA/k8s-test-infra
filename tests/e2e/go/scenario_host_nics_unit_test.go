//go:build e2e

// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"bytes"
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/NVIDIA/k8s-test-infra/internal/agent/source"
	"github.com/NVIDIA/k8s-test-infra/internal/pcisysfs"
)

func vpdBase64(t *testing.T, v3 string) string {
	t.Helper()
	raw, err := pcisysfs.EncodeVPD(map[string]string{pcisysfs.VPDNameKeyword: "Test NIC", "V3": v3})
	require.NoError(t, err)
	return base64.StdEncoding.EncodeToString(raw)
}

// A port pairs with the GPU below the switch of the Data Direct function
// whose V3 its function has; one whose V3 no Data Direct function has pairs
// with nothing.
func TestHostNICsPairLikeTopograph(t *testing.T) {
	t.Parallel()
	sw := "/sys/devices/pci0009:00/0009:00:00.0/0009:01:00.0"
	dump := strings.Join([]string{
		"0000:05:00.0 0x15b3 0x1023 0x020000 /sys/devices/pci0000:00/0000:00:1c.0/0000:05:00.0 " + vpdBase64(t, "aa"),
		"0000:06:00.0 0x15b3 0x1023 0x020000 /sys/devices/pci0000:00/0000:00:1c.1/0000:06:00.0 " + vpdBase64(t, "bb"),
		"0009:03:00.0 0x15b3 0x2100 0x080100 " + sw + "/0009:02:00.0/0009:03:00.0 " + vpdBase64(t, "aa"),
		"0009:06:00.0 0x10de 0x3182 0x030200 " + sw + "/0009:02:01.0/0009:06:00.0 -",
		"0008:06:00.0 0x10de 0x3182 0x030200 /sys/devices/pci0008:00/0008:00:00.0/0008:06:00.0 -",
		"--",
		"mlx5_1 /sys/devices/pci0000:00/0000:00:1c.1/0000:06:00.0",
		"mlx5_0 /sys/devices/pci0000:00/0000:00:1c.0/0000:05:00.0",
		"",
	}, "\n")
	d, err := parsePCIDump(dump)
	require.NoError(t, err)
	require.Equal(t, []nicPair{
		{RDMA: "mlx5_0", Function: "0000:05:00.0", V3: "aa", DataDirect: "0009:03:00.0", GPU: "0009:06:00.0"},
		{RDMA: "mlx5_1", Function: "0000:06:00.0", V3: "bb"},
	}, pairNICs(d))

	shared := strings.ReplaceAll(dump, "0009:03:00.0 0x15b3 0x2100 0x080100 "+sw+"/0009:02:00.0/0009:03:00.0 "+vpdBase64(t, "aa"),
		"0009:03:00.0 0x15b3 0x2100 0x080100 "+sw+"/0009:02:00.0/0009:03:00.0 "+vpdBase64(t, "aa")+"\n"+
			"0008:03:00.0 0x15b3 0x2100 0x080100 /sys/devices/pci0008:00/0008:00:00.0/0008:03:00.0 "+vpdBase64(t, "aa"))
	d, err = parsePCIDump(shared)
	require.NoError(t, err)
	require.Equal(t, nicPair{RDMA: "mlx5_0", Function: "0000:05:00.0", V3: "aa", DataDirect: "ambiguous(2)"}, pairNICs(d)[0],
		"two Data Direct functions with one V3 pair with no GPU")
	require.Equal(t, map[string][]string{"0009:06:00.0": {"0000:05:00"}}, gpuNICs([]nicPair{
		{RDMA: "mlx5_0", Function: "0000:05:00.0", GPU: "0009:06:00.0"},
		{RDMA: "mlx5_1", Function: "0000:05:00.1", GPU: "0009:06:00.0"},
		{RDMA: "mlx5_2", Function: "0000:06:00.0"},
	}))

	_, err = parsePCIDump("0000:05:00.0 0x15b3\n--\n")
	require.Error(t, err, "a short line")
	_, err = parsePCIDump("no separator")
	require.Error(t, err)
}

// The bindings render into the config document the node agent reads, and
// gb300's declaration gives each host NIC's ports their slot's Data Direct
// function, GPU and NUMA node.
func TestHostNICValuesBindGB300Slots(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("no helm")
	}
	host := fakeHostNICs()
	bindings := hostNICBindings(host)
	data, err := hostNICValuesFor([]byte("gpu:\n  profile: gb300\nnics:\n  rdma: {umad: true}\n"), bindings)
	require.NoError(t, err)
	orig, err := hostNICValuesFor([]byte("gpu:\n  profile: gb300\n"), nil)
	require.NoError(t, err)
	require.JSONEq(t, `{"gpu":{"profile":"gb300"}}`, string(orig), "nil bindings give the values back")

	values := filepath.Join(t.TempDir(), "values.json")
	require.NoError(t, os.WriteFile(values, data, 0o600))
	var stderr bytes.Buffer
	cmd := exec.CommandContext(t.Context(), "helm", "template", "t", filepath.Join("..", "..", "..", "deployments", "nvml-mock", "helm", "nvml-mock"),
		"-f", values, "--show-only", "templates/configmap.yaml")
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	require.NoError(t, err, stderr.String())
	var cm struct {
		Data map[string]string `json:"data"`
	}
	require.NoError(t, yaml.Unmarshal(out, &cm))
	doc := cm.Data["config.yaml"]
	require.Contains(t, doc, "nic_host_bindings")
	require.Contains(t, doc, "rdma", "the release's other NIC values stay")

	nics, err := source.ResolveNICs([]byte(doc), "node-a")
	require.NoError(t, err)
	pairs, err := wantNICPairs(nics, host, bindings)
	require.NoError(t, err)
	require.Len(t, pairs, 8)
	gpus := map[string]bool{}
	for _, p := range pairs {
		require.NotEmpty(t, p.DataDirect, p.String())
		require.NotEmpty(t, p.GPU, p.String())
		gpus[p.GPU] = true
	}
	require.Len(t, gpus, 4, "each slot serves its own GPU")
	numa := slotNUMANodes(nics)
	for slot, want := range map[string]int32{"nic0": 0, "nic1": 0, "nic2": 1, "nic3": 1} {
		require.Equal(t, want, numa[slot], slot)
	}
	require.Empty(t, mokkaV3Want(host, bindings), "unique V3s keep the host's")

	// Host NICs that share a V3 pair by their slots' declared V3s, still
	// one GPU each.
	shared := sharedV3HostNICs()
	pairs, err = wantNICPairs(nics, shared, bindings)
	require.NoError(t, err)
	v3s := map[string]bool{}
	for _, p := range pairs {
		require.NotEqual(t, shared[0].V3, p.V3, p.String())
		v3s[p.V3] = true
	}
	require.Len(t, v3s, 4)
	require.Len(t, gpuNICs(pairs), 4)
	require.Equal(t, "Mokka V3 on nic0, nic1, nic2, nic3 (host V3 shared)", mokkaV3Want(shared, bindings))
	require.Equal(t, "nic2", slotOfFunction(bindings, "0000:07:00.1"))
	require.Equal(t, "nic0=0000:05:00 (mlx5_0,mlx5_1) numa_node 0", hostNICComponentWants(host, bindings, slotNUMANodes(nics))[0])
}

// The fake NICs take root ports and buses the node doesn't use, and the
// missing device is free too.
func TestFreeHostNICs(t *testing.T) {
	t.Parallel()
	nics, missing, err := freeHostNICs(fakeHostNICs(), nil)
	require.NoError(t, err)
	require.Equal(t, fakeHostNICs(), nics, "a node with nothing in the way gets the default addresses")
	require.Equal(t, "0000:09:00", missing)

	used := []string{"0000:00:00.0", "0000:00:1c.0", "0000:00:1c.2", "0000:06:00.0", "0000:07:00.1"}
	nics, missing, err = freeHostNICs(fakeHostNICs(), used)
	require.NoError(t, err)
	got := make([]string, 0, len(nics))
	for _, n := range nics {
		got = append(got, n.Address+"@"+n.RootPort)
	}
	require.Equal(t, []string{"0000:05:00@0000:00:1c.1", "0000:08:00@0000:00:1c.3", "0000:09:00@0000:00:1c.4", "0000:0a:00@0000:00:1c.5"}, got)
	require.Equal(t, "0000:0b:00", missing)
}
