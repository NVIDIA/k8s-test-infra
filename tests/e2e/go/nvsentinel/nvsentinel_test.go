// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package nvsentinel

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRepositoryLockIsValid(t *testing.T) {
	t.Parallel()
	l, err := LoadLock(filepath.Join("..", "..", "nvsentinel.lock.json"))
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(l.NVSentinel.Ref(), "oci://ghcr.io/nvidia/nvsentinel:v"), l.NVSentinel.Ref())
}

func TestLoadLockRejects(t *testing.T) {
	t.Parallel()
	const valid = `{"nvsentinel": {"repo": "%R", "chart": "%C", "version": "%V", "digest": "%D"},
	  "nodeExporter": {"repo": "https://example.com/ne", "chart": "oci://registry.example/ne", "version": "1.0.0", "digest": "%D"},
	  "certManager": {"repo": "https://example.com/cm", "chart": "oci://registry.example/cm", "version": "v1.0.0", "digest": "%D"}%X}`
	digest := "sha256:" + strings.Repeat("a", 64)
	type fields struct{ repo, chart, version, digest, extra string }
	ok := fields{"https://github.com/NVIDIA/NVSentinel", "oci://ghcr.io/nvidia/nvsentinel", "v1.2.3", digest, ""}
	for name, change := range map[string]func(*fields){
		"valid":               func(*fields) {},
		"no version":          func(f *fields) { f.version = "" },
		"version with digest": func(f *fields) { f.version = "v1@" + digest },
		"chart with a tag":    func(f *fields) { f.chart = "oci://ghcr.io/nvidia/nvsentinel:v1.2.3" },
		"chart over https":    func(f *fields) { f.chart = "https://ghcr.io/nvidia/nvsentinel" },
		"chart without path":  func(f *fields) { f.chart = "oci://ghcr.io" },
		"digest without algo": func(f *fields) { f.digest = strings.Repeat("a", 64) },
		"short digest":        func(f *fields) { f.digest = "sha256:abc" },
		"repo over http":      func(f *fields) { f.repo = "http://github.com/NVIDIA/NVSentinel" },
		"unknown field":       func(f *fields) { f.extra = `, "gpuOperator": {}` },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := ok
			change(&f)
			body := strings.NewReplacer("%R", f.repo, "%C", f.chart, "%V", f.version, "%D", f.digest, "%X", f.extra).Replace(valid)
			path := filepath.Join(t.TempDir(), "lock.json")
			require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
			_, err := LoadLock(path)
			if name == "valid" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestRefPinsTheDigest(t *testing.T) {
	t.Parallel()
	c := Chart{Chart: "oci://ghcr.io/nvidia/nvsentinel", Version: "v1.2.3", Digest: "sha256:" + strings.Repeat("d", 64)}
	require.Equal(t, "oci://ghcr.io/nvidia/nvsentinel:v1.2.3@sha256:"+strings.Repeat("d", 64), c.Ref())
}

func TestNodeFailing(t *testing.T) {
	t.Parallel()
	n, err := ParseNode([]byte(`{"spec": {"unschedulable": true}, "status": {"conditions": [
	  {"type": "InfiniBandStateCheck", "status": "True", "reason": "InfiniBandStateCheckIsNotHealthy",
	   "message": "ErrorCode:PORT_DOWN NIC:mlx5_10 Port mlx5_10 port 1: state DOWN, phys_state Disabled Recommended Action=REPLACE_VM;"},
	  {"type": "EthernetStateCheck", "status": "False", "reason": "EthernetStateCheckIsHealthy", "message": "No Health Failures"}]}}`))
	require.NoError(t, err)
	require.True(t, n.Spec.Unschedulable)
	require.True(t, n.Failing(InfiniBandStateCheck, Port("mlx5_10", 1)))
	require.True(t, n.Failing(InfiniBandStateCheck, Device("mlx5_10")))
	require.False(t, n.Failing(InfiniBandStateCheck, Port("mlx5_1", 1)), "mlx5_1 is not mlx5_10")
	require.False(t, n.Failing(InfiniBandStateCheck, Device("mlx5_1")), "mlx5_1 is not mlx5_10")
	require.False(t, n.Failing(EthernetStateCheck, Device("mlx5_10")), "a False condition fails nothing")
	require.False(t, n.Failing(InfiniBandCharDeviceCheck, Device("mlx5_10")), "no condition fails nothing")
	_, seen := n.Condition(EthernetStateCheck)
	require.True(t, seen)
}

func TestPortMatchesWholePortNumber(t *testing.T) {
	t.Parallel()
	n, err := ParseNode([]byte(`{"status": {"conditions": [
	  {"type": "InfiniBandStateCheck", "status": "True", "message": "ErrorCode:PORT_DOWN NIC:mlx5_10 Port mlx5_10 port 12: state DOWN;"}]}}`))
	require.NoError(t, err)
	require.True(t, n.Failing(InfiniBandStateCheck, Port("mlx5_10", 12)))
	require.False(t, n.Failing(InfiniBandStateCheck, Port("mlx5_10", 1)), "port 1 is not port 12")
}

func TestFailingNeedsATrueCondition(t *testing.T) {
	t.Parallel()
	// A condition that went False can keep a message naming the port.
	n, err := ParseNode([]byte(`{"status": {"conditions": [
	  {"type": "InfiniBandStateCheck", "status": "False", "message": "Port mlx5_0 port 1: state ACTIVE"}]}}`))
	require.NoError(t, err)
	require.False(t, n.Failing(InfiniBandStateCheck, Port("mlx5_0", 1)))
}

func TestNonFatal(t *testing.T) {
	t.Parallel()
	events, err := ParseEvents([]byte(`{"items": [
	  {"type": "InfiniBandDegradationCheck", "reason": "InfiniBandDegradationCheckIsNotHealthy",
	   "message": "Port mlx5_0 port 1: port_rcv_errors - Malformed packets received (value=40, delta=20, rate=20.00/second)",
	   "lastTimestamp": "2026-12-16T10:00:05Z", "involvedObject": {"kind": "Node", "name": "worker-0"}},
	  {"type": "InfiniBandDegradationCheck", "reason": "InfiniBandDegradationCheckIsNotHealthy",
	   "message": "Port mlx5_0 port 1: port_rcv_errors - Malformed packets received (value=10, delta=10, rate=10.00/second)",
	   "lastTimestamp": "2026-12-16T09:00:00Z", "involvedObject": {"kind": "Node", "name": "worker-0"}},
	  {"type": "InfiniBandDegradationCheck", "reason": "InfiniBandDegradationCheckIsNotHealthy",
	   "message": "Port mlx5_0 port 1: symbol_error - PHY bit errors (value=40, delta=20, rate=20.00/second)",
	   "lastTimestamp": "2026-12-16T10:00:05Z", "involvedObject": {"kind": "Node", "name": "worker-0"}},
	  {"type": "InfiniBandDegradationCheck", "reason": "InfiniBandDegradationCheckIsNotHealthy",
	   "message": "Port mlx5_0 port 1: port_rcv_errors - Malformed packets received (value=40, delta=20, rate=20.00/second)",
	   "lastTimestamp": "2026-12-16T10:00:05Z", "involvedObject": {"kind": "Node", "name": "worker-1"}},
	  {"type": "Normal", "reason": "Starting", "message": "mlx5_0 port 1 port_rcv_errors",
	   "lastTimestamp": "2026-12-16T10:00:05Z", "involvedObject": {"kind": "Node", "name": "worker-0"}}]}`))
	require.NoError(t, err)
	since := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	got := NonFatal(events, "worker-0", InfiniBandDegradationCheck, Port("mlx5_0", 1), since, "port_rcv_errors")
	require.Len(t, got, 1, "only the new port_rcv_errors event of worker-0's check: %+v", got)
	require.Contains(t, got[0].Message, "value=40")
}

func TestGauge(t *testing.T) {
	t.Parallel()
	const exposition = `# HELP node_infiniband_state_id State of the InfiniBand port (0: no change, 1: down, 2: init, 3: armed, 4: active, 5: act defer)
# TYPE node_infiniband_state_id gauge
node_infiniband_state_id{device="mlx5_0",port="1"} 1
node_infiniband_state_id{device="mlx5_1",port="1"} 4
# HELP node_network_up Value is 1 if operstate is 'up', 0 otherwise.
# TYPE node_network_up gauge
node_network_up{device="eth0"} 1
`
	v, ok, err := Gauge(exposition, "node_infiniband_state_id", map[string]string{"device": "mlx5_0", "port": "1"})
	require.NoError(t, err)
	require.True(t, ok)
	require.InDelta(t, 1.0, v, 0)
	v, ok, err = Gauge(exposition, "node_network_up", map[string]string{"device": "eth0"})
	require.NoError(t, err)
	require.True(t, ok)
	require.InDelta(t, 1.0, v, 0)
	_, ok, err = Gauge(exposition, "node_network_up", map[string]string{"device": "eth1"})
	require.NoError(t, err)
	require.False(t, ok)
	_, ok, err = Gauge(exposition, "node_network_carrier", nil)
	require.NoError(t, err)
	require.False(t, ok)
}

func TestSamples(t *testing.T) {
	t.Parallel()
	const exposition = `# TYPE nic_health_monitor_poll_cycle_last_completed_timestamp_seconds gauge
nic_health_monitor_poll_cycle_last_completed_timestamp_seconds{category="state",node="worker-0"} 100
nic_health_monitor_poll_cycle_last_completed_timestamp_seconds{category="counter",node="worker-0"} 90
nic_health_monitor_poll_cycle_last_completed_timestamp_seconds{category="state",node="worker-1"} 80
`
	got, err := Samples(exposition, "nic_health_monitor_poll_cycle_last_completed_timestamp_seconds", map[string]string{"node": "worker-0"})
	require.NoError(t, err)
	require.Equal(t, []float64{100, 90}, got)
	got, err = Samples(exposition, "nic_health_monitor_devices_discovered", nil)
	require.NoError(t, err)
	require.Empty(t, got)
}
