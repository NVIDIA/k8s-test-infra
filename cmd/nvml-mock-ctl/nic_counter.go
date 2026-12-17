// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/urfave/cli/v3"

	"github.com/NVIDIA/k8s-test-infra/internal/nic/faults"
	"github.com/NVIDIA/k8s-test-infra/internal/nicsysfs"
)

// The counter command's actions; exactly one is given.
var counterActions = []string{"value", "add", "rate", "clear", "reset"}

func nicCounterCommand() *cli.Command {
	return &cli.Command{
		Name:  "counter",
		Usage: "set, add to, grow, stop or reset one counter of an RDMA port or an interface",
		Description: "A counter only goes up, as on real hardware: --value takes a value at least the current one,\n" +
			"and --clear stops the growth and keeps the value. --reset ends the counter's fault and gives it back 0,\n" +
			"as a driver reload would; 'nic clear' does that for every counter. --value and --add keep any growth.\n" +
			"A port counter stops at the width the kernel reads it at, as on hardware (link_downed at 255).\n" +
			"A port's counter is in its counters/ or hw_counters/ folder; an interface's is carrier_changes or in statistics/.",
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "device", Usage: "RDMA device, such as mlx5_0, whose port's counter changes"},
			&cli.IntFlag{Name: "port", Usage: "port number of --device", Value: 1},
			&cli.StringFlag{Name: "netdev", Usage: "interface, such as enp3s0f0np0, whose counter changes, instead of --device"},
			&cli.StringFlag{Name: "name", Usage: "counter, such as symbol_error or carrier_changes", Required: true},
			&cli.Uint64Flag{Name: "value", Usage: "set the counter to this value, at least its current one and at most its maximum"},
			&cli.Uint64Flag{Name: "add", Usage: "add this to the counter, once"},
			&cli.FloatFlag{Name: "rate", Usage: "grow the counter by this much per second from its current value; 0 stops it"},
			&cli.BoolFlag{Name: "clear", Usage: "stop the counter's growth; it keeps its value"},
			&cli.BoolFlag{Name: "reset", Usage: "end the counter's fault: it goes back to 0, as on a driver reload"},
		},
		Action: func(_ context.Context, cmd *cli.Command) error {
			key, target, err := counterFlags(cmd)
			if err != nil {
				return err
			}
			root := nicRoot(cmd)
			return editFaults(cmd, func(doc *faults.Doc) (bool, string, error) {
				return editCounter(cmd, root, doc, key, target)
			})
		},
	}
}

// counterTarget is a counter's run-time file, and the largest value it
// shows.
type counterTarget struct {
	kind  nicsysfs.Kind
	entry string
	rel   string
	max   uint64
}

// counterOf is the file of the counter f names, from the renderer's lists.
func counterOf(f faults.CounterFault) (counterTarget, bool) {
	t := counterTarget{kind: nicsysfs.RDMA, entry: f.Device}
	var ok bool
	if f.Netdev != "" {
		t = counterTarget{kind: nicsysfs.Netdev, entry: f.Netdev}
		t.rel, ok = nicsysfs.NetdevCounterRel(f.Name)
	} else {
		t.rel, ok = nicsysfs.RDMACounterRel(f.Port, f.Name)
	}
	t.max = nicsysfs.CounterMax(t.kind, f.Name)
	return t, ok
}

// counterFlags checks the flags that don't need the node: one port or
// interface, one action, and a counter Mokka renders.
func counterFlags(cmd *cli.Command) (faults.CounterFault, counterTarget, error) {
	key, err := counterKey(cmd)
	if err != nil {
		return key, counterTarget{}, err
	}
	if err := counterAction(cmd); err != nil {
		return key, counterTarget{}, err
	}
	target, ok := counterOf(key)
	if !ok {
		kind, names := "a port", nicsysfs.RDMACounters()
		if key.Netdev != "" {
			kind, names = "an interface", nicsysfs.NetdevCounters()
		}
		return key, counterTarget{}, fmt.Errorf("%q is not a counter Mokka renders for %s; it renders %s", key.Name, kind, strings.Join(names, ", "))
	}
	return key, target, nil
}

// counterKey is the counter the flags name: of a port, or of an interface.
func counterKey(cmd *cli.Command) (faults.CounterFault, error) {
	device, netdev, name := cmd.String("device"), cmd.String("netdev"), cmd.String("name")
	switch {
	case (device == "") == (netdev == ""):
		return faults.CounterFault{}, errors.New("give the counter's port with --device (and --port), or its interface with --netdev")
	case netdev != "" && cmd.IsSet("port"):
		return faults.CounterFault{}, errors.New("--port names a port of --device; an interface's counter takes --netdev alone")
	case netdev != "":
		return faults.CounterFault{Netdev: netdev, Name: name}, nil
	}
	return faults.CounterFault{Device: device, Port: cmd.Int("port"), Name: name}, nil
}

// counterAction checks that the flags give exactly one action, and a rate
// that is a number of counts per second.
func counterAction(cmd *cli.Command) error {
	var given []string
	for _, a := range counterActions {
		if cmd.IsSet(a) {
			given = append(given, "--"+a)
		}
	}
	if len(given) != 1 {
		return fmt.Errorf("give one of --value, --add, --rate, --clear or --reset; got %d (%s)",
			len(given), strings.Join(given, " "))
	}
	if r := cmd.Float("rate"); math.IsNaN(r) || math.IsInf(r, 0) || r < 0 {
		return fmt.Errorf("--rate %v: a counter grows by a number of counts per second from 0", r)
	}
	return nil
}

