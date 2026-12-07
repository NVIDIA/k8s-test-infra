// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package netdev

import (
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"
)

// testNode opens a fresh network namespace that stands in for the node's, so
// the test never touches the host's links. Needs root.
func testNode(t *testing.T) (netns.NsHandle, *netlink.Handle) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("needs root to create network namespaces; run make test-privileged")
	}
	ns, err := newNetNS()
	require.NoError(t, err)
	nsForTest, err := netns.GetFromPath(nsPath(ns))
	require.NoError(t, err)
	h, err := netlink.NewHandleAt(nsForTest)
	require.NoError(t, err)
	t.Cleanup(func() {
		h.Close()
		_ = nsForTest.Close()
	})
	return ns, h
}

func nsPath(ns netns.NsHandle) string { return "/proc/self/fd/" + strconv.Itoa(int(ns)) }

func openTestLinks(t *testing.T) (*kernelLinks, *netlink.Handle, chan linkEvent) {
	t.Helper()
	nodeNS, node := testNode(t)
	events := make(chan linkEvent, 64)
	l, err := openLinksIn(nodeNS, events)
	require.NoError(t, err)
	k := l.(*kernelLinks)
	t.Cleanup(func() { _ = k.Close() })
	return k, node, events
}

func TestKernelLinksCreateAPairWithTheNodeEndUp(t *testing.T) {
	t.Parallel()
	k, node, _ := openTestLinks(t)

	require.NoError(t, k.Create("enp3s0f0np0", "02:00:00:00:00:01"))

	l, err := node.LinkByName("enp3s0f0np0")
	require.NoError(t, err)
	require.Equal(t, "veth", l.Type())
	require.Equal(t, "02:00:00:00:00:01", l.Attrs().HardwareAddr.String())
	require.Equal(t, alias, l.Attrs().Alias)
	require.Eventually(t, func() bool {
		l, err := node.LinkByName("enp3s0f0np0")
		return err == nil && l.Attrs().OperState == netlink.OperUp
	}, 5*time.Second, 10*time.Millisecond, "both ends up give the node end a carrier")

	far, err := k.far.LinkByName("enp3s0f0np0")
	require.NoError(t, err, "the far end has the port's name in the far namespace")
	require.NotZero(t, far.Attrs().Flags&net.FlagUp, "the far end is up")

	got, err := k.List()
	require.NoError(t, err)
	require.Equal(t, map[string]link{"enp3s0f0np0": {MAC: "02:00:00:00:00:01", Paired: true}}, got)
}

func TestKernelLinksLeaveForeignLinksAlone(t *testing.T) {
	t.Parallel()
	k, node, _ := openTestLinks(t)
	require.NoError(t, node.LinkAdd(&netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "enp3s0f0np0"}}))

	require.ErrorIs(t, k.Create("enp3s0f0np0", "02:00:00:00:00:01"), errForeignLink)
	require.ErrorIs(t, k.Delete("enp3s0f0np0"), errForeignLink)
	l, err := node.LinkByName("enp3s0f0np0")
	require.NoError(t, err)
	require.Equal(t, "dummy", l.Type())

	got, err := k.List()
	require.NoError(t, err)
	require.Empty(t, got)
}

func TestKernelLinksReportADeletedPort(t *testing.T) {
	t.Parallel()
	k, node, events := openTestLinks(t)
	require.NoError(t, k.Create("enp3s0f0np0", "02:00:00:00:00:01"))
	l, err := node.LinkByName("enp3s0f0np0")
	require.NoError(t, err)

	require.NoError(t, node.LinkDel(l))

	require.Eventually(t, func() bool {
		for {
			select {
			case ev := <-events:
				if ev.Name == "enp3s0f0np0" && ev.Deleted {
					return true
				}
			default:
				return false
			}
		}
	}, 5*time.Second, 10*time.Millisecond, "no deletion event")
}

