// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package nicsysfs

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	nicstate "github.com/NVIDIA/k8s-test-infra/internal/nic/state"
	"github.com/NVIDIA/k8s-test-infra/internal/syslayer"
)

const fixtureFn = "sys/devices/pci0000:00/0000:00:01.0/0000:01:00.0"

// fixtureNICs is one InfiniBand device, with nodeGUID, and its IPoIB netdev.
func fixtureNICs(nodeGUID string) *nicstate.NICs {
	return &nicstate.NICs{
		Devices: []nicstate.RDMADevice{{
			Name: "mlx5_0", Function: "0000:01:00.0", NodeType: "1: CA", NodeGUID: nodeGUID,
			Ports: []nicstate.Port{{Number: 1, Technology: v1alpha1.NICTechnologyIB, Width: 4, LaneSpeed: "NDR", CapMask: "0x0"}},
		}},
		Netdevs: []nicstate.Netdev{{Name: "ibp1s0", Function: "0000:01:00.0", LinkLayer: nicstate.LinkLayerInfiniBand}},
	}
}

func renderFixture(t *testing.T, root string, nics *nicstate.NICs) {
	t.Helper()
	require.NoError(t, Render(Options{Root: root, NICs: nics, Dirs: map[string]string{"0000:01:00.0": fixtureFn}}))
}

// fixture renders fixtureNICs on a function.
func fixture(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, fixtureFn), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, fixtureFn, "vendor"), []byte("0x15b3\n"), 0o644))
	renderFixture(t, root, fixtureNICs("0000:0000:0000:0001"))
	return root
}

// A run-time writer rewrites the file a consumer already holds open: in
// place, never by rename.
func TestWriteRuntimeInPlace(t *testing.T) {
	t.Parallel()
	root := fixture(t)
	lid := filepath.Join(root, ClassInfiniband, "mlx5_0", "ports/1/lid")
	before, err := os.Stat(lid)
	require.NoError(t, err)

	require.NoError(t, WriteRuntime(root, RDMA, "mlx5_0", "ports/1/lid", "0x12"))
	after, err := os.Stat(lid)
	require.NoError(t, err)
	require.True(t, os.SameFile(before, after), "the LID file keeps its inode")
	v, err := ReadRuntime(root, RDMA, "mlx5_0", "ports/1/lid")
	require.NoError(t, err)
	require.Equal(t, "0x12", v)

	require.NoError(t, WriteRuntime(root, RDMA, "mlx5_0", "ports/1/lid", "0x1234"))
	require.NoError(t, WriteRuntime(root, RDMA, "mlx5_0", "ports/1/lid", "0x1"))
	b, err := os.ReadFile(lid)
	require.NoError(t, err)
	require.Equal(t, "0x1\n", string(b), "a shorter value leaves nothing of the longer one")

	require.ErrorContains(t, WriteRuntime(root, RDMA, "mlx5_0", "node_guid", "x"), "not a run-time value")
	require.ErrorIs(t, WriteRuntime(root, RDMA, "mlx5_1", "ports/1/lid", "0x1"), ErrNotRendered)
	require.NoError(t, WriteRuntime(root, Netdev, "ibp1s0", "statistics/rx_bytes", "7"))
}

// Clear takes every entry and its class link, and leaves the functions and
// the seed record.
func TestClear(t *testing.T) {
	t.Parallel()
	root := fixture(t)
	require.FileExists(t, filepath.Join(root, SeedsRelPath))
	require.NoError(t, Clear(root))
	require.NoDirExists(t, filepath.Join(root, ClassInfiniband))
	require.NoDirExists(t, filepath.Join(root, ClassNet))
	require.FileExists(t, filepath.Join(root, SeedsRelPath))
	require.NoFileExists(t, filepath.Join(root, KeptRelPath), "no writer changed a value")
	require.NoDirExists(t, filepath.Join(root, "sys/devices/pci0000:00/0000:00:01.0/0000:01:00.0/infiniband/mlx5_0"))
	require.FileExists(t, filepath.Join(root, "sys/devices/pci0000:00/0000:00:01.0/0000:01:00.0/vendor"))
	require.NoError(t, Clear(t.TempDir()), "nothing rendered, nothing to clear")
}

