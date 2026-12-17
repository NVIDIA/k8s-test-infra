//go:build e2e

// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/NVIDIA/k8s-test-infra/internal/agent/hostnic/fakehost"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/source"
	nicstate "github.com/NVIDIA/k8s-test-infra/internal/nic/state"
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
	tc, ok := hostNICsCaseFor("gb300")
	require.True(t, ok)
	require.True(t, tc.DataDirect)
	host := tc.Host
	bindings := hostNICBindings(host)
	orig, err := hostNICValuesFor([]byte("gpu:\n  profile: gb300\n"), nil)
	require.NoError(t, err)
	require.JSONEq(t, `{"gpu":{"profile":"gb300"}}`, string(orig), "nil bindings give the values back")

	nics := renderedHostNICs(t, "gb300", bindings)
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
	require.Empty(t, mokkaV3Want(host, bindings, true), "unique V3s keep the host's")

	// Host NICs that share a V3 pair by their slots' declared V3s, still
	// one GPU each.
	shared := sharedV3HostNICs(host)
	pairs, err = wantNICPairs(nics, shared, bindings)
	require.NoError(t, err)
	v3s := map[string]bool{}
	for _, p := range pairs {
		require.NotEqual(t, shared[0].V3, p.V3, p.String())
		v3s[p.V3] = true
	}
	require.Len(t, v3s, 4)
	require.Len(t, gpuNICs(pairs), 4)
	require.Equal(t, "Mokka V3 on nic0, nic1, nic2, nic3 (host V3 shared)", mokkaV3Want(shared, bindings, true))
	require.Equal(t, "nic2", slotOfFunction(bindings, "0000:07:00.1"))
	require.Equal(t, "nic0=0000:05:00 (mlx5_0,mlx5_1) numa_node 0", hostNICComponentWants(host, bindings, slotNUMANodes(nics))[0])
	require.Len(t, hostNICRDMANames(host), 16)
	gone := goneSimulatedFunctions(nics, host, bindings)
	require.NotEmpty(t, gone)
	for _, f := range nics.Functions {
		require.Equal(t, f.Type != "dataDirect", slices.Contains(gone, f.Address), "%s %s %s", f.Slot, f.Type, f.Address)
	}
}

// On vrnvl72 eight single-function ConnectX-9 NICs fill nic0..nic7: the
// first four show NUMA node 0, the rest 1. No slot has a Data Direct
// function, so every declared function is gone once they bind, the frontend
// slot's included, and a shared V3 needs no Mokka V3.
func TestHostNICValuesBindVRSlots(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("no helm")
	}
	tc, ok := hostNICsCaseFor("vrnvl72")
	require.True(t, ok)
	require.False(t, tc.DataDirect)
	host := tc.Host
	require.Len(t, host, 8)
	bindings := hostNICBindings(host)
	nics := renderedHostNICs(t, "vrnvl72", bindings)

	numa := slotNUMANodes(nics)
	for i, b := range bindings {
		require.Equal(t, fmt.Sprintf("nic%d", i), b.Slot)
		require.Equal(t, int32(i/4), numa[b.Slot], b.Slot)
	}
	wants := hostNICComponentWants(host, bindings, numa)
	require.Equal(t, "nic0=0000:05:00 (mlx5_0) numa_node 0", wants[0])
	require.Equal(t, "nic7=0000:0c:00 (mlx5_7) numa_node 1", wants[7])
	require.Equal(t, []string{
		"infiniband/mlx5_0", "infiniband/mlx5_1", "infiniband/mlx5_2", "infiniband/mlx5_3",
		"infiniband/mlx5_4", "infiniband/mlx5_5", "infiniband/mlx5_6", "infiniband/mlx5_7",
		"infiniband_verbs/uverbs0", "infiniband_verbs/uverbs1", "infiniband_verbs/uverbs2", "infiniband_verbs/uverbs3",
		"infiniband_verbs/uverbs4", "infiniband_verbs/uverbs5", "infiniband_verbs/uverbs6", "infiniband_verbs/uverbs7",
	}, hostNICRDMANames(host))
	gone := goneSimulatedFunctions(nics, host, bindings)
	require.Len(t, gone, len(nics.Functions), "nothing simulated stays")
	require.Contains(t, gone, "0005:41:00.0", "the frontend slot's")
	require.Empty(t, mokkaV3Want(sharedV3HostNICs(host), bindings, false))
}

// renderedHostNICs renders the chart for profile with bindings over values
// that set another NIC value, and resolves the NIC declaration the node agent
// reads.
func renderedHostNICs(t *testing.T, profile string, bindings []hostNICBinding) nicstate.NICs {
	t.Helper()
	data, err := hostNICValuesFor([]byte("gpu:\n  profile: "+profile+"\nnics:\n  rdma: {umad: true}\n"), bindings)
	require.NoError(t, err)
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
	return nics
}

// The fake NICs take root ports and buses the node doesn't use, and the
// missing device is free too.
func TestFreeHostNICs(t *testing.T) {
	t.Parallel()
	nics, missing, err := freeHostNICs(fakehost.FourNICs(), nil)
	require.NoError(t, err)
	require.Equal(t, fakehost.FourNICs(), nics, "a node with nothing in the way gets the default addresses")
	require.Equal(t, "0000:09:00", missing)

	used := []string{"0000:00:00.0", "0000:00:1c.0", "0000:00:1c.2", "0000:06:00.0", "0000:07:00.1"}
	nics, missing, err = freeHostNICs(fakehost.FourNICs(), used)
	require.NoError(t, err)
	got := make([]string, 0, len(nics))
	for _, n := range nics {
		got = append(got, n.Address+"@"+n.RootPort)
	}
	require.Equal(t, []string{"0000:05:00@0000:00:1c.1", "0000:08:00@0000:00:1c.3", "0000:09:00@0000:00:1c.4", "0000:0a:00@0000:00:1c.5"}, got)
	require.Equal(t, "0000:0b:00", missing)
}
