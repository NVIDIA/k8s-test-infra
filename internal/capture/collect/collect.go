// Copyright (c) 2026, NVIDIA CORPORATION.  All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package collect captures everything about a real GPU node that Mokka has to
// reproduce: NVML and nvidia-smi, the driver's /proc files, PCI and device
// files, NUMA, InfiniBand and RoCE NICs, CDI specs, and the Kubernetes view of
// the node. It backs `mokka-capture collect` and runs on the developer's
// machine, reaching the nodes through kubectl.
//
// Every command runs in the cluster; every output is written here, so each is
// a file under the output directory and nothing has to be copied out of a pod.
// A command that fails does not stop the run: its error is appended to
// errors.log beside the output, and a failure is data (an unsupported query is
// an answer too).
package collect

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/urfave/cli/v3"

	"github.com/NVIDIA/k8s-test-infra/internal/capture/cmdline"
)

// The host pod is privileged and mounts the node's root, so its image is
// pinned by digest (the multi-arch index of ubuntu:24.04) rather than by a tag
// that can move.
const defaultHostPodImage = "ubuntu:24.04@sha256:fe81560990fae86dc4743202b2cb4d3df98d0bcf949173cecef15ce1127ef852"

type config struct {
	out, operatorNS, driverCtr, toolkitCtr, toolkitCTK string
	hostPodNS, hostPodImage, dumpBinary                string
	// rdmaTopo is a local copy of the pinned rdma_topo, for a machine that
	// can't download it.
	rdmaTopo string
	// execIn names a pod the cluster already runs on each node, as
	// namespace/name-part[/container], to run the host commands in.
	execIn           string
	mock, hostDriver bool
}

type collector struct {
	cfg    config
	ctx    context.Context
	stderr io.Writer
	// kubectl is the command run for every cluster call; tests replace it.
	kubectl string
	// suffix makes the names this run creates (host pod, binary in the driver
	// container) its own, so two runs against one node never collide.
	suffix string

	dir string // the node or cluster directory being written
	// failedBefore are the files in dir that errors.log lists as failed from
	// an earlier run.
	failedBefore map[string]bool
	// driverPod, driverNS and driverCtr name the container the driver commands
	// run in: the GPU Operator's driver container, or with -mock the stand-in.
	driverPod, driverNS, driverCtr string
	// driverChroot prefixes every driver command: with -host-driver it runs
	// the node's own tools and libraries, under the host mount.
	driverChroot []string
	hostPod      string // the host pod this run created, deleted when done
	// hostExec, hostNS and hostCtr name the pod and container the host
	// commands run in: the run's host pod, or with -exec-in a borrowed one.
	hostExec, hostNS, hostCtr string
	execIn                    *podTarget
	standIn                   string // the -mock or -host-driver stand-in pod, deleted like the host pod

	// rdmaTopoPin is the rdma_topo script to run on the nodes; tests pin one
	// of their own. rdmaTopo and rdmaTopoErr hold it, or why there is none,
	// once the first node asks.
	rdmaTopoPin scriptPin
	rdmaTopo    []byte
	rdmaTopoErr error
}

// Command is `mokka-capture collect`. Its flags apply to every command under
// it, written before or after the command's name.
func Command() *cli.Command { return newCommand("kubectl", rdmaTopoPin) }

