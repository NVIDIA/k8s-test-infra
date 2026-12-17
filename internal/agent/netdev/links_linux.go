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
	"sync"
	"time"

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

// tunDevice is the clone device that makes taps.
const tunDevice = "/dev/net/tun"

// tapReadSize holds the largest frame a tap can transmit: its largest MTU and
// the Ethernet header.
const tapReadSize = 1 << 16

// tapCheckInterval is how long a tap's reader waits for a frame before it asks
// the tap whether it still exists.
const tapCheckInterval = time.Second

// Link types, as netlink reports them. A tap is "tuntap" (kernel kind
// "tun"); "veth" is a port of an agent from before taps.
const (
	typeTap  = "tuntap"
	typeVeth = "veth"
)

// kernelLinks keeps the ports as taps. Each tap is made non-persistent in the
// node's network namespace, and the agent holds its file descriptor for as
// long as the port lives, wherever the tap moves: the kernel deletes a tap
// when its last descriptor closes, even in another namespace, so when the
// agent process goes, even by SIGKILL, its ports go with it.
//
// A tap's descriptor is its far end: what the agent writes to it the port
// receives, and what the port transmits the agent reads.
type kernelLinks struct {
	nodeNS netns.NsHandle
	node   *netlink.Handle
	events chan<- linkEvent
	// done stops the link watch and the taps' readers.
	done chan struct{}

	mu   sync.Mutex
	taps map[string]*tap
}

// tap is a port's tap as the agent holds it.
type tap struct {
	name string
	f    *os.File
}

// openLinks opens the node's network namespace at nodeNSPath and watches it
// for changes to links, which it sends to events without blocking.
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
	k := &kernelLinks{nodeNS: nodeNS, events: events, done: make(chan struct{}), taps: map[string]*tap{}}
	defer func() {
		if err != nil {
			_ = k.Close() // the open error is what the caller needs; Close only releases what was opened
		}
	}()
	if k.node, err = netlink.NewHandleAt(k.nodeNS); err != nil {
		return nil, fmt.Errorf("netlink in the node's network namespace: %w", err)
	}
	if err := k.watch(); err != nil {
		return nil, fmt.Errorf("watch links in the node's network namespace: %w", err)
	}
	return k, nil
}

// inNetNS runs fn on a thread in ns, leaving every other thread of the
// process where it was.
func inNetNS(ns netns.NsHandle, fn func() error) error {
	errc := make(chan error, 1)
	go func() {
		// The thread stays locked whenever it may be left in another
		// namespace: it then exits with this goroutine, not run others.
		runtime.LockOSThread()
		orig, err := netns.Get()
		if err != nil {
			errc <- err
			return
		}
		defer func() { _ = orig.Close() }() // a read-only handle; nothing is lost if closing it fails
		if err := netns.Set(ns); err != nil {
			errc <- err
			return
		}
		ferr := fn()
		if err := netns.Set(orig); err != nil {
			errc <- errors.Join(ferr, fmt.Errorf("return to the agent's network namespace: %w", err))
			return
		}
		runtime.UnlockOSThread()
		errc <- ferr
	}()
	return <-errc
}

// openTap makes a non-persistent tap named name in ns and returns its
// descriptor, non-blocking so that reads wait in the runtime's poller. A tap
// that already has the name is refused with errForeignLink rather than
// attached to.
func openTap(ns netns.NsHandle, name string) (*os.File, error) {
	fd := -1
	err := inNetNS(ns, func() error {
		// The kernel makes the tap in the namespace of the thread that
		// opens the clone device.
		var err error
		if fd, err = unix.Open(tunDevice, unix.O_RDWR|unix.O_CLOEXEC|unix.O_NONBLOCK, 0); err != nil {
			return fmt.Errorf("open %s: %w", tunDevice, err)
		}
		ifr, err := unix.NewIfreq(name)
		if err != nil {
			return fmt.Errorf("interface name %q: %w", name, err)
		}
		// Without IFF_TUN_EXCL the kernel attaches to a persistent tap
		// of that name, such as one made since Delete looked.
		ifr.SetUint16(unix.IFF_TAP | unix.IFF_NO_PI | unix.IFF_TUN_EXCL)
		err = unix.IoctlIfreq(fd, unix.TUNSETIFF, ifr)
		switch {
		case errors.Is(err, unix.EBUSY):
			return errForeignLink
		case err != nil:
			return fmt.Errorf("make the tap: %w", err)
		}
		return nil
	})
	if err != nil {
		if fd >= 0 {
			_ = unix.Close(fd) // the tap, if made, goes with it; err says why
		}
		return nil, err
	}
	return os.NewFile(uintptr(fd), tunDevice+":"+name), nil
}

