// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package netdev

import (
	"errors"
	"fmt"
	"net"
	"os"
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"
)

// newNetNS creates a network namespace and returns a handle to it, leaving
// every thread of the process where it was.
func newNetNS() (netns.NsHandle, error) {
	type result struct {
		ns  netns.NsHandle
		err error
	}
	ch := make(chan result, 1)
	go func() {
		// The thread stays locked on every error: one that may be left in
		// another namespace must exit with this goroutine, not run others.
		runtime.LockOSThread()
		orig, err := netns.Get()
		if err != nil {
			ch <- result{err: err}
			return
		}
		defer func() { _ = orig.Close() }() // a read-only handle; nothing is lost if closing it fails
		ns, err := netns.New()
		if err != nil {
			ch <- result{err: err}
			return
		}
		if err := netns.Set(orig); err != nil {
			_ = ns.Close() // the error to report is the failed return
			ch <- result{err: err}
			return
		}
		runtime.UnlockOSThread()
		ch <- result{ns: ns}
	}()
	r := <-ch
	return r.ns, r.err
}

// testNode opens a fresh network namespace that stands in for the node's, or
// a pod's, so the test never touches the host's links. Needs root.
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

// lldpListener opens, in ns, a socket that receives the LLDP frames arriving
// on the link with index ifindex there.
func lldpListener(t *testing.T, ns netns.NsHandle, ifindex int) int {
	t.Helper()
	fd := -1
	require.NoError(t, inNetNS(ns, func() error {
		var err error
		fd, err = unix.Socket(unix.AF_PACKET, unix.SOCK_RAW|unix.SOCK_CLOEXEC, int(htons(ethTypeLLDP)))
		return err
	}))
	t.Cleanup(func() { _ = unix.Close(fd) }) // a socket only this test reads
	require.NoError(t, unix.Bind(fd, &unix.SockaddrLinklayer{Protocol: htons(ethTypeLLDP), Ifindex: ifindex}))
	require.NoError(t, unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &unix.Timeval{Sec: 5}))
	return fd
}

// standinMAC is the MAC of the stand-in switch port cabled to enp3s0f0np0,
// written out so a change to how it is derived fails the tests.
const standinMAC = "22:4c:92:e7:92:59"

// receiveLLDP returns the neighbor in the next LLDP frame fd receives, and
// checks that the frame comes from the MAC from.
func receiveLLDP(t *testing.T, fd int, from string) neighbor {
	t.Helper()
	buf := make([]byte, 1500)
	n, _, err := unix.Recvfrom(fd, buf, 0)
	require.NoError(t, err)
	frame := buf[:n]
	require.Equal(t, []byte{0x01, 0x80, 0xc2, 0x00, 0x00, 0x0e}, frame[:6], "nearest-bridge group address")
	require.Equal(t, from, net.HardwareAddr(frame[6:12]).String(), "stand-in switch port's MAC")
	require.Equal(t, []byte{0x88, 0xcc}, frame[12:14], "LLDP EtherType")
	nb, ttl, err := decodeLLDPDU(frame[14:])
	require.NoError(t, err)
	require.EqualValues(t, 120, ttl)
	return nb
}

func operUp(h *netlink.Handle, name string) func() bool {
	return func() bool {
		l, err := h.LinkByName(name)
		return err == nil && l.Attrs().OperState == netlink.OperUp
	}
}

// waitEvent waits for an event that match accepts.
func waitEvent(t *testing.T, events chan linkEvent, match func(linkEvent) bool, msg string) {
	t.Helper()
	require.Eventually(t, func() bool {
		for {
			select {
			case ev := <-events:
				if match(ev) {
					return true
				}
			default:
				return false
			}
		}
	}, 10*time.Second, 10*time.Millisecond, msg)
}