// newCommand is collect running kubectl for every cluster call and the
// rdma_topo pin names; tests pass stand-ins for both.
func newCommand(kubectl string, pin scriptPin) *cli.Command {
	var cfg config
	action := func(ctx context.Context, cmd *cli.Command) error {
		// An interrupt cancels the run instead of ending the process, so the
		// pods it started are deleted.
		if cfg.mock && cfg.hostDriver {
			return cmdline.Usage(cmd, "error: -mock and -host-driver exclude each other")
		}
		// -host-driver runs the driver commands in a stand-in pod the run
		// creates, and -exec-in creates nothing on the node.
		if cfg.execIn != "" && cfg.hostDriver {
			return cmdline.Usage(cmd, "error: -exec-in and -host-driver exclude each other")
		}
		// -mock also creates a stand-in pod, and a borrowed pod lacks the
		// annotations that put the mocks into the -mock host pod: the run
		// would capture the bare node.
		if cfg.execIn != "" && cfg.mock {
			return cmdline.Usage(cmd, "error: -exec-in and -mock exclude each other")
		}
		ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
		defer stop()
		c := &collector{
			cfg: cfg, ctx: ctx, stderr: cmd.Root().ErrWriter, kubectl: kubectl, suffix: strconv.Itoa(os.Getpid()),
			rdmaTopoPin: pin,
		}
		return cmdline.Exit(c.run(cmd.Name, cmd.StringArgs("node"), cmd.Root().Writer))
	}
	onNodes := func(name, usage string) *cli.Command {
		return &cli.Command{
			Name:      name,
			Usage:     usage,
			Arguments: []cli.Argument{&cli.StringArgs{Name: "node", UsageText: "node [node ...]", Max: -1}},
			Action: func(ctx context.Context, cmd *cli.Command) error {
				if len(cmd.StringArgs("node")) == 0 {
					return cmdline.Usage(cmd, "error: "+name+" needs at least one node")
				}
				return action(ctx, cmd)
			},
		}
	}
	return &cli.Command{
		Name:  "collect",
		Usage: "capture nodes and the cluster through kubectl",
		Description: "kubectl reaches the cluster as it is configured (KUBECONFIG, current context). " +
			"On a Mokka node, pass -mock: Mokka runs no driver container, so the driver commands run " +
			"in a temporary stand-in pod, and both pods opt into the mock. " +
			"On a node whose driver is installed on the host rather than by the GPU Operator, pass -host-driver: " +
			"the driver commands run in a temporary privileged pod, chrooted into the node's root.",
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:        "out",
				Value:       "./capture",
				Usage:       "output directory",
				Destination: &cfg.out,
			},
			&cli.StringFlag{
				Name:        "operator-namespace",
				Value:       "gpu-operator",
				Usage:       "GPU Operator namespace",
				Destination: &cfg.operatorNS,
			},
			&cli.StringFlag{
				Name:        "driver-container",
				Value:       "nvidia-driver-ctr",
				Usage:       "driver container name",
				Destination: &cfg.driverCtr,
			},
			&cli.StringFlag{
				Name:        "toolkit-container",
				Value:       "nvidia-container-toolkit-ctr",
				Usage:       "toolkit container name",
				Destination: &cfg.toolkitCtr,
			},
			&cli.StringFlag{
				Name:        "toolkit-ctk",
				Value:       "/usr/local/nvidia/toolkit/nvidia-ctk",
				Usage:       "path of nvidia-ctk in the toolkit container",
				Destination: &cfg.toolkitCTK,
			},
			&cli.StringFlag{
				Name:        "host-pod-namespace",
				Value:       "default",
				Usage:       "namespace for the temporary host pod",
				Destination: &cfg.hostPodNS,
			},
			&cli.StringFlag{
				Name:        "host-pod-image",
				Value:       defaultHostPodImage,
				Usage:       "image for the host pod; it is privileged, so pin it by digest",
				Destination: &cfg.hostPodImage,
			},
			&cli.StringFlag{
				Name:        "dump-binary",
				Usage:       "Linux mokka-capture to run dump with in the driver container (see build-dump); without it the NVML value dump is skipped",
				Destination: &cfg.dumpBinary,
			},
			&cli.BoolFlag{
				Name:        "mock",
				Usage:       "the nodes are Mokka nodes: run the driver commands in a temporary stand-in pod, and opt it and the host pod into the mock with the nvml-mock NRI annotations",
				Destination: &cfg.mock,
			},
			&cli.BoolFlag{
				Name:        "host-driver",
				Usage:       "the driver is installed on the nodes, not by the GPU Operator: run the driver commands in a temporary privileged pod, chrooted into the node's root",
				Destination: &cfg.hostDriver,
			},
			&cli.StringFlag{
				Name:        "rdma-topo",
				Usage:       "rdma_topo script to run on the nodes instead of downloading the one the e2e lock pins; it must have the pinned sha256",
				Destination: &cfg.rdmaTopo,
			},
			&cli.StringFlag{
				Name: "exec-in",
				Usage: "run the host commands in a pod the cluster already runs on each node, given as namespace/name-part[/container] " +
					"(the first pod on the node whose name contains name-part), instead of a temporary host pod; creates, installs and deletes nothing",
				Destination: &cfg.execIn,
			},
		},
		Commands: []*cli.Command{
			onNodes("driver", "nvidia-smi, NVML dump and /proc/driver/nvidia, taken inside the GPU Operator driver container on each node (with -host-driver, from the node's root)"),
			onNodes("host", "PCI, NUMA, device files, NICs and CDI specs, taken from a temporary privileged pod on each node"),
			onNodes("network", "NICs, network interfaces, RDMA devices and ports, SR-IOV, LLDP neighbours, rdma_topo, "+
				"the host's verbs stack, kernel modules and kernel log, "+
				"plus the cluster's network objects; a subset of host, for adding network surfaces to an existing capture"),
			{Name: "cluster", Usage: "node labels, ResourceSlices, ClusterPolicy, DCGM metrics", Action: action},
			onNodes("all", "driver, host, then cluster"),
			{
				Name:   "build-dump",
				Usage:  "build a Linux mokka-capture for the NVML dump, for this machine's architecture (needs Docker and the repository)",
				Action: action,
			},
		},
		Action: cmdline.UnknownCommand,
	}
}