// control runs fn on f's descriptor. f.Fd() would switch the descriptor to
// blocking mode, which takes its reads out of the runtime's poller.
func control(f *os.File, fn func(fd int) error) error {
	rc, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var ferr error
	if err := rc.Control(func(fd uintptr) { ferr = fn(int(fd)) }); err != nil {
		return err
	}
	return ferr
}

// kickCarrier turns a tap's carrier off and on. A new tap has its carrier
// before it is registered, so the kernel never works out its operational
// state and reports it unknown; a carrier change makes it up, as a real
// port's is, about a second later. It stays up across namespace moves.
func kickCarrier(f *os.File) error {
	return control(f, func(fd int) error {
		for _, on := range []int{0, 1} {
			if err := unix.IoctlSetPointerInt(fd, unix.TUNSETCARRIER, on); err != nil {
				return fmt.Errorf("set the carrier to %d: %w", on, err)
			}
		}
		return nil
	})
}

// isMokkas is whether l is a link of Mokka's: it carries the alias and is a
// tap, or a veth from an agent before taps.
func isMokkas(l netlink.Link) bool {
	return l.Attrs().Alias == alias && (l.Type() == typeTap || l.Type() == typeVeth)
}

func (k *kernelLinks) List() (map[string]link, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.dropLost()
	all, err := k.node.LinkList()
	if err != nil {
		return nil, fmt.Errorf("list links: %w", err)
	}
	out := map[string]link{}
	for _, l := range all {
		a := l.Attrs()
		if !isMokkas(l) {
			continue
		}
		_, held := k.taps[a.Name]
		out[a.Name] = link{MAC: a.HardwareAddr.String(), Held: held && l.Type() == typeTap}
	}
	// A tap this agent holds that isn't in the node's namespace was moved
	// out of it; dropLost has let go of the deleted ones.
	for n := range k.taps {
		if _, ok := out[n]; !ok {
			out[n] = link{Held: true, Away: true}
		}
	}
	return out, nil
}

// dropLost closes the descriptors of taps the kernel deleted, as it does a
// tap whose namespace is deleted; k.mu is held.
func (k *kernelLinks) dropLost() {
	for n, t := range k.taps {
		if tapGone(t.f) {
			_ = t.f.Close() // the tap is gone; the descriptor holds nothing
			delete(k.taps, n)
		}
	}
}

// tapGone is whether the kernel deleted the tap f was attached to.
func tapGone(f *os.File) bool {
	err := control(f, func(fd int) error {
		ifr, err := unix.NewIfreq("")
		if err != nil {
			return err
		}
		return unix.IoctlIfreq(fd, unix.TUNGETIFF, ifr)
	})
	return errors.Is(err, unix.EBADFD)
}

func (k *kernelLinks) Create(name, mac string, up bool) error {
	hw, err := net.ParseMAC(mac)
	if err != nil {
		return fmt.Errorf("MAC %q: %w", mac, err)
	}
	if err := k.Delete(name); err != nil {
		return err
	}
	f, err := openTap(k.nodeNS, name)
	if err != nil {
		return err
	}
	if err := k.finish(name, hw, f, up); err != nil {
		// Never leave a half-made port behind: closing the descriptor
		// deletes the tap.
		return errors.Join(err, f.Close())
	}
	t := &tap{name: name, f: f}
	k.mu.Lock()
	k.taps[name] = t
	k.mu.Unlock()
	go k.drain(t)
	return nil
}