func TestKernelLinksCreateATapUpWithTheDeclaredNameMACAndAlias(t *testing.T) {
	t.Parallel()
	k, node, events := openTestLinks(t)

	require.NoError(t, k.Create("enp3s0f0np0", "02:00:00:00:00:01", true))

	l, err := node.LinkByName("enp3s0f0np0")
	require.NoError(t, err)
	require.Equal(t, "tuntap", l.Type(), "dranet's default filter keeps it")
	require.Equal(t, netlink.TUNTAP_MODE_TAP, l.(*netlink.Tuntap).Mode)
	require.Equal(t, "02:00:00:00:00:01", l.Attrs().HardwareAddr.String())
	require.Equal(t, alias, l.Attrs().Alias)
	require.NotZero(t, l.Attrs().Flags&net.FlagUp)
	require.Eventually(t, operUp(node, "enp3s0f0np0"), 5*time.Second, 10*time.Millisecond,
		"the carrier kick makes its operstate up, not unknown")
	waitEvent(t, events, func(ev linkEvent) bool { return ev.Name == "enp3s0f0np0" && ev.Up }, "no event for the port coming up")

	got, err := k.List()
	require.NoError(t, err)
	require.Equal(t, map[string]link{"enp3s0f0np0": {MAC: "02:00:00:00:00:01", Held: true}}, got)
}

// A link with a port's name is Mokka's only if it carries the alias and is a
// tap or a veth; any other is left as it is, even one that appears between
// Create's check and the tap being made.
func TestKernelLinksLeaveForeignLinksAlone(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, typ string
		link      netlink.Link
		alias     bool
	}{
		{name: "dummy", typ: "dummy", link: &netlink.Dummy{}},
		{name: "dummy with the alias", typ: "dummy", link: &netlink.Dummy{}, alias: true},
		{name: "veth", typ: "veth", link: &netlink.Veth{PeerName: "cni0"}},
		{name: "tap", typ: "tuntap", link: &netlink.Tuntap{Mode: netlink.TUNTAP_MODE_TAP}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			k, node, _ := openTestLinks(t)
			tc.link.Attrs().Name = "enp3s0f0np0"
			// From a thread in the namespace: a tap is made where
			// /dev/net/tun is opened, whatever the handle's namespace.
			require.NoError(t, inNetNS(k.nodeNS, func() error { return netlink.LinkAdd(tc.link) }))
			if tap, ok := tc.link.(*netlink.Tuntap); ok {
				for _, f := range tap.Fds {
					require.NoError(t, f.Close()) // the tap is persistent
				}
			}
			l, err := node.LinkByName("enp3s0f0np0")
			require.NoError(t, err)
			if tc.alias {
				require.NoError(t, node.LinkSetAlias(l, alias))
			}

			require.ErrorIs(t, k.Create("enp3s0f0np0", "02:00:00:00:00:01", true), errForeignLink)
			require.ErrorIs(t, k.Delete("enp3s0f0np0"), errForeignLink)
			_, err = openTap(k.nodeNS, "enp3s0f0np0")
			require.ErrorIs(t, err, errForeignLink, "the tap is made only under a free name")
			l, err = node.LinkByName("enp3s0f0np0")
			require.NoError(t, err)
			require.Equal(t, tc.typ, l.Type())
			require.NotEqual(t, "02:00:00:00:00:01", l.Attrs().HardwareAddr.String())

			got, err := k.List()
			require.NoError(t, err)
			require.Empty(t, got)
		})
	}
}

// A port whose tap can't be finished, here for a MAC the kernel refuses, is
// not left half-made.
func TestKernelLinksLeaveNoHalfMadePort(t *testing.T) {
	t.Parallel()
	k, node, _ := openTestLinks(t)

	require.Error(t, k.Create("enp3s0f0np0", "01:00:00:00:00:01", true), "a multicast MAC")

	// The tap goes with the descriptor's last reference, which a child
	// another test forks may hold until it execs.
	require.Eventually(t, func() bool {
		_, err := node.LinkByName("enp3s0f0np0")
		return errors.As(err, &netlink.LinkNotFoundError{})
	}, 5*time.Second, 10*time.Millisecond)
	got, err := k.List()
	require.NoError(t, err)
	require.Empty(t, got)
}