//nolint:cyclop // one case per command, in the order the help lists them
func (c *collector) run(command string, nodes []string, stdout io.Writer) int {
	// An interrupted run must not leave a privileged pod on the node.
	defer func() {
		c.stopPod(c.ctx, &c.hostPod)
		c.stopPod(c.ctx, &c.standIn)
	}()

	target, err := parseExecIn(c.cfg.execIn)
	if err != nil {
		c.logf("error: -exec-in: %v", err)
		return 2
	}
	c.execIn = target

	switch command {
	case "driver", "host", "network", "all":
		for _, node := range nodes {
			if err := c.requireCluster(); err != nil {
				c.logf("error: %v", err)
				return 1
			}
			switch command {
			case "driver":
				c.captureDriver(node)
			case "host":
				c.captureHost(node)
			case "network":
				c.captureNetwork(node)
			case "all":
				c.captureDriver(node)
				c.captureHost(node)
			}
			if c.ctx.Err() != nil {
				return 130
			}
		}
		if command == "network" || command == "all" {
			if err := c.requireCluster(); err != nil {
				c.logf("error: %v", err)
				return 1
			}
			if command == "all" {
				c.captureCluster()
			}
			c.captureClusterNetwork(nodes)
		}
	case "cluster":
		if err := c.requireCluster(); err != nil {
			c.logf("error: %v", err)
			return 1
		}
		c.captureCluster()
		c.captureClusterNetwork(nil)
	case "build-dump":
		return c.buildDump(stdout)
	}
	if c.ctx.Err() != nil {
		return 130
	}
	c.report()
	return 0
}

func (c *collector) logf(format string, a ...any) {
	_, _ = fmt.Fprintf(c.stderr, format+"\n", a...)
}