// finish gives a new tap the port's MAC and Mokka's alias, sets it up unless
// up is false, and turns its carrier off and on, so its operational state
// reads up whenever it is up: a tap created down comes up with its link when
// its fault clears. A carrier that can't be turned is logged, not failed: the
// port works, with its operational state unknown.
func (k *kernelLinks) finish(name string, hw net.HardwareAddr, f *os.File, up bool) error {
	l, err := k.node.LinkByName(name)
	if err != nil {
		return fmt.Errorf("find the tap: %w", err)
	}
	if err := k.node.LinkSetHardwareAddr(l, hw); err != nil {
		return fmt.Errorf("set the tap's MAC: %w", err)
	}
	if err := k.node.LinkSetAlias(l, alias); err != nil {
		return fmt.Errorf("set the tap's alias: %w", err)
	}
	if up {
		if err := k.node.LinkSetUp(l); err != nil {
			return fmt.Errorf("set the tap up: %w", err)
		}
	}
	if err := kickCarrier(f); err != nil {
		zap.L().Warn("network port's operational state stays unknown", zap.String("port", name), zap.Error(err))
	}
	return nil
}

// drain reads and drops what a port transmits, such as lldpd's own LLDPDUs
// and the kernel's IPv6 neighbor discovery, until its descriptor is closed.
// Unread, the frames would wait in the tap's queue until it filled, and the
// kernel would then drop each new one and count it on the port. When the
// kernel deletes the tap, wherever it was, drain reports the port lost. A read
// doesn't always say so: the kernel wakes readers just before it detaches the
// tap, so a read can find no frame and wait again, and once the tap is
// detached the runtime's poller fails reads as not pollable. So every read
// error, and a read that waits tapCheckInterval, asks the tap itself.
func (k *kernelLinks) drain(t *tap) {
	buf := make([]byte, tapReadSize)
	failures := 0
	for {
		_ = t.f.SetReadDeadline(time.Now().Add(tapCheckInterval)) // a pollable descriptor takes deadlines
		_, err := t.f.Read(buf)
		switch {
		case err == nil:
		case errors.Is(err, os.ErrClosed):
			return
		case errors.Is(err, unix.EBADFD) || tapGone(t.f):
			k.lost(t)
			return
		case errors.Is(err, os.ErrDeadlineExceeded):
		default:
			if !k.readFailed(t, err, failures == 0) {
				return
			}
			failures++
		}
	}
}

// readFailed logs a read error that is unexpected, at Warn the first time and
// at Debug after, and waits a second before the next read: the port works, but
// its queue may fill. It returns false once the links are closed.
func (k *kernelLinks) readFailed(t *tap, err error, first bool) bool {
	log := zap.L().Debug
	if first {
		log = zap.L().Warn
	}
	log("reading a network port's tap", zap.String("port", t.name), zap.Error(err))
	select {
	case <-k.done:
		return false
	case <-time.After(time.Second):
		return true
	}
}

// lost reports t's port lost, without blocking.
func (k *kernelLinks) lost(t *tap) {
	select {
	case k.events <- linkEvent{Name: t.name, Lost: true, Deleted: true}:
	default:
		// The periodic check finds the port missing.
	}
}

func (k *kernelLinks) SetUp(name string, up bool) error {
	l, err := k.lookup(name)
	if err != nil || l == nil {
		return err
	}
	if !isMokkas(l) {
		return errForeignLink
	}
	if (l.Attrs().Flags&net.FlagUp != 0) == up {
		return nil
	}
	if up {
		err = k.node.LinkSetUp(l)
	} else {
		err = k.node.LinkSetDown(l)
	}
	if err != nil {
		return fmt.Errorf("set the tap up=%t: %w", up, err)
	}
	return nil
}

func (k *kernelLinks) Delete(name string) error {
	l, err := k.lookup(name)
	if err != nil {
		return err
	}
	if l != nil && !isMokkas(l) {
		return errForeignLink
	}
	if err := k.release(name); err != nil {
		return err
	}
	if l == nil {
		return nil
	}
	// What is left under the name is a link of Mokka's this agent doesn't
	// hold: a veth of an agent from before taps, whose far end goes with
	// it, or another agent's tap.
	if l, err = k.lookup(name); err != nil || l == nil {
		return err
	}
	if !isMokkas(l) {
		return errForeignLink
	}
	if err := ignoreGone(k.node.LinkDel(l)); err != nil {
		return fmt.Errorf("delete link: %w", err)
	}
	return nil
}