// A veth with Mokka's alias, as an agent from before taps made, is listed as
// not held, and creating the port replaces it with a tap.
func TestKernelLinksReplaceAnEarlierAgentsVeth(t *testing.T) {
	t.Parallel()
	k, node, _ := openTestLinks(t)
	require.NoError(t, node.LinkAdd(&netlink.Veth{LinkAttrs: netlink.LinkAttrs{Name: "enp3s0f0np0"}, PeerName: "far0"}))
	l, err := node.LinkByName("enp3s0f0np0")
	require.NoError(t, err)
	require.NoError(t, node.LinkSetAlias(l, alias))
	require.NoError(t, node.LinkSetHardwareAddr(l, net.HardwareAddr{0x02, 0, 0, 0, 0, 0x01}))

	got, err := k.List()
	require.NoError(t, err)
	require.Equal(t, map[string]link{"enp3s0f0np0": {MAC: "02:00:00:00:00:01"}}, got)

	require.NoError(t, k.Create("enp3s0f0np0", "02:00:00:00:00:01", true))
	l, err = node.LinkByName("enp3s0f0np0")
	require.NoError(t, err)
	require.Equal(t, "tuntap", l.Type())
	_, err = node.LinkByName("far0")
	require.ErrorAs(t, err, &netlink.LinkNotFoundError{}, "the veth's other end goes with it")
	got, err = k.List()
	require.NoError(t, err)
	require.Equal(t, map[string]link{"enp3s0f0np0": {MAC: "02:00:00:00:00:01", Held: true}}, got)
}

// A tap something else deletes is reported, both by the node's namespace and
// by its descriptor, and no longer listed.
func TestKernelLinksReportADeletedPort(t *testing.T) {
	t.Parallel()
	k, node, events := openTestLinks(t)
	require.NoError(t, k.Create("enp3s0f0np0", "02:00:00:00:00:01", true))
	l, err := node.LinkByName("enp3s0f0np0")
	require.NoError(t, err)

	require.NoError(t, node.LinkDel(l))

	var fromNode, fromTap bool
	waitEvent(t, events, func(ev linkEvent) bool {
		if ev.Name == "enp3s0f0np0" && ev.Deleted {
			fromNode = fromNode || !ev.Lost
			fromTap = fromTap || ev.Lost
		}
		return fromNode && fromTap
	}, "no deletion event from both the node's namespace and the tap's descriptor")
	got, err := k.List()
	require.NoError(t, err)
	require.Empty(t, got)
}

// A port moved into another namespace, as dranet moves one into a pod, is
// listed as away and keeps its name, MAC and carrier. It hears its switch
// there once it is up, and again in the node's namespace once it is back
// and up; while it is down, frames to it are refused as errPortDown.
func TestKernelLinksFollowAPortMovedAwayAndBack(t *testing.T) {
	t.Parallel()
	k, node, events := openTestLinks(t)
	require.NoError(t, k.Create("enp3s0f0np0", "02:00:00:00:00:01", true))
	require.Eventually(t, operUp(node, "enp3s0f0np0"), 5*time.Second, 10*time.Millisecond)
	podNS, pod := testNode(t)
	pdu := mustLLDPDU(t, "leaf-plane0", "swp1", lldpTTL)
	l, err := node.LinkByName("enp3s0f0np0")
	require.NoError(t, err)

	require.NoError(t, node.LinkSetNsFd(l, int(podNS)))
	waitEvent(t, events, func(ev linkEvent) bool { return ev.Name == "enp3s0f0np0" && ev.Deleted && !ev.Lost },
		"the node namespace reports the port gone")
	got, err := k.List()
	require.NoError(t, err)
	require.Equal(t, map[string]link{"enp3s0f0np0": {Held: true, Away: true}}, got)
	require.ErrorIs(t, k.SendLLDP("enp3s0f0np0", pdu), errPortDown, "a move takes the port down")

	inPod, err := pod.LinkByName("enp3s0f0np0")
	require.NoError(t, err)
	require.Equal(t, "02:00:00:00:00:01", inPod.Attrs().HardwareAddr.String())
	require.Equal(t, alias, inPod.Attrs().Alias)
	require.NoError(t, pod.LinkSetUp(inPod))
	require.Eventually(t, operUp(pod, "enp3s0f0np0"), 5*time.Second, 10*time.Millisecond, "the carrier survives the move")
	fd := lldpListener(t, podNS, inPod.Attrs().Index)
	require.NoError(t, k.SendLLDP("enp3s0f0np0", pdu))
	require.Equal(t, neighbor{Switch: "leaf-plane0", Port: "swp1"}, receiveLLDP(t, fd, standinMAC))

	require.NoError(t, pod.LinkSetNsFd(inPod, int(k.nodeNS)))
	got, err = k.List()
	require.NoError(t, err)
	require.Equal(t, map[string]link{"enp3s0f0np0": {MAC: "02:00:00:00:00:01", Held: true}}, got)
	require.ErrorIs(t, k.SendLLDP("enp3s0f0np0", pdu), errPortDown, "it arrives down")
	l, err = node.LinkByName("enp3s0f0np0")
	require.NoError(t, err)
	require.NoError(t, node.LinkSetUp(l))
	waitEvent(t, events, func(ev linkEvent) bool { return ev.Name == "enp3s0f0np0" && ev.Up }, "no event for the port coming up again")
	require.Eventually(t, operUp(node, "enp3s0f0np0"), 5*time.Second, 10*time.Millisecond)
	fd = lldpListener(t, k.nodeNS, l.Attrs().Index)
	require.NoError(t, k.SendLLDP("enp3s0f0np0", pdu))
	require.Equal(t, neighbor{Switch: "leaf-plane0", Port: "swp1"}, receiveLLDP(t, fd, standinMAC))
}

