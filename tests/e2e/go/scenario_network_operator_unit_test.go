//go:build e2e

// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"encoding/json"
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

func TestHostSysValuesSelectPodsByLabels(t *testing.T) {
	t.Parallel()
	got, err := hostSysValues(networkOperatorNFDWorkerLabels)
	require.NoError(t, err)
	require.JSONEq(t, `{"nri":{"hostSys":{"podSelectors":[
		{"matchLabels":{"app.kubernetes.io/instance":"network-operator","app.kubernetes.io/name":"node-feature-discovery","role":"worker"}}
	]}}}`, string(got))

	// No selector must still set the list, so --reuse-values drops one an
	// earlier run left.
	got, err = hostSysValues()
	require.NoError(t, err)
	require.JSONEq(t, `{"nri":{"hostSys":{"podSelectors":[]}}}`, string(got))
}

func TestHostSysArgsSelectMatchesTheRenderedFlag(t *testing.T) {
	t.Parallel()
	nfd := `--host-sys-pod-selectors=[{"matchLabels":{"app.kubernetes.io/instance":"network-operator","app.kubernetes.io/name":"node-feature-discovery","role":"worker"}}]`
	other := `--host-sys-pod-selectors=[{"matchLabels":{"app.kubernetes.io/name":"node-inventory"}}]`
	for name, tc := range map[string]struct {
		args []string
		want bool
	}{
		"selected among others": {[]string{"--node-name=worker", `--host-sys-pod-selectors=[{"matchLabels":{"app":"x"}},{"matchLabels":{"app.kubernetes.io/instance":"network-operator","app.kubernetes.io/name":"node-feature-discovery","role":"worker"}}]`}, true},
		"selected alone":        {[]string{nfd}, true},
		"another pod selected":  {[]string{other}, false},
		"fewer labels":          {[]string{`--host-sys-pod-selectors=[{"matchLabels":{"app.kubernetes.io/name":"node-feature-discovery","role":"worker"}}]`}, true},
		"another NFD instance":  {[]string{`--host-sys-pod-selectors=[{"matchLabels":{"app.kubernetes.io/instance":"gpu-operator","app.kubernetes.io/name":"node-feature-discovery"}}]`}, false},
		"with expressions":      {[]string{`--host-sys-pod-selectors=[{"matchLabels":{"role":"worker"},"matchExpressions":[{"key":"tier","operator":"Exists"}]}]`}, false},
		"no flag":               {[]string{"--node-name=worker"}, false},
		"malformed flag":        {[]string{"--host-sys-pod-selectors=[{"}, false},
	} {
		require.Equal(t, tc.want, hostSysArgsSelect(tc.args, networkOperatorNFDWorkerLabels), name)
	}
}