// An agent restart clears the entries and renders them again: a runtime value
// a writer set comes back while the device is the same one, and resets when
// it isn't.
func TestRestartKeepsRuntimeValues(t *testing.T) {
	t.Parallel()
	root := fixture(t)
	boot, err := ReadRuntime(root, RDMA, "mlx5_0", "ports/1/lid")
	require.NoError(t, err)
	require.NoError(t, WriteRuntime(root, RDMA, "mlx5_0", "ports/1/lid", "0x12"))
	require.NoError(t, WriteRuntime(root, Netdev, "ibp1s0", "statistics/rx_bytes", "7"))

	require.NoError(t, Clear(root))
	require.FileExists(t, filepath.Join(root, KeptRelPath))
	// A render that places nothing, as before the PCI tree is back, leaves
	// the kept values for the next one.
	renderFixture(t, root, nil)
	require.FileExists(t, filepath.Join(root, KeptRelPath), "a render that placed nothing keeps them")
	renderFixture(t, root, fixtureNICs("0000:0000:0000:0001"))
	for _, c := range []struct {
		k         Kind
		name, rel string
		want      string
	}{{RDMA, "mlx5_0", "ports/1/lid", "0x12"}, {Netdev, "ibp1s0", "statistics/rx_bytes", "7"}} {
		v, err := ReadRuntime(root, c.k, c.name, c.rel)
		require.NoError(t, err)
		require.Equal(t, c.want, v, "%s/%s", c.name, c.rel)
	}
	require.NoFileExists(t, filepath.Join(root, KeptRelPath), "rendering consumes the kept values")

	require.NoError(t, Clear(root))
	renderFixture(t, root, fixtureNICs("0000:0000:0000:0002"))
	v, err := ReadRuntime(root, RDMA, "mlx5_0", "ports/1/lid")
	require.NoError(t, err)
	require.Equal(t, boot, v, "another device under the same name starts from boot")
}

// A runtime value under ports/N stays with the port: when a new
// configuration numbers the device's ports the other way, each starts from
// its boot values.
func TestRuntimeValuesFollowThePort(t *testing.T) {
	t.Parallel()
	ports := func(first, second nicstate.Port) *nicstate.NICs {
		n := fixtureNICs("0000:0000:0000:0001")
		first.Number, second.Number = 1, 2
		n.Devices[0].Ports = []nicstate.Port{first, second}
		return n
	}
	a := nicstate.Port{ID: "a", Technology: v1alpha1.NICTechnologyIB, Width: 4, LaneSpeed: "NDR", CapMask: "0x0", GUID: "0000:0000:0000:0001"}
	b := nicstate.Port{ID: "b", Technology: v1alpha1.NICTechnologyIB, Width: 4, LaneSpeed: "NDR", CapMask: "0x0", GUID: "0000:0000:0000:0011"}
	root := fixture(t)
	renderFixture(t, root, ports(a, b))
	boot := map[string]string{}
	for _, rel := range []string{"ports/1/lid", "ports/2/lid"} {
		v, err := ReadRuntime(root, RDMA, "mlx5_0", rel)
		require.NoError(t, err)
		boot[rel] = v
		require.NoError(t, WriteRuntime(root, RDMA, "mlx5_0", rel, "0x21"))
	}

	renderFixture(t, root, ports(a, b))
	for rel := range boot {
		v, err := ReadRuntime(root, RDMA, "mlx5_0", rel)
		require.NoError(t, err)
		require.Equal(t, "0x21", v, "%s: the same port keeps its value", rel)
	}

	renderFixture(t, root, ports(b, a))
	for rel, want := range boot {
		v, err := ReadRuntime(root, RDMA, "mlx5_0", rel)
		require.NoError(t, err)
		require.Equal(t, want, v, "%s: another port starts from boot", rel)
	}
}