// Deleting a port that is away removes it from the namespace it is in.
func TestKernelLinksDeleteAPortThatIsAway(t *testing.T) {
	t.Parallel()
	k, node, _ := openTestLinks(t)
	require.NoError(t, k.Create("enp3s0f0np0", "02:00:00:00:00:01", true))
	podNS, pod := testNode(t)
	l, err := node.LinkByName("enp3s0f0np0")
	require.NoError(t, err)
	require.NoError(t, node.LinkSetNsFd(l, int(podNS)))

	require.NoError(t, k.Delete("enp3s0f0np0"))

	// As soon as no child another test forks holds the descriptor.
	require.Eventually(t, func() bool {
		_, err := pod.LinkByName("enp3s0f0np0")
		return errors.As(err, &netlink.LinkNotFoundError{})
	}, 5*time.Second, 10*time.Millisecond)
	got, err := k.List()
	require.NoError(t, err)
	require.Empty(t, got)
}

// A port in a namespace that is deleted, as a pod's is, goes with it: the
// agent is told, and the port is no longer listed, so it is created again.
func TestKernelLinksLoseAPortWhoseNamespaceGoes(t *testing.T) {
	t.Parallel()
	k, node, events := openTestLinks(t)
	require.NoError(t, k.Create("enp3s0f0np0", "02:00:00:00:00:01", true))
	podNS, err := newNetNS()
	require.NoError(t, err)
	l, err := node.LinkByName("enp3s0f0np0")
	require.NoError(t, err)
	require.NoError(t, node.LinkSetNsFd(l, int(podNS)))

	k.mu.Lock()
	held := k.taps["enp3s0f0np0"]
	k.mu.Unlock()
	pdu := mustLLDPDU(t, "leaf-plane0", "swp1", lldpTTL)

	require.NoError(t, podNS.Close()) // the namespace's last reference

	waitEvent(t, events, func(ev linkEvent) bool { return ev.Name == "enp3s0f0np0" && ev.Lost && ev.Deleted },
		"no event for the tap going with its namespace")
	require.ErrorIs(t, k.SendLLDP("enp3s0f0np0", pdu), errPortGone)
	got, err := k.List()
	require.NoError(t, err)
	require.Empty(t, got)
	require.ErrorIs(t, held.f.Close(), os.ErrClosed, "List closes the lost tap's descriptor")
	require.ErrorIs(t, k.SendLLDP("enp3s0f0np0", pdu), errPortGone)
	require.NoError(t, k.Create("enp3s0f0np0", "02:00:00:00:00:01", true))
}

func TestIgnoreGoneDropsOnlyENODEV(t *testing.T) {
	t.Parallel()
	require.NoError(t, ignoreGone(nil))
	require.NoError(t, ignoreGone(fmt.Errorf("netlink: %w", unix.ENODEV)))
	require.ErrorIs(t, ignoreGone(unix.EPERM), unix.EPERM)
}

