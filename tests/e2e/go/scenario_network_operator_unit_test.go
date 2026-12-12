//go:build e2e

// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	nicstate "github.com/NVIDIA/k8s-test-infra/internal/nic/state"
)

func TestNetworkOperatorNodeFeatureCountsMatchedNICFunctions(t *testing.T) {
	t.Parallel()
	// The shape NFD's worker publishes: pci.device elements carry IDs and
	// class, never an address.
	raw := `{"spec":{"labels":{"feature.node.kubernetes.io/pci-10de.present":"true","pci-10de.present":"true"},"features":{"instances":{"pci.device":{"elements":[
		{"attributes":{"vendor":"15b3","class":"0207","device":"1023"}},
		{"attributes":{"vendor":"15b3","class":"0207","device":"1023"}},
		{"attributes":{"vendor":"15b3","class":"0200","device":"a2dc"}},
		{"attributes":{"vendor":"15b3","class":"0801","device":"2100"}},
		{"attributes":{"vendor":"15b3","class":"0604","device":"197c"}},
		{"attributes":{"vendor":"8086","class":"0200","device":"1572"}},
		{"attributes":{"vendor":"10de","class":"0302","device":"2941"}}
	]}}}}}`
	var nf nodeFeature
	require.NoError(t, json.Unmarshal([]byte(raw), &nf))

	require.Equal(t, map[pciFunction]int{
		{Class: "0207", Device: "1023"}: 2,
		{Class: "0200", Device: "a2dc"}: 1,
	}, nf.nicFunctions())
	require.Equal(t, "true", nf.Spec.Labels["feature.node.kubernetes.io/pci-10de.present"])
	require.Empty(t, nodeFeature{}.nicFunctions(), "a NodeFeature without pci.device")
}

func TestRenderedNICFunctionsKeysLikeNFD(t *testing.T) {
	t.Parallel()
	fn := func(vendor, device, class string) nicstate.Function {
		return nicstate.Function{PCI: nicstate.PCIID{VendorID: vendor, DeviceID: device}, Class: class}
	}
	nics := nicstate.NICs{Functions: []nicstate.Function{
		fn("15b3", "1023", "0x020700"),
		fn("15b3", "1023", "0x020700"),
		fn("15b3", "a2dc", "0x020000"),
		fn("15b3", "2100", "0x080100"), // Data Direct: not a NIC class
		fn("8086", "1572", "0x020000"), // another vendor
		fn("15b3", "1023", "0x02"),     // malformed class
	}}
	require.Equal(t, map[pciFunction]int{
		{Class: "0207", Device: "1023"}: 2,
		{Class: "0200", Device: "a2dc"}: 1,
	}, renderedNICFunctions(nics))
}

func TestAddCountsSumsPerFunction(t *testing.T) {
	t.Parallel()
	a := map[pciFunction]int{{Class: "0200", Device: "101d"}: 1}
	b := map[pciFunction]int{{Class: "0200", Device: "101d"}: 2, {Class: "0207", Device: "1023"}: 4}
	require.Equal(t, map[pciFunction]int{
		{Class: "0200", Device: "101d"}: 3,
		{Class: "0207", Device: "1023"}: 4,
	}, addCounts(a, b))
	require.Equal(t, b, addCounts(nil, b))
	require.Len(t, a, 1, "addCounts must not change its arguments")
}

func TestLostLabelsReportsMissingAndChangedNFDLabelsOnly(t *testing.T) {
	t.Parallel()
	before := map[string]string{
		"feature.node.kubernetes.io/cpu-model.vendor_id": "Intel",
		"feature.node.kubernetes.io/kernel-version.full": "6.12.0",
		"feature.node.kubernetes.io/memory-swap":         "true",
		"kubernetes.io/hostname":                         "worker",
	}
	after := map[string]string{
		"feature.node.kubernetes.io/cpu-model.vendor_id": "Intel",
		"feature.node.kubernetes.io/kernel-version.full": "6.13.0",
		"feature.node.kubernetes.io/pci-15b3.present":    "true",
	}
	require.Equal(t, []string{
		"feature.node.kubernetes.io/kernel-version.full=6.12.0",
		"feature.node.kubernetes.io/memory-swap=true",
	}, lostLabels(before, after))
	require.Empty(t, lostLabels(before, before))
}