// With the InfiniBand tier off the node renders its Ethernet netdevs and no
// RDMA devices. The values an RDMA device kept across a graceful restart wait
// for it, through restarts in that state, and come back when the tier is on
// again.
func TestKeptValuesWaitForTheirDevice(t *testing.T) {
	t.Parallel()
	all := func() *nicstate.NICs {
		n := fixtureNICs("0000:0000:0000:0001")
		n.Netdevs = append(n.Netdevs, nicstate.Netdev{
			Name: "enp1s0f1", Function: "0000:01:00.0", Address: "02:00:00:00:00:01", LinkLayer: nicstate.LinkLayerEthernet,
		})
		return n
	}
	tierOff := func() *nicstate.NICs {
		return &nicstate.NICs{Netdevs: all().Netdevs[1:]}
	}
	root := fixture(t)
	renderFixture(t, root, all())
	require.NoError(t, WriteRuntime(root, RDMA, "mlx5_0", "ports/1/lid", "0x12"))
	require.NoError(t, WriteRuntime(root, Netdev, "enp1s0f1", "statistics/rx_bytes", "7"))

	require.NoError(t, Clear(root))
	renderFixture(t, root, tierOff())
	require.NoDirExists(t, filepath.Join(root, ClassInfiniband, "mlx5_0"))
	require.NoError(t, WriteRuntime(root, Netdev, "enp1s0f1", "statistics/rx_bytes", "9"))
	require.NoError(t, Clear(root))
	renderFixture(t, root, tierOff())
	require.NoError(t, Clear(root))
	renderFixture(t, root, all())

	for _, c := range []struct {
		k         Kind
		name, rel string
		want      string
	}{{RDMA, "mlx5_0", "ports/1/lid", "0x12"}, {Netdev, "enp1s0f1", "statistics/rx_bytes", "9"}} {
		v, err := ReadRuntime(root, c.k, c.name, c.rel)
		require.NoError(t, err)
		require.Equal(t, c.want, v, "%s/%s", c.name, c.rel)
	}
	require.NoFileExists(t, filepath.Join(root, KeptRelPath), "every kept value went back to its device")
}

// An agent that crashed doesn't Clear: when it restarts with the InfiniBand
// tier off, the render takes the RDMA device and must record its changed
// values itself, so they come back when the tier is on again. A render that
// takes nothing records nothing.
func TestRetractKeepsValuesWithoutClear(t *testing.T) {
	t.Parallel()
	all := func() *nicstate.NICs {
		n := fixtureNICs("0000:0000:0000:0001")
		n.Netdevs = append(n.Netdevs, nicstate.Netdev{
			Name: "enp1s0f1", Function: "0000:01:00.0", Address: "02:00:00:00:00:01", LinkLayer: nicstate.LinkLayerEthernet,
		})
		return n
	}
	root := fixture(t)
	renderFixture(t, root, all())
	require.NoError(t, WriteRuntime(root, RDMA, "mlx5_0", "ports/1/lid", "0x12"))
	renderFixture(t, root, all())
	require.NoFileExists(t, filepath.Join(root, KeptRelPath), "nothing went, nothing recorded")

	renderFixture(t, root, &nicstate.NICs{Netdevs: all().Netdevs[1:]})
	require.NoDirExists(t, filepath.Join(root, ClassInfiniband, "mlx5_0"))
	require.FileExists(t, filepath.Join(root, KeptRelPath))
	renderFixture(t, root, all())
	v, err := ReadRuntime(root, RDMA, "mlx5_0", "ports/1/lid")
	require.NoError(t, err)
	require.Equal(t, "0x12", v)
	require.NoFileExists(t, filepath.Join(root, KeptRelPath), "the kept value went back to its device")
}

