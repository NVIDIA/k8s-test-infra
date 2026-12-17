// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/urfave/cli/v3"

	"github.com/NVIDIA/k8s-test-infra/internal/nic/faults"
	"github.com/NVIDIA/k8s-test-infra/internal/nicsysfs"
	"github.com/NVIDIA/k8s-test-infra/pkg/gpu/mockctl"
)

// The NIC commands write the node's NIC fault document (package
// internal/nic/faults), which the node agent applies within a second. They
// share the GPU commands' contract: names are checked against the node's
// rendered NIC tree before anything is written, the read-modify-write holds
// the same kind of lock, a bad invocation exits 2, and success prints an
// "ok:" line.

// defaultRoot is the node agent's host path, as the DaemonSet pod mounts it:
// the rendered NIC tree is below its sys/, the fault document below its
// state/.
const defaultRoot = "/var/lib/nvml-mock"

// The values a fault sets, and the one that clears it.
const (
	stateDown = "down"
	stateUp   = "up"
)

func nicCommand() *cli.Command {
	return &cli.Command{
		Name:  "nic",
		Usage: "take a NIC port or interface down, change its counters, or remove its character devices (faults survive pod restarts)",
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:  "root",
				Usage: "the node agent's host path, which holds the rendered NIC tree and the fault document",
				Value: defaultRoot,
			},
		},
		Commands: []*cli.Command{
			nicPortCommand(),
			nicNetdevCommand(),
			nicCounterCommand(),
			nicCharDevCommand(),
			nicStatusCommand(),
			nicClearCommand(),
		},
		Action: rootAction,
	}
}

func nicPortCommand() *cli.Command {
	return &cli.Command{
		Name:  "port",
		Usage: "take an RDMA port down with its interface and link, or bring it back up",
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "device", Usage: "RDMA device, such as mlx5_0", Required: true},
			&cli.IntFlag{Name: "port", Usage: "port number", Value: 1},
			stateFlag("state"),
		},
		Action: func(_ context.Context, cmd *cli.Command) error {
			device, port := cmd.String("device"), cmd.Int("port")
			label := fmt.Sprintf("%s port %d", device, port)
			return editNICFaults(cmd, label, cmd.String("state"), func(doc *faults.Doc, down bool) (bool, error) {
				if !down {
					if doc.ClearPort(device, port) {
						return true, nil
					}
				}
				if err := portRendered(nicRoot(cmd), device, port); err != nil {
					return false, err
				}
				if down {
					doc.SetPort(faults.PortFault{Device: device, Port: port, State: faults.PortDown})
				}
				return down, nil
			})
		},
	}
}

func nicNetdevCommand() *cli.Command {
	return &cli.Command{
		Name:  "netdev",
		Usage: "take an interface's link down, and an Ethernet port's RDMA state with it, or bring it back up",
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "name", Usage: "interface, such as enp3s0f0np0", Required: true},
			stateFlag("operstate"),
		},
		Action: func(_ context.Context, cmd *cli.Command) error {
			name := cmd.String("name")
			return editNICFaults(cmd, "interface "+name, cmd.String("operstate"), func(doc *faults.Doc, down bool) (bool, error) {
				if !down {
					if doc.ClearNetdev(name) {
						return true, nil
					}
				}
				if err := netdevRendered(nicRoot(cmd), name); err != nil {
					return false, err
				}
				if down {
					doc.SetNetdev(faults.NetdevFault{Name: name, OperState: faults.OperDown})
				}
				return down, nil
			})
		},
	}
}

func nicStatusCommand() *cli.Command {
	return &cli.Command{
		Name:  "status",
		Usage: "print the NIC faults in force and whether the node shows each",
		Action: func(_ context.Context, cmd *cli.Command) error {
			if err := noNICArgs(cmd); err != nil {
				return err
			}
			root := nicRoot(cmd)
			doc, err := faults.Load(faultsPath(root))
			if err != nil {
				return failf("load: %v\n'nvml-mock-ctl nic clear' removes the document without reading it", err)
			}
			out := cmd.Root().Writer
			if doc.Empty() {
				fprintln(out, "no NIC faults")
				return nil
			}
			for _, f := range doc.Ports {
				fprintf(out, "%s: %s, %s\n", f, f.State, portShown(root, f))
			}
			for _, f := range doc.Netdevs {
				fprintf(out, "%s: %s, %s\n", f, f.OperState, netdevShown(root, f))
			}
			now := time.Now()
			for _, f := range doc.Counters {
				growth := "not growing"
				if f.Growing() {
					growth = fmt.Sprintf("growing %g/s", f.RatePerSecond)
				}
				t, _ := counterOf(f)
				fprintf(out, "%s: %d, %s, %s\n", f, f.At(now, t.max), growth, counterShown(root, f))
			}
			for _, f := range doc.MissingCharDevices {
				fprintf(out, "%s: missing, %s\n", f, charDevicesShown(root, f))
			}
			return nil
		},
	}
}