// lookup returns the link named name in the node's namespace; nil if there
// is none.
func (k *kernelLinks) lookup(name string) (netlink.Link, error) {
	l, err := k.node.LinkByName(name)
	switch {
	case errors.As(err, &netlink.LinkNotFoundError{}):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("find link: %w", err)
	}
	return l, nil
}

// release closes the descriptor of the port's tap this agent holds, which
// deletes the tap wherever it is; one it doesn't hold is not an error.
func (k *kernelLinks) release(name string) error {
	k.mu.Lock()
	t := k.taps[name]
	delete(k.taps, name)
	k.mu.Unlock()
	if t == nil {
		return nil
	}
	if err := t.f.Close(); err != nil {
		return fmt.Errorf("close the tap: %w", err)
	}
	return nil
}

// ignoreGone drops the kernel's ENODEV, which LinkDel returns, rather than
// LinkNotFoundError, for a link that went after it was looked up, such as one
// of an agent that just exited.
func ignoreGone(err error) error {
	if errors.Is(err, unix.ENODEV) {
		return nil
	}
	return err
}

func (k *kernelLinks) SendLLDP(name string, pdu []byte) error {
	k.mu.Lock()
	t := k.taps[name]
	k.mu.Unlock()
	if t == nil {
		return fmt.Errorf("no tap for port %s: %w", name, errPortGone)
	}
	_, err := t.f.Write(lldpFrame(switchPortMAC(name), pdu))
	switch {
	case errors.Is(err, unix.EIO):
		// The kernel refuses frames for a tap that isn't up.
		return errPortDown
	case errors.Is(err, unix.EBADFD), errors.Is(err, os.ErrClosed):
		// The kernel deleted the tap, or the port is being deleted.
		return errPortGone
	case err != nil:
		return fmt.Errorf("write to the tap: %w", err)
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
	k.mu.Lock()
	taps := k.taps
	k.taps = map[string]*tap{}
	k.mu.Unlock()
	var errs []error
	for _, t := range taps {
		errs = append(errs, t.f.Close())
	}
	if k.node != nil {
		k.node.Close()
	}
	return errors.Join(append(errs, closeNS(k.nodeNS))...)
}

func closeNS(ns netns.NsHandle) error {
	if !ns.IsOpen() {
		return nil
	}
	return ns.Close()
}

// watch sends each change to a link in the node's namespace to events until
// Close, dropping it when events is full: the next reconcile still finds the
// link as it is.
func (k *kernelLinks) watch() error {
	updates := make(chan netlink.LinkUpdate, 64)
	err := netlink.LinkSubscribeWithOptions(updates, k.done, netlink.LinkSubscribeOptions{
		Namespace: &k.nodeNS,
		ErrorCallback: func(err error) {
			select {
			case <-k.done:
			default:
				zap.L().Warn("watching network ports", zap.Error(err))
			}
		},
	})
	if err != nil {
		return err
	}
	go k.forward(updates)
	return nil
}

// forward turns the link updates into events until updates closes.
func (k *kernelLinks) forward(updates <-chan netlink.LinkUpdate) {
	// running holds the links up with a carrier, so a link's own changes,
	// such as lldpd joining a multicast group on it, aren't taken for it
	// coming up.
	running := map[string]bool{}
	for u := range updates {
		name := u.Attrs().Name
		deleted := u.Header.Type == unix.RTM_DELLINK
		now := !deleted && u.Flags&unix.IFF_RUNNING != 0
		ev := linkEvent{Name: name, Deleted: deleted, Up: now && !running[name]}
		if now {
			running[name] = true
		} else {
			delete(running, name)
		}
		select {
		case k.events <- ev:
		default:
		}
	}
	select {
	case <-k.done:
	default:
		zap.L().Warn("stopped watching network ports; a deleted port comes back on the next check")
	}
}