func TestHostSysValuesSetTheSelectors(t *testing.T) {
	t.Parallel()
	got, err := hostSysValues(withSelector(nil, networkOperatorNFDWorkerLabels))
	require.NoError(t, err)
	require.JSONEq(t, `{"nri":{"hostSys":{"podSelectors":[
		{"matchLabels":{"app.kubernetes.io/instance":"network-operator","app.kubernetes.io/name":"node-feature-discovery","role":"worker"}}
	]}}}`, string(got))

	// No selector must still set the list, so --reuse-values drops one an
	// earlier run left.
	got, err = hostSysValues(nil)
	require.NoError(t, err)
	require.JSONEq(t, `{"nri":{"hostSys":{"podSelectors":[]}}}`, string(got))
}

func TestPodSelectorsWithoutKeepsTheOthersInOrder(t *testing.T) {
	t.Parallel()
	values := []byte(`gpu:
  profile: gb300
nri:
  hostSys:
    podSelectors:
    - matchLabels:
        app.kubernetes.io/name: node-inventory
    - matchLabels:
        app.kubernetes.io/name: node-feature-discovery
        role: worker
    - matchLabels:
        tier: probe
      matchExpressions:
      - key: zone
        operator: Exists
    - matchExpressions:
      - key: role
        operator: In
        values: [worker, master]
      - key: app.kubernetes.io/name
        operator: Exists
    - matchExpressions:
      - key: role
        operator: NotIn
        values: [master]
    - matchLabels:
        role: worker
      matchExpresions:
      - key: zone
        operator: Exists
`)
	got, err := podSelectorsWithout(values, networkOperatorNFDWorkerLabels)
	require.NoError(t, err)
	data, err := hostSysValues(got)
	require.NoError(t, err)
	require.JSONEq(t, `{"nri":{"hostSys":{"podSelectors":[
		{"matchLabels":{"app.kubernetes.io/name":"node-inventory"}},
		{"matchLabels":{"tier":"probe"},"matchExpressions":[{"key":"zone","operator":"Exists"}]},
		{"matchExpressions":[{"key":"role","operator":"NotIn","values":["master"]}]},
		{"matchLabels":{"role":"worker"},"matchExpresions":[{"key":"zone","operator":"Exists"}]}
	]}}}`, string(data), "a selector with fewer of the worker's labels or with expressions that match it selects it too; "+
		"one the plugin ignores, without a positive term or with a misspelt field, selects nothing and stays as it is")

	all := withSelector(got, networkOperatorNFDWorkerLabels)
	require.Len(t, all, 5)
	require.Len(t, got, 4, "withSelector leaves the originals as they are")

	got, err = podSelectorsWithout([]byte("gpu:\n  profile: gb300\n"), networkOperatorNFDWorkerLabels)
	require.NoError(t, err)
	require.Empty(t, got, "values without podSelectors")

	_, err = podSelectorsWithout([]byte("nri: ["), networkOperatorNFDWorkerLabels)
	require.Error(t, err)
}

func TestHoldsAllNeedsEveryRenderedFunction(t *testing.T) {
	t.Parallel()
	rendered := map[pciFunction]int{{Class: "0207", Device: "abc1"}: 2, {Class: "0200", Device: "abc2"}: 1}
	require.True(t, holdsAll(map[pciFunction]int{
		{Class: "0207", Device: "abc1"}: 2, {Class: "0200", Device: "abc2"}: 1, {Class: "0200", Device: "abc3"}: 1,
	}, rendered), "the node's own functions besides Mokka's")
	require.False(t, holdsAll(map[pciFunction]int{{Class: "0207", Device: "abc1"}: 2}, rendered), "one function missing")
	require.False(t, holdsAll(map[pciFunction]int{
		{Class: "0207", Device: "abc1"}: 1, {Class: "0200", Device: "abc2"}: 1,
	}, rendered), "fewer than rendered")
	require.False(t, holdsAll(nil, rendered), "an empty scan")
}