// Closing the links closes the taps' descriptors, and the kernel deletes
// every tap, one in another namespace too: what a SIGKILLed agent leaves
// behind.
func TestKernelLinksGoWhenClosed(t *testing.T) {
	t.Parallel()
	k, node, _ := openTestLinks(t)
	require.NoError(t, k.Create("enp3s0f0np0", "02:00:00:00:00:01", true))
	require.NoError(t, k.Create("enp3s0f1np1", "02:00:00:00:00:02", true))
	podNS, pod := testNode(t)
	l, err := node.LinkByName("enp3s0f1np1")
	require.NoError(t, err)
	require.NoError(t, node.LinkSetNsFd(l, int(podNS)))

	require.NoError(t, k.Close())

	require.Eventually(t, func() bool {
		_, err0 := node.LinkByName("enp3s0f0np0")
		_, err1 := pod.LinkByName("enp3s0f1np1")
		return errors.As(err0, &netlink.LinkNotFoundError{}) && errors.As(err1, &netlink.LinkNotFoundError{})
	}, 10*time.Second, 20*time.Millisecond)
}

// An LLDPDU written to a port's tap arrives on the port as a frame from the
// stand-in switch port's MAC to the LLDP multicast address.
func TestKernelLinksSendLLDPToThePort(t *testing.T) {
	t.Parallel()
	k, node, _ := openTestLinks(t)
	require.NoError(t, k.Create("enp3s0f0np0", "02:00:00:00:00:01", true))
	l, err := node.LinkByName("enp3s0f0np0")
	require.NoError(t, err)
	fd := lldpListener(t, k.nodeNS, l.Attrs().Index)

	require.NoError(t, k.SendLLDP("enp3s0f0np0", mustLLDPDU(t, "leaf-plane0", "swp1", lldpTTL)))

	require.Equal(t, neighbor{Switch: "leaf-plane0", Port: "swp1"}, receiveLLDP(t, fd, standinMAC))
	require.Error(t, k.SendLLDP("enp3s0f1np1", mustLLDPDU(t, "leaf-plane1", "swp1", lldpTTL)), "no such port")
}

func htons(v uint16) uint16 { return v<<8 | v>>8 }

// SetUp takes a port's tap down and brings it back with its carrier, so
// `ip link` and netlink consumers see the link go and return; a port with no
// link in the node's namespace is left alone.
func TestKernelLinksSetATapDownAndUp(t *testing.T) {
	t.Parallel()
	k, node, _ := openTestLinks(t)
	require.NoError(t, k.Create("enp3s0f0np0", "02:00:00:00:00:01", true))
	require.Eventually(t, operUp(node, "enp3s0f0np0"), 5*time.Second, 10*time.Millisecond)

	require.NoError(t, k.SetUp("enp3s0f0np0", false))
	l, err := node.LinkByName("enp3s0f0np0")
	require.NoError(t, err)
	require.Zero(t, l.Attrs().Flags&net.FlagUp)
	require.NotEqual(t, netlink.OperUp, l.Attrs().OperState)
	require.NoError(t, k.SetUp("enp3s0f0np0", false), "already down")

	require.NoError(t, k.SetUp("enp3s0f0np0", true))
	require.Eventually(t, operUp(node, "enp3s0f0np0"), 5*time.Second, 10*time.Millisecond,
		"the tap's carrier holds while it is down, so it comes back up")
	require.NoError(t, k.SetUp("enp3s0f1np1", false), "no such port")
}

// A tap created down, as for a port a NIC fault holds, shows no up flag, and
// comes up with its link once set up, as when the fault clears.
func TestKernelLinksCreateATapDownThatComesUpLater(t *testing.T) {
	t.Parallel()
	k, node, _ := openTestLinks(t)

	require.NoError(t, k.Create("enp3s0f0np0", "02:00:00:00:00:01", false))

	l, err := node.LinkByName("enp3s0f0np0")
	require.NoError(t, err)
	require.Zero(t, l.Attrs().Flags&net.FlagUp)
	require.NotEqual(t, netlink.OperUp, l.Attrs().OperState)

	require.NoError(t, k.SetUp("enp3s0f0np0", true))
	require.Eventually(t, operUp(node, "enp3s0f0np0"), 5*time.Second, 10*time.Millisecond)
}
