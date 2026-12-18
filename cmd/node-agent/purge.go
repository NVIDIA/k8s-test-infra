// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/urfave/cli/v3"

	"github.com/NVIDIA/k8s-test-infra/internal/agent/host"
	"github.com/NVIDIA/k8s-test-infra/internal/faultapi"
	"github.com/NVIDIA/k8s-test-infra/internal/fsutil"
)

// purgeCommand returns the purge command, which removes what a standalone
// install leaves on its host. It serves standalone installs only, so its host
// root defaults to /, where start's defaults to /host.
func purgeCommand() *cli.Command {
	return &cli.Command{
		Name:        "purge",
		Usage:       "remove a standalone install's state under /var/lib/nvml-mock, /run/nvidia and /run/mokka",
		Description: "purge refuses while an agent answers on --api-socket, while a VM attachment exists unless --force, and while a mount sits at or under a path it removes. /run/cdi stays: the agent removes its CDI specs when it stops.",
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:    "host-root",
				Value:   "/",
				Sources: cli.EnvVars("MOKKA_AGENT_HOST_ROOT"),
				Usage:   "absolute directory where the host filesystem is mounted in this process's namespace",
			},
			// Not rooted at --host-root, as start's is not: a host path.
			&cli.StringFlag{
				Name:    "api-socket",
				Value:   faultapi.DefaultSocket,
				Sources: cli.EnvVars("MOKKA_AGENT_API_SOCKET"),
				Usage:   "Unix socket a running agent serves the fault API on; purge refuses while an agent answers there",
			},
			&cli.BoolFlag{
				Name:  "force",
				Usage: "purge even while VM attachments exist",
			},
		},
		Action: func(_ context.Context, cmd *cli.Command) error {
			return purge(host.New(cmd.String("host-root")), cmd.String("api-socket"), cmd.Bool("force"), cmd.Writer)
		},
	}
}

// purge removes what a standalone install leaves on host h: the staging area,
// the fault API's directory, the driver mount point and then /run/nvidia, if
// that left it empty. It prints "removed <path>" to out for each of the first
// three that existed. It touches nothing while an agent answers on apiSocket,
// or, unless force, while a VM attachment exists. Past those checks it
// releases the agent's own bind mount of the driver tree, then removes
// nothing while a mount sits at or under a path it removes, since
// os.RemoveAll would descend into it. /run/cdi stays: the agent removes its
// CDI specs when it stops.
func purge(h *host.Host, apiSocket string, force bool, out io.Writer) error {
	// A set but empty MOKKA_AGENT_HOST_ROOT would make every path below
	// relative to the working directory.
	if !filepath.IsAbs(h.Root) || !filepath.IsAbs(h.Run) {
		return errors.New("refusing to purge: --host-root must be an absolute path")
	}
	if err := refuseWhileAgentRuns(apiSocket); err != nil {
		return err
	}
	if !force {
		if err := refuseWithAttachments(h); err != nil {
			return err
		}
	}
	// The agent's own bind mount of the driver tree goes first, so only a
	// foreign mount makes the next check refuse.
	if err := fsutil.Unmount(h.RootPath("driver"), h.RunPath("nvidia/driver")); err != nil {
		return fmt.Errorf("release the driver mount: %w", err)
	}
	if err := refuseAcrossMounts(h); err != nil {
		return err
	}

	return removeState(h, out)
}

// refuseWhileAgentRuns fails while an agent answers on socket. A socket that
// does not exist, or that refuses the connection as the one a crashed agent
// leaves does, means no agent runs. Any other failure, such as a non-root
// user's EACCES on a root agent's socket, tells nothing, so it fails too.
func refuseWhileAgentRuns(socket string) error {
	conn, err := net.DialTimeout("unix", socket, time.Second)
	switch {
	case err == nil:
		_ = conn.Close()

		return fmt.Errorf("mokka-agent is running (fault API answers on %s); stop it first", socket)
	case errors.Is(err, syscall.ENOENT), errors.Is(err, syscall.ECONNREFUSED):
		return nil
	default:
		return fmt.Errorf("cannot tell whether mokka-agent is running: %w", err)
	}
}