func TestPodListOfDaemonSetKeepsOnlyItsPodsSortedByNode(t *testing.T) {
	t.Parallel()
	raw := `{"items":[
		{"metadata":{"name":"dp-b","ownerReferences":[{"kind":"DaemonSet","name":"dp"}]},
		 "spec":{"nodeName":"worker-1"},"status":{"containerStatuses":[{"restartCount":1},{"restartCount":2}]}},
		{"metadata":{"name":"dp-a","ownerReferences":[{"kind":"DaemonSet","name":"dp"}]},
		 "spec":{"nodeName":"worker-0"},"status":{}},
		{"metadata":{"name":"dp-0","ownerReferences":[{"kind":"DaemonSet","name":"dp"}]},
		 "spec":{"nodeName":"worker-0"},"status":{}},
		{"metadata":{"name":"dp-pending","ownerReferences":[{"kind":"DaemonSet","name":"dp"}]},
		 "spec":{},"status":{}},
		{"metadata":{"name":"other","ownerReferences":[{"kind":"DaemonSet","name":"dp-other"}]},
		 "spec":{"nodeName":"worker-0"}},
		{"metadata":{"name":"rs","ownerReferences":[{"kind":"ReplicaSet","name":"dp"}]},
		 "spec":{"nodeName":"worker-0"}},
		{"metadata":{"name":"bare"},"spec":{"nodeName":"worker-0"}}
	]}`
	var pods podList
	require.NoError(t, json.Unmarshal([]byte(raw), &pods))

	got := pods.ofDaemonSet("dp")
	require.Equal(t, []daemonPod{
		{Name: "dp-pending"},
		{Name: "dp-0", Node: "worker-0"},
		{Name: "dp-a", Node: "worker-0"},
		{Name: "dp-b", Node: "worker-1", Restarts: 3},
	}, got)
	require.Equal(t, []string{"worker-0", "worker-1"}, podNodes(got))
	require.Empty(t, pods.ofDaemonSet("absent"))
	require.Empty(t, podNodes(nil))
}

func TestPodNodesListsEachNodeOnce(t *testing.T) {
	t.Parallel()
	require.Equal(t, []string{"worker-0"}, podNodes([]daemonPod{
		{Name: "old", Node: "worker-0"},
		{Name: "new", Node: "worker-0"},
	}))
}

func TestUnpinnedDropsOnlyTheHostnamePin(t *testing.T) {
	t.Parallel()
	got, err := unpinned([]byte("gpu:\n  profile: gb300\nnodeSelector:\n  kubernetes.io/hostname: worker-0\n"))
	require.NoError(t, err)
	require.YAMLEq(t, "gpu:\n  profile: gb300\n", string(got))

	got, err = unpinned([]byte("nodeSelector:\n  kubernetes.io/hostname: worker-0\n  pool: gpu\n"))
	require.NoError(t, err)
	require.YAMLEq(t, "nodeSelector:\n  pool: gpu\n", string(got), "another selector stays")

	unpinnedValues := "gpu:\n  profile: gb300\n"
	got, err = unpinned([]byte(unpinnedValues))
	require.NoError(t, err)
	require.Equal(t, unpinnedValues, string(got), "values without a nodeSelector")

	_, err = unpinned([]byte("gpu: ["))
	require.Error(t, err)
}

// A skip noted twice adds two warnings after what the job summary held.
func TestNoteInJobSummaryAppendsAWarning(t *testing.T) {
	summary := filepath.Join(t.TempDir(), "summary.md")
	require.NoError(t, os.WriteFile(summary, []byte("earlier step\n"), 0o600))
	t.Setenv("GITHUB_STEP_SUMMARY", summary)
	noteInJobSummary("first")
	noteInJobSummary("second")
	got, err := os.ReadFile(summary)
	require.NoError(t, err)
	require.Equal(t, "earlier step\n> [!WARNING]\n> first\n\n> [!WARNING]\n> second\n\n", string(got))
}

func TestWithPodSelectorsReplacesOnlyASetList(t *testing.T) {
	t.Parallel()
	values := []byte(`gpu:
  profile: gb300
nri:
  hostSys:
    podSelectors:
    - matchLabels:
        app.kubernetes.io/name: node-inventory
    - matchLabels:
        app.kubernetes.io/name: node-feature-discovery
        role: worker
`)
	sels, err := podSelectorsWithout(values, networkOperatorNFDWorkerLabels)
	require.NoError(t, err)
	got, err := withPodSelectors(values, sels)
	require.NoError(t, err)
	require.YAMLEq(t, `gpu:
  profile: gb300
nri:
  hostSys:
    podSelectors:
    - matchLabels:
        app.kubernetes.io/name: node-inventory
`, string(got))

	got, err = withPodSelectors(values, nil)
	require.NoError(t, err)
	require.YAMLEq(t, "gpu:\n  profile: gb300\nnri:\n  hostSys:\n    podSelectors: []\n", string(got))

	unset := []byte("gpu:\n  profile: gb300\n")
	got, err = withPodSelectors(unset, nil)
	require.NoError(t, err)
	require.Equal(t, unset, got, "values that don't set the list")
}
