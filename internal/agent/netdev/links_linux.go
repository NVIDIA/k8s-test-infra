// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package netdev

import (
	"errors"
	"fmt"
	"net"
	"runtime"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"go.uber.org/zap"
	"golang.org/x/sys/unix"

	"github.com/NVIDIA/k8s-test-infra/internal/syslayer"
)

// alias marks the links Mokka owns, so it never touches any other link.
// sys-overlay reads the same alias to tell a simulated port's interface from
// a host link of that name.
const alias = syslayer.PortAlias

// kernelLinks keeps the ports as veth pairs. The far ends' namespace has no
// name and no mount: the handles here are all that keep it, so when the agent
// process goes, even by SIGKILL, the kernel removes it and every pair with it.
type kernelLinks struct {
	nodeNS, farNS netns.NsHandle
	node, far     *netlink.Handle
	// packet is an AF_PACKET socket in the far ends' namespace that sends
	// the switches' LLDP frames and receives nothing; -1 when closed.
	packet int
	// done stops the link watch.
	done chan struct{}
}

// openLinks opens the node's network namespace at nodeNSPath, creates the
// far ends' namespace, and watches both for changes to links, which it sends
// to events without blocking.
func openLinks(nodeNSPath string, events chan<- linkEvent) (links, error) {
	nodeNS, err := netns.GetFromPath(nodeNSPath)
	if err != nil {
		return nil, fmt.Errorf("open the node's network namespace %s: %w", nodeNSPath, err)
	}
	return openLinksIn(nodeNS, events)
}

// openLinksIn is openLinks for a node namespace already open; it takes over
// nodeNS.
func openLinksIn(nodeNS netns.NsHandle, events chan<- linkEvent) (_ links, err error) {
	k := &kernelLinks{nodeNS: nodeNS, farNS: netns.None(), packet: -1, done: make(chan struct{})}
	defer func() {
		if err != nil {
			_ = k.Close() // the open error is what the caller needs; Close only releases what was opened
		}
	}()
	if k.farNS, err = newNetNS(); err != nil {
		return nil, fmt.Errorf("create the far ends' network namespace: %w", err)
	}
	if k.node, err = netlink.NewHandleAt(k.nodeNS); err != nil {
		return nil, fmt.Errorf("netlink in the node's network namespace: %w", err)
	}
	if k.far, err = netlink.NewHandleAt(k.farNS); err != nil {
		return nil, fmt.Errorf("netlink in the far ends' network namespace: %w", err)
	}
	if k.packet, err = packetSocketIn(k.farNS); err != nil {
		return nil, fmt.Errorf("LLDP socket in the far ends' network namespace: %w", err)
	}
	if err := k.watch(k.nodeNS, false, events); err != nil {
		return nil, fmt.Errorf("watch links in the node's network namespace: %w", err)
	}
	if err := k.watch(k.farNS, true, events); err != nil {
		return nil, fmt.Errorf("watch links in the far ends' network namespace: %w", err)
	}
	return k, nil
}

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
			_ = ns.Close() // the failed return is the error to report; this thread exits with the goroutine
			ch <- result{err: fmt.Errorf("return to the agent's network namespace: %w", err)}
			return
		}
		runtime.UnlockOSThread()
		ch <- result{ns: ns}
	}()
	r := <-ch
	return r.ns, r.err
}

// packetSocketIn opens an AF_PACKET socket in ns. Its protocol is 0, so it
// sends and never receives.
func packetSocketIn(ns netns.NsHandle) (int, error) {
	type result struct {
		fd  int
		err error
	}
	ch := make(chan result, 1)
	go func() {
		// As in newNetNS, a thread that may be left in ns exits with this
		// goroutine.
		runtime.LockOSThread()
		orig, err := netns.Get()
		if err != nil {
			ch <- result{fd: -1, err: err}
			return
		}
		defer func() { _ = orig.Close() }() // a read-only handle; nothing is lost if closing it fails
		if err := netns.Set(ns); err != nil {
			ch <- result{fd: -1, err: err}
			return
		}
		fd, serr := unix.Socket(unix.AF_PACKET, unix.SOCK_RAW|unix.SOCK_CLOEXEC, 0)
		if err := netns.Set(orig); err != nil {
			if serr == nil {
				_ = unix.Close(fd) // the namespace error is the one to report; the fd is unused
			}
			ch <- result{fd: -1, err: fmt.Errorf("return to the agent's network namespace: %w", err)}
			return
		}
		runtime.UnlockOSThread()
		if serr != nil {
			fd = -1
		}
		ch <- result{fd: fd, err: serr}
	}()
	r := <-ch
	return r.fd, r.err
}

func (k *kernelLinks) List() (map[string]link, error) {
	all, err := k.node.LinkList()
	if err != nil {
		return nil, fmt.Errorf("list links: %w", err)
	}
	farAll, err := k.far.LinkList()
	if err != nil {
		return nil, fmt.Errorf("list far ends: %w", err)
	}
	far := map[string]bool{}
	for _, l := range farAll {
		if l.Type() == "veth" {
			far[l.Attrs().Name] = true
		}
	}
	out := map[string]link{}
	for _, l := range all {
		a := l.Attrs()
		if a.Alias != alias || l.Type() != "veth" {
			continue
		}
		out[a.Name] = link{MAC: a.HardwareAddr.String(), Paired: far[a.Name]}
	}
	// Deleting either end of a pair deletes both, so a far end without its
	// node end means the node end moved to another namespace.
	for n := range far {
		if _, ok := out[n]; !ok {
			out[n] = link{Paired: true, Away: true}
		}
	}
	return out, nil
}