// refuseWithAttachments fails while a VM attachment exists: a directory under
// the staging area's vms/ that holds an attachment.yaml. The glob runs inside
// vms/, so a glob metacharacter in --host-root cannot change what it matches.
func refuseWithAttachments(h *host.Host) error {
	attachments, err := fs.Glob(os.DirFS(h.RootPath("vms")), "*/attachment.yaml")
	if err != nil {
		return fmt.Errorf("look for VM attachments: %w", err)
	}
	if len(attachments) == 0 {
		return nil
	}

	vms := make([]string, 0, len(attachments))
	for _, attachment := range attachments {
		vms = append(vms, path.Dir(attachment))
	}
	slices.Sort(vms)

	return fmt.Errorf("VM attachments exist: %s; detach them or pass --force", strings.Join(vms, ", "))
}

// refuseAcrossMounts fails while the host's mount table lists a mount point at
// or under a path purge removes, and lists them in the table's order. Each
// path counts as given and, when it resolves, past its symlinks: the table
// lists resolved paths, and os.RemoveAll follows a symlinked ancestor.
func refuseAcrossMounts(h *host.Host) error {
	table, err := os.ReadFile(h.ProcPath("self/mountinfo"))
	if err != nil {
		return fmt.Errorf("read the mount table: %w", err)
	}

	given := []string{h.Root, h.RunPath("nvidia"), h.RunPath("mokka")}
	removed := slices.Clone(given)
	for _, p := range given {
		if resolved, err := filepath.EvalSymlinks(p); err == nil && resolved != p {
			removed = append(removed, resolved)
		}
	}
	var crossed []string
	for _, mountPoint := range mountPoints(table) {
		if slices.ContainsFunc(removed, func(p string) bool { return atOrUnder(mountPoint, p) }) {
			crossed = append(crossed, mountPoint)
		}
	}
	if len(crossed) > 0 {
		return fmt.Errorf("refusing to purge across mounts: %s; unmount them first", strings.Join(crossed, ", "))
	}

	return nil
}

// mountPoints returns the mount points a mountinfo table lists, in its order:
// the fifth field of each line, with the octal escapes the kernel writes for a
// space, tab, newline and backslash decoded.
func mountPoints(mountinfo []byte) []string {
	unescape := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	var points []string
	for line := range strings.SplitSeq(string(mountinfo), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		points = append(points, filepath.Clean(unescape.Replace(fields[4])))
	}

	return points
}

// atOrUnder reports whether p is dir or a path below it.
func atOrUnder(p, dir string) bool {
	return p == dir || strings.HasPrefix(p, dir+"/")
}

// removeState removes the staging area, the fault API's directory and the
// driver mount point, printing a line to out for each that existed. Then it
// removes /run/nvidia if that left it empty: what other software keeps there
// stays.
func removeState(h *host.Host, out io.Writer) error {
	for _, p := range []string{h.Root, h.RunPath("mokka"), h.RunPath("nvidia/driver")} {
		existed, err := removeTree(p)
		if err != nil {
			return err
		}
		if existed {
			_, _ = fmt.Fprintf(out, "removed %s\n", p)
		}
	}

	if err := fsutil.Remove(h.RunPath("nvidia")); err != nil && !errors.Is(err, syscall.ENOTEMPTY) {
		return err
	}

	return nil
}

// removeTree removes the tree at p and reports whether there was one.
func removeTree(p string) (bool, error) {
	_, err := os.Lstat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err == nil {
		err = os.RemoveAll(p)
	}
	if err != nil {
		return false, fmt.Errorf("remove %s: %w", p, err)
	}

	return true, nil
}
