// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package vrnvl72

import (
	"bufio"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// nicCaptureDir is the VR NVL72 tray capture the NIC table comes from.
var nicCaptureDir = filepath.Join("..", "..", "..", "hardware-captures", "vr-nvl72", "node-a")

// nicCaptureKinds is the NIC kind of each PCI device ID the capture's RDMA
// devices sit on.
var nicCaptureKinds = map[string]NICKind{"0x1025": NICConnectX9, "0xa2df": NICBlueField4}

func TestNICsMatchTheCapture(t *testing.T) {
	t.Parallel()
	want := map[string]NICFunction{}
	for _, b := range nicCaptureBlocks(t, "rdma-sysfs.txt") {
		kind, ok := nicCaptureKinds[b.fields["device/device"]]
		require.True(t, ok, "%s: device %s", b.name, b.fields["device/device"])
		want[path.Base(b.fields["devpath"])] = NICFunction{Kind: kind, RDMA: b.name}
	}
	for _, b := range nicCaptureBlocks(t, "net-sysfs.txt") {
		// Virtual and USB interfaces have no NIC function.
		if f, ok := want[path.Base(b.fields["device"])]; ok {
			require.Empty(t, f.Netdev, "%s: a second netdev on %s", b.name, b.fields["device"])
			f.Netdev = b.name
			want[path.Base(b.fields["device"])] = f
		}
	}
	require.Equal(t, want, NICs)

	kinds := map[NICKind]int{}
	for _, f := range NICs {
		kinds[f.Kind]++
	}
	require.Equal(t, map[NICKind]int{NICConnectX9: 8, NICBlueField4: 4}, kinds)
}

func TestNICRDMADevicesAreInTheCapturesOrder(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile(filepath.Join(nicCaptureDir, "rdma-dev.txt"))
	require.NoError(t, err)
	var want []string
	for line := range strings.Lines(string(data)) {
		// "0: mlx5_0: node_type ca ..."
		if fields := strings.Fields(line); len(fields) > 1 {
			want = append(want, strings.TrimSuffix(fields[1], ":"))
		}
	}
	require.Equal(t, want, NICRDMADevices())
}

func TestNewNICNodeFollowsDomainMoves(t *testing.T) {
	t.Parallel()
	require.Equal(t, NICs, map[string]NICFunction(NewNICNode(nil)))

	// A moved function keeps its RDMA device, and its netdev carries the
	// new domain in decimal, or none for domain 0.
	n := NewNICNode(map[string]string{"0001": "0007", "000d": "0010", "0003": "0000"})
	require.Len(t, n, len(NICs))
	require.Equal(t, NICFunction{NICConnectX9, "mlx5_0", "enP7p3s0np0"}, n["0007:03:00.0"])
	require.Equal(t, NICFunction{NICBlueField4, "mlx5_10", "enP16p65s0f1np1"}, n["0010:41:00.1"])
	require.Equal(t, NICFunction{NICConnectX9, "mlx5_1", "enp1s0np0"}, n["0000:01:00.0"])
	require.Equal(t, NICs["0004:03:00.0"], n["0004:03:00.0"], "a function in a domain the node keeps")
	require.NotContains(t, n, "0001:03:00.0")
}

func TestNICProblems(t *testing.T) {
	t.Parallel()
	moves := map[string]string{"0001": "0007"}
	tests := []struct {
		name   string
		moves  map[string]string
		change func(*NICRendered)
		want   []string
	}{
		{name: "the capture's surfaces", change: func(*NICRendered) {}},
		{name: "after a domain move", moves: moves, change: func(*NICRendered) {}},
		{
			name: "a missing RDMA device",
			change: func(r *NICRendered) {
				delete(r.RDMA, "0001:03:00.0")
			},
			want: []string{"ConnectX-9 0001:03:00.0: RDMA devices [], want [mlx5_0]"},
		},
		{
			name: "an RDMA device on another function",
			change: func(r *NICRendered) {
				delete(r.RDMA, "0009:03:00.0")
				r.RDMA["0009:03:00.1"] = []string{"mlx5_6"}
			},
			want: []string{
				"ConnectX-9 0009:03:00.0: RDMA devices [], want [mlx5_6]",
				"0009:03:00.1: RDMA devices [mlx5_6] and netdevs [] on a function the tray has no NIC at",
			},
		},
		{
			name: "a second RDMA device on a function",
			change: func(r *NICRendered) {
				r.RDMA["0001:03:00.0"] = append(r.RDMA["0001:03:00.0"], "mlx5_12")
			},
			want: []string{"ConnectX-9 0001:03:00.0: RDMA devices [mlx5_0 mlx5_12], want [mlx5_0]"},
		},
		{
			name: "a second netdev on a function",
			change: func(r *NICRendered) {
				r.Netdevs["0005:41:00.0"] = append(r.Netdevs["0005:41:00.0"], "pf0hpf")
			},
			want: []string{"BlueField-4 0005:41:00.0: netdevs [enP5p65s0f0np0 pf0hpf], want [enP5p65s0f0np0]"},
		},
		{
			name: "a netdev on another function",
			change: func(r *NICRendered) {
				r.Netdevs["0009:03:00.1"] = r.Netdevs["0009:03:00.0"]
				delete(r.Netdevs, "0009:03:00.0")
			},
			want: []string{
				"ConnectX-9 0009:03:00.0: netdevs [], want [enP9p3s0np0]",
				"0009:03:00.1: RDMA devices [] and netdevs [enP9p3s0np0] on a function the tray has no NIC at",
			},
		},
		{
			name: "netdevs swapped between functions",
			change: func(r *NICRendered) {
				r.Netdevs["0005:41:00.0"], r.Netdevs["0005:41:00.1"] = r.Netdevs["0005:41:00.1"], r.Netdevs["0005:41:00.0"]
			},
			want: []string{
				"BlueField-4 0005:41:00.0: netdevs [enP5p65s0f1np1], want [enP5p65s0f0np0]",
				"BlueField-4 0005:41:00.1: netdevs [enP5p65s0f0np0], want [enP5p65s0f1np1]",
			},
		},
		{
			name: "a netdev without its link",
			change: func(r *NICRendered) {
				r.Links = nicWithout(r.Links, "enP12p3s0np0")
			},
			want: []string{"ConnectX-9 000c:03:00.0: enP12p3s0np0 is not a link in the node's network namespace"},
		},
		{
			name: "a BlueField-4 port with a neighbor",
			change: func(r *NICRendered) {
				r.Neighbors["enP13p65s0f0np0"] = []string{"leaf-x"}
			},
			want: []string{"BlueField-4 000d:41:00.0: enP13p65s0f0np0 hears LLDP neighbors [leaf-x], want none"},
		},
		{
			name: "a ConnectX-9 port without a neighbor",
			change: func(r *NICRendered) {
				delete(r.Neighbors, "enP14p1s0np0")
			},
			want: []string{"ConnectX-9 000e:01:00.0: enP14p1s0np0 hears no LLDP neighbor"},
		},
		{
			name:  "a node that renders a domain it moved",
			moves: moves,
			change: func(r *NICRendered) {
				r.RDMA["0001:03:00.0"], r.Netdevs["0001:03:00.0"] = []string{"mlx5_0"}, []string{"enP1p3s0np0"}
				delete(r.RDMA, "0007:03:00.0")
				delete(r.Netdevs, "0007:03:00.0")
			},
			want: []string{
				"0001:03:00.0: RDMA devices [mlx5_0] and netdevs [enP1p3s0np0] on a function the tray has no NIC at",
				"ConnectX-9 0007:03:00.0: RDMA devices [], want [mlx5_0]",
				"ConnectX-9 0007:03:00.0: netdevs [], want [enP7p3s0np0]",
			},
		},
		{
			name:  "a moved function's netdev that keeps its old name",
			moves: moves,
			change: func(r *NICRendered) {
				r.Netdevs["0007:03:00.0"] = []string{"enP1p3s0np0"}
			},
			want: []string{"ConnectX-9 0007:03:00.0: netdevs [enP1p3s0np0], want [enP7p3s0np0]"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			node := NewNICNode(tt.moves)
			got := nicRenderedAsTheCapture(node)
			tt.change(&got)
			problems := NICProblems(node, got)
			if tt.want == nil {
				require.Empty(t, problems)
				return
			}
			// The table's problems come in address order, then those of
			// functions without a NIC; compare as sets.
			require.ElementsMatch(t, tt.want, problems)
		})
	}
}

func TestNICParseEntries(t *testing.T) {
	t.Parallel()
	rdma, netdevs, err := NICParseEntries([]byte("infiniband 0001:03:00.0 mlx5_0\nnet 0001:03:00.0 enP1p3s0np0\n\nnet 0005:41:00.1 enP5p65s0f1np1\n"))
	require.NoError(t, err)
	require.Equal(t, map[string][]string{"0001:03:00.0": {"mlx5_0"}}, rdma)
	require.Equal(t, map[string][]string{"0001:03:00.0": {"enP1p3s0np0"}, "0005:41:00.1": {"enP5p65s0f1np1"}}, netdevs)

	_, _, err = NICParseEntries([]byte("infiniband_verbs 0001:03:00.0 uverbs0\n"))
	require.ErrorContains(t, err, "neither infiniband nor net")
	_, _, err = NICParseEntries([]byte("net 0001:03:00.0\n"))
	require.ErrorContains(t, err, "want <class> <function> <name>")
}

func TestNICParseNetDev(t *testing.T) {
	t.Parallel()
	out := `Inter-|   Receive                                                |  Transmit
 face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed
    lo:       0       0    0    0    0     0          0         0        0       0    0    0    0     0       0          0
enP1p3s0np0:    1500      10    0    0    0     0          0         0     1500      10    0    0    0     0       0          0
`
	require.Equal(t, []string{"lo", "enP1p3s0np0"}, NICParseNetDev([]byte(out)))
}

func TestNICParseNeighbors(t *testing.T) {
	t.Parallel()
	out := `{"lldp": [{"interface": [
	  {"name": "enP1p3s0np0", "via": "LLDP",
	   "chassis": [{"id": [{"type": "mac", "value": "02:11:22:33:44:55"}], "name": [{"value": "leaf-a"}]}],
	   "port": [{"id": [{"type": "ifname", "value": "swp1"}]}]},
	  {"name": "enP3p1s0np0", "via": "LLDP",
	   "chassis": [{"id": [{"type": "mac", "value": "02:11:22:33:44:66"}]}],
	   "port": [{"id": [{"type": "ifname", "value": "swp2"}]}]}
	]}]}`
	got, err := NICParseNeighbors([]byte(out))
	require.NoError(t, err)
	require.Equal(t, map[string][]string{"enP1p3s0np0": {"leaf-a"}, "enP3p1s0np0": {""}}, got)

	got, err = NICParseNeighbors([]byte(`{"lldp": [{}]}`))
	require.NoError(t, err)
	require.Empty(t, got, "lldpd with no neighbors")
	_, err = NICParseNeighbors([]byte("lldpcli: unable to connect"))
	require.Error(t, err)
}

// nicRenderedAsTheCapture is what a healthy node renders for node: each
// function's RDMA device and netdev, each netdev as a link, and a stand-in
// switch on every port NICHearsSwitch says hears one.
func nicRenderedAsTheCapture(node NICNode) NICRendered {
	r := NICRendered{RDMA: map[string][]string{}, Netdevs: map[string][]string{}, Neighbors: map[string][]string{}}
	for addr, f := range node {
		r.RDMA[addr] = []string{f.RDMA}
		r.Netdevs[addr] = []string{f.Netdev}
		r.Links = append(r.Links, f.Netdev)
		if NICHearsSwitch(f.Kind) {
			r.Neighbors[f.Netdev] = []string{"leaf-a"}
		}
	}
	// Links the node has besides its NICs.
	r.Links = append(r.Links, "lo", "eth0")
	return r
}

// nicWithout is names without name.
func nicWithout(names []string, name string) []string {
	var out []string
	for _, n := range names {
		if n != name {
			out = append(out, n)
		}
	}
	return out
}

// nicCaptureBlock is one "== <name>" block of a capture file and its
// key=value lines.
type nicCaptureBlock struct {
	name   string
	fields map[string]string
}

// nicCaptureBlocks reads the "== <name>" blocks of a capture file.
func nicCaptureBlocks(t *testing.T, file string) []nicCaptureBlock {
	t.Helper()
	f, err := os.Open(filepath.Join(nicCaptureDir, file))
	require.NoError(t, err)
	t.Cleanup(func() { _ = f.Close() })
	var blocks []nicCaptureBlock
	s := bufio.NewScanner(f)
	s.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for s.Scan() {
		line := s.Text()
		if name, ok := strings.CutPrefix(line, "== "); ok {
			blocks = append(blocks, nicCaptureBlock{name: name, fields: map[string]string{}})
			continue
		}
		// The first value wins: a port's lines repeat keys of the device.
		if k, v, ok := strings.Cut(line, "="); ok && len(blocks) > 0 {
			if _, seen := blocks[len(blocks)-1].fields[k]; !seen {
				blocks[len(blocks)-1].fields[k] = v
			}
		}
	}
	require.NoError(t, s.Err())
	return blocks
}