func (k *kernelLinks) Create(name, mac string) error {
	hw, err := net.ParseMAC(mac)
	if err != nil {
		return fmt.Errorf("MAC %q: %w", mac, err)
	}
	if err := k.Delete(name); err != nil {
		return err
	}
	// The far end takes the port's name too, so it is found by name on both
	// sides; the namespaces keep the two apart.
	veth := &netlink.Veth{
		LinkAttrs:     netlink.LinkAttrs{Name: name, HardwareAddr: hw},
		PeerName:      name,
		PeerNamespace: netlink.NsFd(k.farNS),
	}
	if err := k.node.LinkAdd(veth); err != nil {
		return fmt.Errorf("add veth: %w", err)
	}
	if err := k.finish(name); err != nil {
		// Never leave a half-made port behind. This pair is the one just
		// made, so it goes whether or not its alias was set.
		if l, lerr := k.node.LinkByName(name); lerr == nil {
			err = errors.Join(err, k.node.LinkDel(l))
		}
		return err
	}
	return nil
}

// finish marks a new pair's node end as Mokka's and sets both ends up; the
// node end has a carrier once both are. The kernel ignores an alias given
// when the pair is created.
func (k *kernelLinks) finish(name string) error {
	node, err := k.node.LinkByName(name)
	if err != nil {
		return fmt.Errorf("find the node end: %w", err)
	}
	if err := k.node.LinkSetAlias(node, alias); err != nil {
		return fmt.Errorf("set the node end's alias: %w", err)
	}
	far, err := k.far.LinkByName(name)
	if err != nil {
		return fmt.Errorf("find the far end: %w", err)
	}
	if err := k.far.LinkSetUp(far); err != nil {
		return fmt.Errorf("set the far end up: %w", err)
	}
	if err := k.node.LinkSetUp(node); err != nil {
		return fmt.Errorf("set the node end up: %w", err)
	}
	return nil
}

func (k *kernelLinks) Delete(name string) error {
	l, err := k.node.LinkByName(name)
	if errors.As(err, &netlink.LinkNotFoundError{}) {
		return k.deleteAway(name)
	}
	if err != nil {
		return fmt.Errorf("find link: %w", err)
	}
	if l.Attrs().Alias != alias || l.Type() != "veth" {
		return errForeignLink
	}
	// Deleting one end of a pair deletes both.
	if err := ignoreGone(k.node.LinkDel(l)); err != nil {
		return fmt.Errorf("delete link: %w", err)
	}
	return nil
}

// ignoreGone drops the kernel's ENODEV, which LinkDel returns, rather than
// LinkNotFoundError, for a link that went after it was looked up, such as one
// in the namespace of an agent that just exited.
func ignoreGone(err error) error {
	if errors.Is(err, unix.ENODEV) {
		return nil
	}
	return err
}

// deleteAway deletes the pair of a port whose node end is in another
// namespace, through its far end.
func (k *kernelLinks) deleteAway(name string) error {
	l, err := k.far.LinkByName(name)
	if errors.As(err, &netlink.LinkNotFoundError{}) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("find the far end: %w", err)
	}
	if err := ignoreGone(k.far.LinkDel(l)); err != nil {
		return fmt.Errorf("delete the far end: %w", err)
	}
	return nil
}

func (k *kernelLinks) SendLLDP(name string, pdu []byte) error {
	far, err := k.far.LinkByName(name)
	if err != nil {
		return fmt.Errorf("find the far end: %w", err)
	}
	a := far.Attrs()
	frame := lldpFrame(a.HardwareAddr, pdu)
	addr := &unix.SockaddrLinklayer{Ifindex: a.Index, Halen: 6}
	copy(addr.Addr[:], lldpMulticast)
	if err := unix.Sendto(k.packet, frame, 0, addr); err != nil {
		return fmt.Errorf("send on the far end: %w", err)
	}
	return nil
}

func (k *kernelLinks) Close() error {
	select {
	case <-k.done:
		return nil
	default:
	}
	close(k.done)
	var errs []error
	if k.packet >= 0 {
		errs = append(errs, unix.Close(k.packet))
		k.packet = -1
	}
	if k.node != nil {
		k.node.Close()
	}
	if k.far != nil {
		k.far.Close()
	}
	return errors.Join(append(errs, closeNS(k.farNS), closeNS(k.nodeNS))...)
}

func closeNS(ns netns.NsHandle) error {
	if !ns.IsOpen() {
		return nil
	}
	return ns.Close()
}

// watch sends each change to a link in ns to events until Close, dropping
// it when events is full: the next reconcile still finds the link as it is.
func (k *kernelLinks) watch(ns netns.NsHandle, far bool, events chan<- linkEvent) error {
	updates := make(chan netlink.LinkUpdate, 64)
	err := netlink.LinkSubscribeWithOptions(updates, k.done, netlink.LinkSubscribeOptions{
		Namespace: &ns,
		ErrorCallback: func(err error) {
			select {
			case <-k.done:
			default:
				zap.L().Warn("watching network ports", zap.Bool("far", far), zap.Error(err))
			}
		},
	})
	if err != nil {
		return err
	}
	go func() {
		for u := range updates {
			ev := linkEvent{
				Name:    u.Attrs().Name,
				Far:     far,
				Deleted: u.Header.Type == unix.RTM_DELLINK,
				Running: u.Flags&unix.IFF_RUNNING != 0,
			}
			select {
			case events <- ev:
			default:
			}
		}
		select {
		case <-k.done:
		default:
			zap.L().Warn("stopped watching network ports; a deleted port comes back on the next check", zap.Bool("far", far))
		}
	}()
	return nil
}