// A counter file keeps one size from boot, so each change is a
// single write of the same length: a reader never sees the tail of a longer
// value after a shorter one. The value itself reads back exact.
func TestFixedSizeRuntimeFiles(t *testing.T) {
	t.Parallel()
	root := fixture(t)
	dir := filepath.Join(root, ClassInfiniband, "mlx5_0", "ports/1")
	counter := filepath.Join(dir, "counters/symbol_error")

	b, err := os.ReadFile(counter)
	require.NoError(t, err)
	require.Len(t, b, 32, "the boot value is seeded at the documented 32 bytes")
	require.Equal(t, "0\n", string(b[:2]), "the first line is the kernel's value")
	before, err := os.Stat(counter)
	require.NoError(t, err)

	for _, v := range []string{"12345", "7", "18446744073709551615", "0"} {
		require.NoError(t, WriteRuntime(root, RDMA, "mlx5_0", "ports/1/counters/symbol_error", v))
		b, err := os.ReadFile(counter)
		require.NoError(t, err)
		require.Len(t, b, FixedSize, "the largest counter fits the fixed size")
		require.Equal(t, v+"\n", string(b[:len(v)+1]))
		require.Empty(t, strings.TrimSpace(string(b[len(v)+1:])), "only padding follows the value")
		got, err := ReadRuntime(root, RDMA, "mlx5_0", "ports/1/counters/symbol_error")
		require.NoError(t, err)
		require.Equal(t, v, got)
	}
	after, err := os.Stat(counter)
	require.NoError(t, err)
	require.True(t, os.SameFile(before, after), "the counter keeps its inode")

	require.NoError(t, WriteRuntime(root, Netdev, "ibp1s0", "statistics/rx_bytes", "18446744073709551615"))
	b, err = os.ReadFile(filepath.Join(root, ClassNet, "ibp1s0", "statistics/rx_bytes"))
	require.NoError(t, err)
	require.Len(t, b, FixedSize)

	// A value fits up to 31 bytes, with its newline the whole file; a longer
	// one would grow the file and is refused.
	require.NoError(t, WriteRuntime(root, RDMA, "mlx5_0", "ports/1/counters/symbol_error", strings.Repeat("9", 31)))
	require.ErrorContains(t, WriteRuntime(root, RDMA, "mlx5_0", "ports/1/counters/symbol_error", strings.Repeat("9", 32)), "don't fit")
	b, err = os.ReadFile(counter)
	require.NoError(t, err)
	require.Equal(t, strings.Repeat("9", 31)+"\n", string(b), "a refused value leaves the file as it was")

	// A value that names something stays exact: rdma-core strips only its
	// newline.
	require.NoError(t, WriteRuntime(root, RDMA, "mlx5_0", "ports/1/lid", "0x1"))
	b, err = os.ReadFile(filepath.Join(dir, "lid"))
	require.NoError(t, err)
	require.Equal(t, "0x1\n", string(b))
}

// A counter an older agent wrote unpadded is padded on the next render, with
// its value kept, whether the file stayed in place or came back from the
// values a restart kept. A value that names something, such as the LID,
// stays exact.
func TestRenderPadsAnUnpaddedRuntimeFile(t *testing.T) {
	t.Parallel()
	root := fixture(t)
	counter := filepath.Join(root, ClassInfiniband, "mlx5_0", "ports/1/counters/symbol_error")
	lid := filepath.Join(root, ClassInfiniband, "mlx5_0", "ports/1/lid")
	require.NoError(t, os.WriteFile(counter, []byte("42\n"), 0o644))
	require.NoError(t, WriteRuntime(root, RDMA, "mlx5_0", "ports/1/lid", "0x12"))

	renderFixture(t, root, fixtureNICs("0000:0000:0000:0001"))

	b, err := os.ReadFile(counter)
	require.NoError(t, err)
	require.Len(t, b, FixedSize)
	require.Equal(t, "42", runtimeValue(string(b)))
	b, err = os.ReadFile(lid)
	require.NoError(t, err)
	require.Equal(t, "0x12\n", string(b))

	// The older agent's restart kept its unpadded value.
	require.NoError(t, os.WriteFile(counter, []byte("43\n"), 0o644))
	require.NoError(t, Clear(root))
	require.FileExists(t, filepath.Join(root, KeptRelPath))
	renderFixture(t, root, fixtureNICs("0000:0000:0000:0001"))

	b, err = os.ReadFile(counter)
	require.NoError(t, err)
	require.Len(t, b, FixedSize)
	require.Equal(t, "43", runtimeValue(string(b)))
	b, err = os.ReadFile(lid)
	require.NoError(t, err)
	require.Equal(t, "0x12\n", string(b))
}