func nicClearCommand() *cli.Command {
	return &cli.Command{
		Name:  "clear",
		Usage: "clear every NIC fault, whatever version of Mokka wrote them; faulted counters go back to 0",
		Action: func(_ context.Context, cmd *cli.Command) error {
			if err := noNICArgs(cmd); err != nil {
				return err
			}
			path := faultsPath(nicRoot(cmd))
			unlock, err := mockctl.LockOverride(path)
			if err != nil {
				return failf("lock: %v", err)
			}
			defer unlock()
			// Removed without parsing, so a document a newer Mokka wrote
			// before a rollback can still be cleared.
			if err := faults.Remove(path); err != nil {
				return failf("remove: %v", err)
			}
			fprintln(cmd.Root().Writer, "ok: NIC faults cleared")
			return nil
		},
	}
}

func stateFlag(name string) cli.Flag {
	return &cli.StringFlag{
		Name:     name,
		Usage:    "down takes it down; up clears the fault",
		Required: true,
		Validator: func(v string) error {
			if v != stateDown && v != stateUp {
				return fmt.Errorf("--%s must be %s or %s, not %q", name, stateDown, stateUp, v)
			}
			return nil
		},
	}
}

// nicRoot keeps the CLI's "set but empty means unset" rule for --root.
func nicRoot(cmd *cli.Command) string { return pathOr(cmd.String("root"), defaultRoot) }

func faultsPath(root string) string { return filepath.Join(root, faults.RelPath) }

func noNICArgs(cmd *cli.Command) error {
	if extra := cmd.Args().Slice(); len(extra) > 0 {
		return fmt.Errorf("%s takes no arguments; unexpected %q", cmd.Name, strings.Join(extra, " "))
	}
	return nil
}

// editNICFaults is the read-modify-write of the port and netdev commands:
// edit applies the change and reports whether the document changed; it
// returns a plain error, a usage error, for a name the node doesn't have.
func editNICFaults(cmd *cli.Command, label, state string, edit func(doc *faults.Doc, down bool) (bool, error)) error {
	return editFaults(cmd, func(doc *faults.Doc) (bool, string, error) {
		changed, err := edit(doc, state == stateDown)
		return changed, label + " " + state, err
	})
}

// editFaults is the read-modify-write every fault command shares, under the
// document's lock. edit applies the change and reports whether the document
// changed and what the ok: line says; it returns a plain error, a usage
// error, for a change the node can't take.
func editFaults(cmd *cli.Command, edit func(doc *faults.Doc) (changed bool, ok string, err error)) error {
	if err := noNICArgs(cmd); err != nil {
		return err
	}
	path := faultsPath(nicRoot(cmd))
	unlock, err := mockctl.LockOverride(path)
	if err != nil {
		return failf("lock: %v", err)
	}
	defer unlock()
	doc, err := faults.Load(path)
	if err != nil {
		return failf("load: %v\n'nvml-mock-ctl nic clear' removes the document without reading it", err)
	}
	changed, ok, err := edit(doc)
	if err != nil {
		return err
	}
	if changed {
		if err := doc.Save(path); err != nil {
			return failf("write: %v", err)
		}
	}
	fprintf(cmd.Root().Writer, "ok: %s\n", ok)
	return nil
}

// portRendered checks that the node shows the port, so a typo fails the
// command rather than becoming a fault that never applies.
func portRendered(root, device string, port int) error {
	if !validEntryName(device) || port < 1 {
		return fmt.Errorf("%s port %d is not a port name", device, port)
	}
	if _, err := nicsysfs.ReadRuntime(root, nicsysfs.RDMA, device, portFile(port, "state")); err != nil {
		return fmt.Errorf("%s port %d: no such port among this node's simulated NICs", device, port)
	}
	return nil
}

// netdevRendered checks that the node shows the interface among its
// simulated NICs.
func netdevRendered(root, name string) error {
	if !validEntryName(name) {
		return fmt.Errorf("%q is not an interface name", name)
	}
	if _, err := nicsysfs.ReadRuntime(root, nicsysfs.Netdev, name, "operstate"); err != nil {
		return fmt.Errorf("interface %s: no such interface among this node's simulated NICs", name)
	}
	return nil
}

// validEntryName rejects a name that would leave its class directory.
func validEntryName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.Contains(name, "/")
}

func portFile(port int, name string) string { return "ports/" + strconv.Itoa(port) + "/" + name }

// portShown says whether the node's files show a port fault: the agent
// applies the document within a second.
func portShown(root string, f faults.PortFault) string {
	v, err := nicsysfs.ReadRuntime(root, nicsysfs.RDMA, f.Device, portFile(f.Port, "state"))
	return shown(err, v == "1: DOWN")
}

func netdevShown(root string, f faults.NetdevFault) string {
	v, err := nicsysfs.ReadRuntime(root, nicsysfs.Netdev, f.Name, "operstate")
	return shown(err, v == string(f.OperState))
}

func shown(readErr error, matches bool) string {
	switch {
	case readErr != nil:
		return "not applied: not on this node (the node agent's /readyz nic-faults component says why)"
	case matches:
		return "applied"
	default:
		return "not applied yet (the node agent applies it within a second; /readyz nic-faults says why it doesn't)"
	}
}

// counterShown says what the node's file shows for a counter fault: a
// growing counter's file follows within a second.
func counterShown(root string, f faults.CounterFault) string {
	t, ok := counterOf(f)
	if !ok {
		return "not applied: not a counter this Mokka renders"
	}
	v, err := nicsysfs.ReadRuntime(root, t.kind, t.entry, t.rel)
	if err != nil {
		return "not applied: not on this node (the node agent's /readyz nic-faults component says why)"
	}
	return "the node shows " + v
}
