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
			"A port's counter is in its counters/ or hw_counters/ folder; an interface's is carrier_changes or in statistics/.",
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "device", Usage: "RDMA device, such as mlx5_0, whose port's counter changes"},
			&cli.IntFlag{Name: "port", Usage: "port number of --device", Value: 1},
			&cli.StringFlag{Name: "netdev", Usage: "interface, such as enp3s0f0np0, whose counter changes, instead of --device"},
			&cli.StringFlag{Name: "name", Usage: "counter, such as symbol_error or carrier_changes", Required: true},
			&cli.Uint64Flag{Name: "value", Usage: "set the counter to this value, at least its current one"},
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

// counterTarget is a counter's run-time file.
type counterTarget struct {
	kind  nicsysfs.Kind
	entry string
	rel   string
}

// counterOf is the file of the counter f names, from the renderer's lists.
func counterOf(f faults.CounterFault) (counterTarget, bool) {
	if f.Netdev != "" {
		rel, ok := nicsysfs.NetdevCounterRel(f.Name)
		return counterTarget{kind: nicsysfs.Netdev, entry: f.Netdev, rel: rel}, ok
	}
	rel, ok := nicsysfs.RDMACounterRel(f.Port, f.Name)
	return counterTarget{kind: nicsysfs.RDMA, entry: f.Device, rel: rel}, ok
}

// counterFlags checks the flags that don't need the node: one port or
// interface, one action, and a counter Mokka renders.
func counterFlags(cmd *cli.Command) (faults.CounterFault, counterTarget, error) {
	device, netdev, name := cmd.String("device"), cmd.String("netdev"), cmd.String("name")
	var key faults.CounterFault
	switch {
	case (device == "") == (netdev == ""):
		return key, counterTarget{}, errors.New("give the counter's port with --device (and --port), or its interface with --netdev")
	case netdev != "" && cmd.IsSet("port"):
		return key, counterTarget{}, errors.New("--port names a port of --device; an interface's counter takes --netdev alone")
	case netdev != "":
		key = faults.CounterFault{Netdev: netdev, Name: name}
	default:
		key = faults.CounterFault{Device: device, Port: int(cmd.Int("port")), Name: name}
	}
	var given []string
	for _, a := range counterActions {
		if cmd.IsSet(a) {
			given = append(given, "--"+a)
		}
	}
	if len(given) != 1 {
		return key, counterTarget{}, fmt.Errorf("give one of --value, --add, --rate, --clear or --reset; got %d (%s)",
			len(given), strings.Join(given, " "))
	}
	if r := cmd.Float("rate"); math.IsNaN(r) || math.IsInf(r, 0) || r < 0 {
		return key, counterTarget{}, fmt.Errorf("--rate %v: a counter grows by a number of counts per second from 0", r)
	}
	target, ok := counterOf(key)
	if !ok {
		kind, names := "a port", nicsysfs.RDMACounters()
		if netdev != "" {
			kind, names = "an interface", nicsysfs.NetdevCounters()
		}
		return key, counterTarget{}, fmt.Errorf("%q is not a counter Mokka renders for %s; it renders %s", name, kind, strings.Join(names, ", "))
	}
	return key, target, nil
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
	cur := fault.At(now)
	if !faulted {
		v, err := nicsysfs.ReadRuntime(root, t.kind, t.entry, t.rel)
		if err != nil {
			return false, "", failf("read %s: %v", label, err)
		}
		if cur, err = strconv.ParseUint(v, 10, 64); err != nil {
			return false, "", failf("%s reads %q, not a counter", label, v)
		}
	}
	next := faults.CounterFault{
		Device: key.Device, Port: key.Port, Netdev: key.Netdev, Name: key.Name,
		Value: cur, RatePerSecond: fault.RatePerSecond, Since: now,
	}
	var ok string
	switch {
	case cmd.Bool("reset"):
		return false, fmt.Sprintf("%s has no fault to reset; it keeps %d", label, cur), nil
	case cmd.Bool("clear") && !faulted:
		return false, fmt.Sprintf("%s is not growing; it keeps %d", label, cur), nil
	case cmd.Bool("clear"):
		next.RatePerSecond = 0
	case cmd.IsSet("rate"):
		next.RatePerSecond = cmd.Float("rate")
	case cmd.IsSet("value"):
		v := cmd.Uint64("value")
		if v < cur {
			return false, "", fmt.Errorf("%s is at %d and a counter only goes up: --value takes at least %d, and --reset sets it to 0", label, cur, cur)
		}
		next.Value = v
		ok = fmt.Sprintf("%s set to %d", label, v)
	default:
		n := cmd.Uint64("add")
		if n > math.MaxUint64-cur {
			return false, "", fmt.Errorf("%s is at %d: adding %d passes the largest 64-bit counter", label, cur, n)
		}
		next.Value = cur + n
		ok = fmt.Sprintf("%s at %d (+%d)", label, next.Value, n)
	}
	switch {
	case ok == "" && next.Growing():
		ok = fmt.Sprintf("%s growing %g/s from %d", label, next.RatePerSecond, cur)
	case ok == "":
		ok = fmt.Sprintf("%s stopped at %d", label, cur)
	case next.Growing():
		ok += fmt.Sprintf(", growing %g/s", next.RatePerSecond)
	}
	doc.SetCounter(next)
	return true, ok, nil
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