// A file longer than its new contents, such as one an older agent wrote,
// ends up holding exactly the new contents.
func TestWriteInPlaceShortensALongerFile(t *testing.T) {
	t.Parallel()
	full := filepath.Join(t.TempDir(), "symbol_error")
	require.NoError(t, os.WriteFile(full, []byte(strings.Repeat("9", 2*FixedSize)+"\n"), 0o644))
	contents := runtimeContents(RDMA, "ports/1/counters/symbol_error", "1")
	require.NoError(t, writeInPlace(full, contents))
	b, err := os.ReadFile(full)
	require.NoError(t, err)
	require.Equal(t, contents, string(b))
}

// A port's state and its interface's link are run-time values: a fault set
// on them survives a re-render and a restart, and the renderer's seed record
// still gives the boot value to restore when it clears.
func TestPortStateAndLinkAreRuntimeValues(t *testing.T) {
	t.Parallel()
	root := fixture(t)
	down := []struct {
		k         Kind
		name, rel string
		value     string
		boot      string
	}{
		{RDMA, "mlx5_0", "ports/1/state", "1: DOWN", "4: ACTIVE"},
		{RDMA, "mlx5_0", "ports/1/phys_state", "3: Disabled", "5: LinkUp"},
		{Netdev, "ibp1s0", "operstate", "down", "up"},
		{Netdev, "ibp1s0", "carrier", "0", "1"},
	}
	for _, f := range down {
		require.True(t, RuntimeOwned(f.k, f.rel), f.rel)
		require.NoError(t, WriteRuntime(root, f.k, f.name, f.rel, f.value))
	}

	renderFixture(t, root, fixtureNICs("0000:0000:0000:0001"))
	require.NoError(t, Clear(root))
	renderFixture(t, root, fixtureNICs("0000:0000:0000:0001"))

	boot := LoadBootValues(root)
	for _, f := range down {
		v, err := ReadRuntime(root, f.k, f.name, f.rel)
		require.NoError(t, err)
		require.Equal(t, f.value, v, "%s/%s survives a re-render and a restart", f.name, f.rel)
		seed, ok := boot.Value(f.k, f.name, f.rel)
		require.True(t, ok)
		require.Equal(t, f.boot, seed, "%s/%s", f.name, f.rel)
		b, err := os.ReadFile(filepath.Join(root, f.k.classDir(), f.name, f.rel))
		require.NoError(t, err)
		require.Len(t, b, FixedSize, "%s/%s is padded", f.name, f.rel)
	}

	_, ok := boot.Value(RDMA, "mlx5_9", "ports/1/state")
	require.False(t, ok, "an entry that isn't rendered has no boot value")
	_, ok = boot.Value(RDMA, "mlx5_0", "node_guid")
	require.False(t, ok, "a file that isn't a run-time value has no seed")
	_, ok = boot.Value(RDMA, "../infiniband/mlx5_0", "ports/1/state")
	require.False(t, ok, "a name is an entry name, not a path")
}