// A port whose node end moves to another namespace, as dranet moves one into
// a pod, is listed as away, and deleting it removes the pair from there.
func TestKernelLinksListAPortMovedAwayAndDeleteIt(t *testing.T) {
	t.Parallel()
	k, node, events := openTestLinks(t)
	require.NoError(t, k.Create("enp3s0f0np0", "02:00:00:00:00:01"))
	podNS, pod := testNode(t)
	l, err := node.LinkByName("enp3s0f0np0")
	require.NoError(t, err)

	require.NoError(t, node.LinkSetNsFd(l, int(podNS)))
	require.Eventually(t, func() bool {
		select {
		case ev := <-events:
			return ev.Name == "enp3s0f0np0" && ev.Deleted && !ev.Far
		default:
			return false
		}
	}, 5*time.Second, time.Millisecond, "the node namespace reports the port gone")
	got, err := k.List()
	require.NoError(t, err)
	require.Equal(t, map[string]link{"enp3s0f0np0": {Paired: true, Away: true}}, got)

	require.NoError(t, k.Delete("enp3s0f0np0"))
	_, err = pod.LinkByName("enp3s0f0np0")
	require.ErrorAs(t, err, &netlink.LinkNotFoundError{}, "the pod's end goes with the pair")
	got, err = k.List()
	require.NoError(t, err)
	require.Empty(t, got)
}

func TestIgnoreGoneDropsOnlyENODEV(t *testing.T) {
	t.Parallel()
	require.NoError(t, ignoreGone(nil))
	require.NoError(t, ignoreGone(fmt.Errorf("netlink: %w", unix.ENODEV)))
	require.ErrorIs(t, ignoreGone(unix.EPERM), unix.EPERM)
}

// Closing the links releases the far ends' namespace, and the kernel takes
// every pair with it: what a SIGKILLed agent leaves behind.
func TestKernelLinksGoWithTheFarNamespace(t *testing.T) {
	t.Parallel()
	k, node, _ := openTestLinks(t)
	require.NoError(t, k.Create("enp3s0f0np0", "02:00:00:00:00:01"))
	require.NoError(t, k.Create("enp3s0f1np1", "02:00:00:00:00:02"))

	require.NoError(t, k.Close())

	require.Eventually(t, func() bool {
		for _, n := range []string{"enp3s0f0np0", "enp3s0f1np1"} {
			if _, err := node.LinkByName(n); !errors.As(err, &netlink.LinkNotFoundError{}) {
				return false
			}
		}
		return true
	}, 10*time.Second, 20*time.Millisecond)
}

// An LLDPDU sent on the far end arrives on the node end as a frame from the
// far end's MAC to the LLDP multicast address.
func TestKernelLinksSendLLDPToTheNodeEnd(t *testing.T) {
	t.Parallel()
	k, node, _ := openTestLinks(t)
	require.NoError(t, k.Create("enp3s0f0np0", "02:00:00:00:00:01"))
	l, err := node.LinkByName("enp3s0f0np0")
	require.NoError(t, err)
	fd, err := packetSocketIn(k.nodeNS)
	require.NoError(t, err)
	defer func() { _ = unix.Close(fd) }()
	require.NoError(t, unix.Bind(fd, &unix.SockaddrLinklayer{Protocol: htons(ethTypeLLDP), Ifindex: l.Attrs().Index}))
	require.NoError(t, unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &unix.Timeval{Sec: 5}))
	require.Eventually(t, func() bool {
		l, err := node.LinkByName("enp3s0f0np0")
		return err == nil && l.Attrs().OperState == netlink.OperUp
	}, 5*time.Second, 10*time.Millisecond)

	require.NoError(t, k.SendLLDP("enp3s0f0np0", mustLLDPDU(t, "leaf-plane0", "swp1", lldpTTL)))

	buf := make([]byte, 1500)
	n, _, err := unix.Recvfrom(fd, buf, 0)
	require.NoError(t, err)
	frame := buf[:n]
	far, err := k.far.LinkByName("enp3s0f0np0")
	require.NoError(t, err)
	require.Equal(t, []byte{0x01, 0x80, 0xc2, 0x00, 0x00, 0x0e}, frame[:6], "nearest-bridge group address")
	require.Equal(t, []byte(far.Attrs().HardwareAddr), frame[6:12])
	require.Equal(t, []byte{0x88, 0xcc}, frame[12:14], "LLDP EtherType")
	nb, ttl, err := decodeLLDPDU(frame[14:])
	require.NoError(t, err)
	require.Equal(t, neighbor{Switch: "leaf-plane0", Port: "swp1"}, nb)
	require.EqualValues(t, lldpTTL, ttl)

	require.Error(t, k.SendLLDP("enp3s0f1np1", mustLLDPDU(t, "leaf-plane1", "swp1", lldpTTL)), "no such port")
}

func htons(v uint16) uint16 { return v<<8 | v>>8 }