// errorsLog appends to errors.log in the current directory.
func (c *collector) errorsLog() io.WriteCloser {
	f, err := os.OpenFile(filepath.Join(c.dir, "errors.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return nopCloser{io.Discard}
	}
	return f
}

type nopCloser struct{ io.Writer }

func (nopCloser) Close() error { return nil }

// capture runs argv and writes its standard output to file in the current
// directory. A failure is noted in errors.log and does not stop the run. A
// command whose connection to the cluster dropped is run again, up to
// captureAttempts times in all: every command only reads, and a lost
// connection would otherwise leave a file that looks like a missing surface.
// It reports whether the command succeeded.
func (c *collector) capture(file string, stdin io.Reader, argv ...string) bool {
	if c.ctx.Err() != nil {
		return false
	}
	var input []byte
	if stdin != nil {
		var err error
		if input, err = io.ReadAll(stdin); err != nil {
			c.logf("FAILED: %s: %v", file, err)
			return false
		}
	}
	errs := c.errorsLog()
	defer func() { _ = errs.Close() }()
	for attempt := 1; ; attempt++ {
		var stderr bytes.Buffer
		err := c.captureOnce(file, input, stdin != nil, &stderr, argv)
		// Each try that failed or printed to standard error gets its own
		// heading, so a reader of errors.log never takes one try's errors,
		// such as a dropped connection that a retry recovered from, for the
		// cause of the next failure.
		if err != nil || stderr.Len() > 0 {
			_, _ = fmt.Fprintf(errs, "%s%s, try %d\n", tryHeading, file, attempt)
			_, _ = errs.Write(stderr.Bytes())
		}
		if err == nil {
			// A file an earlier run failed to capture gets a line saying this
			// run did, so its earlier failure no longer counts.
			if c.failedBefore[file] {
				_, _ = fmt.Fprintf(errs, "%s%s\n", capturedMark, file)
				delete(c.failedBefore, file)
			}
			return true
		}
		if !c.retry(file, attempt, stderr.Bytes()) {
			_, _ = fmt.Fprintf(errs, "%s%s\n", failedMark, file)
			c.logf("FAILED: %s", file)
			return false
		}
	}
}

// retry says whether to run a failed command again, after a pause: only when
// its connection to the cluster dropped and attempts are left.
func (c *collector) retry(file string, attempt int, stderr []byte) bool {
	if attempt >= captureAttempts || c.ctx.Err() != nil || !ConnectionDropped.Match(stderr) {
		return false
	}
	c.logf("%s: the connection to the cluster dropped; trying again", file)
	select {
	case <-c.ctx.Done():
		return false
	case <-time.After(retryDelay):
		return true
	}
}

// captureOnce creates file afresh for every try, so a try that dropped its
// connection halfway leaves no partial output for the next one to append to.
func (c *collector) captureOnce(file string, input []byte, hasInput bool, stderr io.Writer, argv []string) error {
	out, err := os.Create(filepath.Join(c.dir, file))
	if err != nil {
		return err
	}
	defer func() { _ = out.Close() }()
	var stdin io.Reader
	if hasInput {
		stdin = bytes.NewReader(input)
	}
	return c.exec(stdin, out, stderr, argv...)
}

const (
	captureAttempts = 3
	retryDelay      = 2 * time.Second
	// tryHeading starts the errors.log heading of one try of a command.
	tryHeading = "--- "
	// failedMark and capturedMark start the lines errors.log ends a file's
	// tries with: it wasn't captured, or a later run captured it.
	failedMark   = "FAILED: "
	capturedMark = "CAPTURED: "
)

// ConnectionDropped matches what kubectl prints when it loses the cluster, as
// a tunnel such as Teleport's does now and then, rather than an answer from
// the node. collect retries such a command, and nic-surfaces counts a file
// that still failed this way as not captured.
var ConnectionDropped = regexp.MustCompile(`Unable to connect to the server|error dialing backend|TLS handshake timeout|connection refused|connection reset by peer|i/o timeout`)

// captureText writes text, or notes the error, as capture does.
func (c *collector) captureText(file, text string, err error) {
	if err != nil {
		errs := c.errorsLog()
		_, _ = fmt.Fprintf(errs, "%v\nFAILED: %s\n", err, file)
		_ = errs.Close()
		c.logf("FAILED: %s", file)
	}
	if werr := os.WriteFile(filepath.Join(c.dir, file), []byte(text), 0o644); werr != nil {
		c.logf("FAILED: %s: %v", file, werr)
	}
}

// exec runs argv, with the first element "kubectl" meaning the configured
// kubectl.
func (c *collector) exec(stdin io.Reader, stdout, stderr io.Writer, argv ...string) error {
	name := argv[0]
	if name == "kubectl" {
		name = c.kubectl
	}
	cmd := exec.CommandContext(c.ctx, name, argv[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	return cmd.Run()
}

// kubectlOut runs kubectl and returns its standard output.
func (c *collector) kubectlOut(args ...string) (string, error) {
	var out, errb bytes.Buffer
	if err := c.exec(nil, &out, &errb, append([]string{"kubectl"}, args...)...); err != nil {
		return out.String(), fmt.Errorf("kubectl %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(errb.String()))
	}
	return out.String(), nil
}

// drv returns the argv that runs a command in the node's driver container.
func (c *collector) drv(argv ...string) []string {
	return slices.Concat([]string{"kubectl", "-n", c.driverNS, "exec", c.driverPod, "-c", c.driverCtr, "--"}, c.driverChroot, argv)
}

// host returns the argv that runs a command in the node's host pod.
func (c *collector) host(argv ...string) []string {
	return append(c.hostExecArgs(), argv...)
}

// hostStdin passes -i to kubectl exec: without it kubectl forwards no local
// standard input, and a script piped to the host's shell would read nothing.
func (c *collector) hostStdin(argv ...string) []string {
	return append(c.hostExecArgs("-i"), argv...)
}

func (c *collector) hostExecArgs(flags ...string) []string {
	args := append(append([]string{"kubectl", "-n", c.hostNS, "exec"}, flags...), c.hostExec)
	if c.hostCtr != "" {
		args = append(args, "-c", c.hostCtr)
	}
	return append(args, "--")
}

func sh(script string) []string { return []string{"sh", "-c", script} }

// requireCluster fails when the API server is unreachable: a dropped
// connection yields empty files that look like answers, so it is checked
// before each node.
func (c *collector) requireCluster() error {
	if _, err := c.kubectlOut("get", "nodes"); err != nil {
		return fmt.Errorf("cannot reach the cluster; check KUBECONFIG and any tunnel: %w", err)
	}
	return nil
}

func (c *collector) enter(dir string) {
	c.dir = filepath.Join(c.cfg.out, dir)
	if err := os.MkdirAll(c.dir, 0o755); err != nil {
		c.logf("error: %v", err)
	}
	c.failedBefore = failedBefore(c.dir)
}

// failedBefore lists the files an earlier run into dir noted as failed in
// errors.log and didn't capture since, so this run can note which of them it
// captures.
func failedBefore(dir string) map[string]bool {
	out := map[string]bool{}
	raw, err := os.ReadFile(filepath.Join(dir, "errors.log"))
	if err != nil {
		return out
	}
	for _, l := range strings.Split(string(raw), "\n") {
		if f, ok := strings.CutPrefix(l, failedMark); ok {
			out[f] = true
		} else if f, ok := strings.CutPrefix(l, capturedMark); ok {
			delete(out, f)
		}
	}
	return out
}

// podOn returns the first pod in the operator namespace on node whose name
// contains part.
func (c *collector) podOn(node, part string) string {
	return c.podIn(c.cfg.operatorNS, node, part)
}

// podIn searches any namespace, since -exec-in names a pod outside the GPU
// Operator's.
func (c *collector) podIn(ns, node, part string) string {
	out, err := c.kubectlOut("-n", ns, "get", "pods", "-o", "name", "--field-selector", "spec.nodeName="+node)
	if err != nil {
		c.logf("%v", err)
		return ""
	}
	// kubectl lists pods in no guaranteed order, and a rollout can leave two
	// matching pods on one node, so the choice is made by sorted name.
	var matches []string
	for _, name := range strings.Fields(out) {
		if strings.Contains(name, part) {
			matches = append(matches, strings.TrimPrefix(name, "pod/"))
		}
	}
	if len(matches) == 0 {
		return ""
	}
	slices.Sort(matches)
	if len(matches) > 1 {
		c.logf("%d pods matching %q on %s (%s); using %s", len(matches), part, node, strings.Join(matches, ", "), matches[0])
	}
	return matches[0]
}

// report lists empty files, which usually mean a dropped connection rather
// than an empty answer.
func (c *collector) report() {
	c.logf("\nCaptured under %s", c.cfg.out)
	var empty []string
	_ = filepath.WalkDir(c.cfg.out, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Name() == "errors.log" {
			return nil
		}
		if info, err := d.Info(); err == nil && info.Size() == 0 {
			empty = append(empty, path)
		}
		return nil
	})
	if len(empty) > 0 {
		c.logf("Empty files (rerun the command that produced each):\n%s", strings.Join(empty, "\n"))
	}
	c.logf("Commands that failed are listed in errors.log beside each output.")
	c.logf("The raw capture holds serial numbers, UUIDs and addresses; scrub it before sharing.")
}

func hostPodName(node, suffix string) string { return podName("capture-", node, suffix) }
func standInName(node, suffix string) string { return podName("capture-driver-", node, suffix) }

// podName is <prefix><node>-<suffix>, the node name cut so the pod name stays
// within 63 characters.
func podName(prefix, node, suffix string) string {
	keep := 63 - len(prefix) - len(suffix) - 1
	if len(node) > keep {
		node = node[:keep]
	}
	return prefix + node + "-" + suffix
}

var crdNetworkRE = regexp.MustCompile(`(?i)mellanox|nvidia|sriov|nfd|k8s\.cni|dranet|topograph`)

// cleanupTimeout bounds the host pod deletion that runs after an interrupt.
const cleanupTimeout = 30 * time.Second