// WriteServed writes the rendered file and the layer's copy of it, which
// running consumers of the merged /sys read, and leaves both alone when they
// already hold the value. A layer that doesn't hold the file yet is left to
// the agent's next copy.
func TestWriteServedWritesTheLayerCopy(t *testing.T) {
	t.Parallel()
	root := fixture(t)
	const rel = "ports/1/state"
	rendered := filepath.Join(root, ClassInfiniband, "mlx5_0", rel)

	require.NoError(t, WriteServed(root, RDMA, "mlx5_0", rel, "1: DOWN"), "no layer yet")
	v, err := ReadRuntime(root, RDMA, "mlx5_0", rel)
	require.NoError(t, err)
	require.Equal(t, "1: DOWN", v)

	served := filepath.Join(syslayer.Dir(root), "devices/pci0000:00/0000:00:01.0/0000:01:00.0/infiniband/mlx5_0", rel)
	require.NoError(t, os.MkdirAll(filepath.Dir(served), 0o755))
	b, err := os.ReadFile(rendered)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(served, b, 0o644))
	before, err := os.Stat(served)
	require.NoError(t, err)

	require.NoError(t, WriteServed(root, RDMA, "mlx5_0", rel, "4: ACTIVE"))
	for _, p := range []string{rendered, served} {
		b, err := os.ReadFile(p)
		require.NoError(t, err)
		require.Equal(t, runtimeContents(RDMA, rel, "4: ACTIVE"), string(b), p)
	}
	after, err := os.Stat(served)
	require.NoError(t, err)
	require.True(t, os.SameFile(before, after), "the served copy keeps its inode")

	// An unchanged value is not written again.
	stamp := time.Unix(1, 0)
	require.NoError(t, os.Chtimes(served, stamp, stamp))
	require.NoError(t, WriteServed(root, RDMA, "mlx5_0", rel, "4: ACTIVE"))
	after, err = os.Stat(served)
	require.NoError(t, err)
	require.Equal(t, stamp, after.ModTime())

	require.ErrorIs(t, WriteServed(root, RDMA, "mlx5_9", rel, "1: DOWN"), ErrNotRendered)
	require.ErrorContains(t, WriteServed(root, RDMA, "mlx5_0", "node_guid", "x"), "not a run-time value")
}

// A reader polling a port's state while it goes down and up 1,000 times sees
// one whole value or the other on every read, never the tail of the longer
// one after the shorter.
func TestStateReadsAreNeverMixed(t *testing.T) {
	t.Parallel()
	root := fixture(t)
	const rel = "ports/1/state"
	full := filepath.Join(root, ClassInfiniband, "mlx5_0", rel)
	valid := map[string]bool{
		runtimeContents(RDMA, rel, "1: DOWN"):   true,
		runtimeContents(RDMA, rel, "4: ACTIVE"): true,
	}

	stop := make(chan struct{})
	result := make(chan readResult, 1)
	go func() { result <- pollUntil(stop, full, valid) }()
	for i := range 1000 {
		v := "1: DOWN"
		if i%2 == 1 {
			v = "4: ACTIVE"
		}
		require.NoError(t, WriteServed(root, RDMA, "mlx5_0", rel, v))
	}
	close(stop)
	got := <-result
	require.Empty(t, got.bad, "a reader saw a mixed value")
	require.Positive(t, got.reads)
}

// readResult is what pollUntil saw: how many whole values it read, and the
// first read that wasn't one, if any.
type readResult struct {
	reads int
	bad   string
}

// pollUntil reads full until stop closes or a read returns contents valid
// doesn't hold.
func pollUntil(stop <-chan struct{}, full string, valid map[string]bool) readResult {
	var r readResult
	for {
		select {
		case <-stop:
			return r
		default:
		}
		b, err := os.ReadFile(full)
		if err != nil || !valid[string(b)] {
			r.bad = fmt.Sprintf("%q (%v)", b, err)
			return r
		}
		r.reads++
	}
}
