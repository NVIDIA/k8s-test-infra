// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package daemon

import (
	"encoding/binary"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/NVIDIA/k8s-test-infra/internal/ib/config"
	"github.com/NVIDIA/k8s-test-infra/internal/ib/sysfs"
	"github.com/stretchr/testify/require"
)

func TestSynthesizeVerbsWrite_QueryBounds(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	portDir := filepath.Join(root, "sys/class/infiniband/mlx5_0/ports/1")
	require.NoError(t, os.MkdirAll(filepath.Join(portDir, "gids"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(portDir, "lid"), []byte("0x1234\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(portDir, "gids/0"), []byte("fe80:0000:0000:0000:0000:0000:0000:1234\n"), 0o644))
	srv := &Server{cfg: Config{IBRoot: root}}
	h := &verbsHandle{caName: "mlx5_0"}
	wantPort := make([]byte, 40)
	wantPort[0] = 4
	binary.LittleEndian.PutUint32(wantPort[4:8], 0x1234)
	wantPort[31] = 1

	for _, query := range []struct {
		name string
		cmd  uint32
		want []byte
	}{
		{"port", ibUVCmdQueryPort, wantPort},
		{"gid", ibUVCmdQueryGID, []byte(net.ParseIP("fe80::1234").To16())},
	} {
		for _, size := range []int{0, 7, 8, 11, 12, 13, 16, 24} {
			for _, selector := range []byte{0, 1} {
				t.Run(fmt.Sprintf("%s/len=%d/selector=%d", query.name, size, selector), func(t *testing.T) {
					t.Parallel()
					data := make([]byte, size)
					if size >= 4 {
						binary.LittleEndian.PutUint32(data, query.cmd)
					}
					if size > 12 {
						data[12] = selector
					}
					var resp []byte
					var err error
					require.NotPanics(t, func() { resp, err = srv.synthesizeVerbsWrite(h, data) })
					if size < 8 {
						require.EqualError(t, err, "verbs cmd too short")
						return
					}
					require.NoError(t, err)
					want := query.want
					if query.cmd == ibUVCmdQueryGID && size > 12 && selector != 0 {
						want = make([]byte, 16)
					}
					require.Equal(t, want, resp)
				})
			}
		}
	}
}

func TestSynthesizeVerbsWrite_QueryDevice(t *testing.T) {
	root := t.TempDir()

	err := sysfs.Render(sysfs.Options{
		IB:       config.Infiniband{Enabled: true},
		GPUCount: 1,
		NodeName: "n1",
		RootDir:  root,
	})
	require.NoError(t, err)

	srv, err := NewServer(Config{IBRoot: root})
	require.NoError(t, err, "server")

	h := &verbsHandle{caName: "mlx5_0"}
	cmd := make([]byte, 16)
	binary.LittleEndian.PutUint32(cmd[0:4], ibUVCmdQueryDevice)

	resp, err := srv.synthesizeVerbsWrite(h, cmd)
	require.NoError(t, err, "synthesize")
	require.GreaterOrEqual(t, len(resp), 132, "phys_port_cnt: len=%d", len(resp))
	require.Equal(t, byte(1), resp[131], "phys_port_cnt")
}

// A NIC slot's device may have two ports and another name than mlx5_N: verbs
// resolves uverbsN through its ibdev file, counts both ports, and answers for
// the port asked.
func TestVerbs_MultiPortDevice(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	write := func(rel, v string) {
		full := filepath.Join(root, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
		require.NoError(t, os.WriteFile(full, []byte(v+"\n"), 0o644))
	}
	write("sys/class/infiniband_verbs/uverbs0/ibdev", "ibp_0")
	write("sys/class/infiniband/ibp_0/ports/1/lid", "0x0011")
	write("sys/class/infiniband/ibp_0/ports/1/link_layer", "InfiniBand")
	write("sys/class/infiniband/ibp_0/ports/2/lid", "0x0000")
	write("sys/class/infiniband/ibp_0/ports/2/link_layer", "Ethernet")
	srv := &Server{cfg: Config{IBRoot: root}}

	ca, err := srv.uverbsDevice("uverbs0")
	require.NoError(t, err)
	require.Equal(t, "ibp_0", ca)
	ca, err = srv.uverbsDevice("uverbs3")
	require.NoError(t, err)
	require.Equal(t, "mlx5_3", ca, "no ibdev file: the legacy name")

	h := &verbsHandle{caName: "ibp_0"}
	cmd := make([]byte, 16)
	binary.LittleEndian.PutUint32(cmd, ibUVCmdQueryDevice)
	resp, err := srv.synthesizeVerbsWrite(h, cmd)
	require.NoError(t, err)
	require.Equal(t, byte(2), resp[131], "phys_port_cnt")

	for port, want := range map[byte]struct {
		lid   uint32
		layer byte
	}{1: {0x11, 1}, 2: {0, 2}} {
		binary.LittleEndian.PutUint32(cmd, ibUVCmdQueryPort)
		cmd[12] = port
		resp, err := srv.synthesizeVerbsWrite(h, cmd)
		require.NoError(t, err)
		require.Equal(t, want.lid, binary.LittleEndian.Uint32(resp[4:8]), "port %d LID", port)
		require.Equal(t, want.layer, resp[31], "port %d link layer", port)
	}
}