// counterEdit is one run of the counter command: the counter, its value
// now, and the fault that replaces its current one.
type counterEdit struct {
	label string
	cur   uint64
	max   uint64
	bits  int
	next  faults.CounterFault
}

// editCounter applies the counter command's action to doc. A counter's
// current value is its fault's value now or, without one, what the node's
// file shows, such as a carrier_changes a port fault counted.
func editCounter(cmd *cli.Command, root string, doc *faults.Doc, key faults.CounterFault, t counterTarget) (bool, string, error) {
	label := key.String()
	fault, faulted := doc.Counter(key)
	if cmd.Bool("reset") && faulted {
		doc.ClearCounter(key)
		return true, label + " reset to 0", nil
	}
	if err := counterRendered(root, key, t); err != nil {
		return false, "", err
	}
	now := time.Now().UTC()
	cur, err := currentCount(root, fault, faulted, t, now)
	if err != nil {
		return false, "", failf("%s %v", label, err)
	}
	switch {
	case cmd.Bool("reset"):
		return false, fmt.Sprintf("%s has no fault to reset; it keeps %d", label, cur), nil
	case cmd.Bool("clear") && !faulted:
		return false, fmt.Sprintf("%s is not growing; it keeps %d", label, cur), nil
	}
	// The fault restarts from the current value now, so a growth already
	// counted into cur isn't counted again.
	e := counterEdit{
		label: label, cur: cur, max: t.max, bits: nicsysfs.CounterBits(t.kind, key.Name),
		next: faults.CounterFault{
			Device: key.Device, Port: key.Port, Netdev: key.Netdev, Name: key.Name,
			Value: cur, RatePerSecond: fault.RatePerSecond, Since: now,
		},
	}
	ok, err := e.apply(cmd)
	if err != nil {
		return false, "", err
	}
	doc.SetCounter(e.next)
	return true, ok, nil
}

// apply makes the command's one action on the counter's new fault.
func (e *counterEdit) apply(cmd *cli.Command) (string, error) {
	switch {
	case cmd.Bool("clear"):
		return e.setRate(0), nil
	case cmd.IsSet("rate"):
		return e.setRate(cmd.Float("rate")), nil
	case cmd.IsSet("value"):
		return e.setValue(cmd.Uint64("value"))
	}
	return e.add(cmd.Uint64("add"))
}

// currentCount is the counter's value now: its fault's, or what the node's
// file shows.
func currentCount(root string, fault faults.CounterFault, faulted bool, t counterTarget, now time.Time) (uint64, error) {
	if faulted {
		return fault.At(now, t.max), nil
	}
	v, err := nicsysfs.ReadRuntime(root, t.kind, t.entry, t.rel)
	if err != nil {
		return 0, fmt.Errorf("read: %w", err)
	}
	cur, err := strconv.ParseUint(v, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("reads %q, not a counter", v)
	}
	return cur, nil
}

// setRate grows the counter at rate from its current value; 0 stops it.
func (e *counterEdit) setRate(rate float64) string {
	e.next.RatePerSecond = rate
	if e.next.Growing() {
		return fmt.Sprintf("%s growing %g/s from %d", e.label, rate, e.cur)
	}
	return fmt.Sprintf("%s stopped at %d", e.label, e.cur)
}

// setValue sets the counter to v, at least its current value and at most
// its maximum.
func (e *counterEdit) setValue(v uint64) (string, error) {
	if v < e.cur {
		return "", fmt.Errorf("%s is at %d and a counter only goes up: --value takes at least %d, and --reset sets it to 0", e.label, e.cur, e.cur)
	}
	if v > e.max {
		return "", e.tooBig()
	}
	e.next.Value = v
	return e.growth(fmt.Sprintf("%s set to %d", e.label, v)), nil
}

// add adds n to the counter once, up to its maximum.
func (e *counterEdit) add(n uint64) (string, error) {
	if n > e.max-e.cur {
		return "", fmt.Errorf("%s is at %d, and adding %d passes its maximum: %w", e.label, e.cur, n, e.tooBig())
	}
	e.next.Value = e.cur + n
	return e.growth(fmt.Sprintf("%s at %d (+%d)", e.label, e.next.Value, n)), nil
}

// tooBig names the counter's maximum.
func (e *counterEdit) tooBig() error {
	article := "a"
	if e.bits == 8 {
		article = "an"
	}
	return fmt.Errorf("%s is %s %d-bit counter: at most %d", e.next.Name, article, e.bits, e.max)
}

// growth adds the kept growth, if any, to ok.
func (e *counterEdit) growth(ok string) string {
	if e.next.Growing() {
		ok += fmt.Sprintf(", growing %g/s", e.next.RatePerSecond)
	}
	return ok
}

// counterRendered checks that the node shows the counter's port or
// interface and the counter itself, so a typo fails the command rather than
// becoming a fault that never applies.
func counterRendered(root string, key faults.CounterFault, t counterTarget) error {
	if key.Netdev != "" {
		if err := netdevRendered(root, key.Netdev); err != nil {
			return err
		}
	} else if err := portRendered(root, key.Device, key.Port); err != nil {
		return err
	}
	if _, err := nicsysfs.ReadRuntime(root, t.kind, t.entry, t.rel); err != nil {
		return fmt.Errorf("%s: no such counter among this node's simulated NICs", key)
	}
	return nil
}
