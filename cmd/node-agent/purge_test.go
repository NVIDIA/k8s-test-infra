// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"

	"github.com/NVIDIA/k8s-test-infra/internal/agent/host"
)

// installedFiles are the files a standalone install leaves below its host
// root: the staged driver tree and the state standalone mode keeps beside it,
// a file in the fault API's directory, and one that purge leaves alone.
func installedFiles() []string {
	return []string{
		"var/lib/nvml-mock/driver/config/overrides.yaml",
		"var/lib/nvml-mock/standalone/boot",
		"var/lib/nvml-mock/kernellog/announced.json",
		"run/mokka/x",
		"etc/keep",
	}
}

// installUnder lays out a standalone install below root: its files, the
// driver mount point and an empty mount table. It returns the host rooted
// there.
func installUnder(t *testing.T, root string) *host.Host {
	t.Helper()

	for _, rel := range installedFiles() {
		touch(t, root, rel)
	}
	require.NoError(t, os.MkdirAll(filepath.Join(root, "run/nvidia/driver"), 0o755))
	writeMountinfo(t, root)

	return host.New(root)
}

// requireUntouched asserts that all installUnder laid out below root is still
// there.
func requireUntouched(t *testing.T, root string) {
	t.Helper()

	for _, rel := range installedFiles() {
		require.FileExists(t, filepath.Join(root, rel))
	}
	require.DirExists(t, filepath.Join(root, "run/nvidia/driver"))
}

// requireGone asserts that nothing is left at each rel below root.
func requireGone(t *testing.T, root string, rels ...string) {
	t.Helper()

	for _, rel := range rels {
		_, err := os.Lstat(filepath.Join(root, rel))
		require.ErrorIs(t, err, fs.ErrNotExist, "%s must be gone", rel)
	}
}

// removedLines is what purge prints once it removed the agent's state below
// root.
func removedLines(root string) string {
	return "removed " + filepath.Join(root, "var/lib/nvml-mock") + "\n" +
		"removed " + filepath.Join(root, "run/mokka") + "\n" +
		"removed " + filepath.Join(root, "run/nvidia/driver") + "\n"
}

// touch creates the empty file rel below root, with its parents.
func touch(t *testing.T, root, rel string) {
	t.Helper()

	path := filepath.Join(root, rel)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, nil, 0o600))
}

// writeMountinfo writes the mount table below root, with a sysfs at each of
// mountPoints. A space, tab, newline or backslash in a mount point is written
// as its octal code, as the kernel writes it.
func writeMountinfo(t *testing.T, root string, mountPoints ...string) {
	t.Helper()

	escape := strings.NewReplacer(`\`, `\134`, " ", `\040`, "\t", `\011`, "\n", `\012`)
	var table strings.Builder
	for i, mountPoint := range mountPoints {
		_, _ = fmt.Fprintf(&table, "%d 35 0:5 / %s rw - sysfs sysfs rw\n", 36+i, escape.Replace(mountPoint))
	}

	path := filepath.Join(root, "proc/self/mountinfo")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(table.String()), 0o600))
}

// socketDir returns a fresh directory for a Unix socket. Socket paths stay
// under 108 bytes, so it is not t.TempDir(), whose path grows with the test
// name.
func socketDir(t *testing.T) string {
	t.Helper()

	dir, err := os.MkdirTemp("", "fa")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	return dir
}

// noAgentSocket returns a socket path no agent serves.
func noAgentSocket(t *testing.T) string {
	t.Helper()

	return filepath.Join(socketDir(t), "api.sock")
}

// Purge takes the staging area, the fault API's directory and the driver mount
// point, with /run/nvidia once it is empty, and nothing else.
func TestPurgeRemovesAgentState(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	h := installUnder(t, root)

	var out bytes.Buffer
	require.NoError(t, purge(h, noAgentSocket(t), false, &out))

	requireGone(t, root, "var/lib/nvml-mock", "run/mokka", "run/nvidia")
	require.FileExists(t, filepath.Join(root, "etc/keep"))
	require.Equal(t, removedLines(root), out.String())
}

// Purge prints only what existed, so a second purge prints nothing.
func TestPurgeAgainPrintsNothing(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	h := installUnder(t, root)
	require.NoError(t, purge(h, noAgentSocket(t), false, io.Discard))

	var out bytes.Buffer
	require.NoError(t, purge(h, noAgentSocket(t), false, &out))
	require.Empty(t, out.String())
}

// An attached VM blocks the purge, which would pull its GPUs' state from under
// it, until --force.
func TestPurgeRefusesWithAttachments(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	h := installUnder(t, root)
	touch(t, root, "var/lib/nvml-mock/vms/vm2/attachment.yaml")
	touch(t, root, "var/lib/nvml-mock/vms/vm1/attachment.yaml")
	// A VM directory without an attachment blocks nothing.
	require.NoError(t, os.MkdirAll(filepath.Join(root, "var/lib/nvml-mock/vms/vm3"), 0o755))

	var out bytes.Buffer
	err := purge(h, noAgentSocket(t), false, &out)
	require.EqualError(t, err, "VM attachments exist: vm1, vm2; detach them or pass --force")
	requireUntouched(t, root)
	require.FileExists(t, filepath.Join(root, "var/lib/nvml-mock/vms/vm1/attachment.yaml"))
	require.Empty(t, out.String())

	require.NoError(t, purge(h, noAgentSocket(t), true, &out))
	requireGone(t, root, "var/lib/nvml-mock", "run/mokka", "run/nvidia")
	require.Equal(t, removedLines(root), out.String())
}

// A running agent blocks the purge before anything else is looked at, and
// --force does not override it: the agent would keep writing what purge
// removes.
func TestPurgeRefusesWhileAgentRuns(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	h := installUnder(t, root)
	touch(t, root, "var/lib/nvml-mock/vms/vm1/attachment.yaml")

	socket := filepath.Join(socketDir(t), "api.sock")
	live, err := net.Listen("unix", socket)
	require.NoError(t, err)
	t.Cleanup(func() { _ = live.Close() })

	for _, force := range []bool{false, true} {
		var out bytes.Buffer
		err := purge(h, socket, force, &out)
		require.EqualError(t, err, "mokka-agent is running (fault API answers on "+socket+"); stop it first", "force=%t", force)
		requireUntouched(t, root)
		require.Empty(t, out.String())
	}
}

// A socket left by an agent that crashed refuses the connection: no agent
// runs, and the purge goes on.
func TestPurgeIgnoresAStaleSocket(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	h := installUnder(t, root)

	socket := filepath.Join(socketDir(t), "api.sock")
	stale, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	require.NoError(t, err)
	stale.SetUnlinkOnClose(false)
	require.NoError(t, stale.Close())
	require.FileExists(t, socket, "the crashed agent's socket stays behind")

	require.NoError(t, purge(h, socket, false, io.Discard))
	requireGone(t, root, "var/lib/nvml-mock", "run/mokka", "run/nvidia")
}

// A socket whose state a dial cannot tell, as a root agent's is to a user
// without access to it, says nothing about whether an agent runs, so it blocks
// the purge. A path longer than the 108 bytes of sun_path fails the dial that
// way.
func TestPurgeRefusesWhenTheSocketCannotBeChecked(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	h := installUnder(t, root)
	socket := filepath.Join(socketDir(t), strings.Repeat("s", 108)+".sock")

	var out bytes.Buffer
	err := purge(h, socket, false, &out)
	require.EqualError(t, err, "cannot tell whether mokka-agent is running: dial unix "+socket+": connect: invalid argument")
	requireUntouched(t, root)
	require.Empty(t, out.String())
}

// Removal never crosses a mount. A mount at or under a path purge removes
// blocks it, --force or not, and so does a foreign mount on the driver mount
// point, which is not the agent's own bind mount. The error lists the mount
// points in the mount table's order.
func TestPurgeRefusesAcrossMounts(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		rels []string // the mount points, below the host root
	}{
		{"a sysfs in the staging area", []string{"var/lib/nvml-mock/sys"}},
		{"a foreign mount on the driver mount point", []string{"run/nvidia/driver"}},
		{"a mount on a removed directory itself", []string{"run/mokka"}},
		{"several, in the mount table's order", []string{"run/nvidia/x", "var/lib/nvml-mock/sys", "run/mokka/y"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			h := installUnder(t, root)
			mountPoints := make([]string, 0, len(tc.rels))
			for _, rel := range tc.rels {
				mountPoints = append(mountPoints, filepath.Join(root, rel))
			}
			writeMountinfo(t, root, mountPoints...)

			var out bytes.Buffer
			err := purge(h, noAgentSocket(t), true, &out)
			require.EqualError(t, err, "refusing to purge across mounts: "+strings.Join(mountPoints, ", ")+"; unmount them first")
			requireUntouched(t, root)
			require.Empty(t, out.String())
		})
	}
}

// The mount table lists a mount point by its resolved path, and os.RemoveAll
// follows a symlink in a removed path's ancestors, so a mount under a path
// purge removes still blocks it when an ancestor is a symlink: /var/lib or
// /run reached through a link, as /var/run is.
func TestPurgeRefusesAcrossMountsBehindSymlinks(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		link string // the ancestor below the host root that is a symlink
		rel  string // the mount point, below the host root
	}{
		{"a symlinked /var", "var", "var/lib/nvml-mock/sys"},
		{"a symlinked /run", "run", "run/nvidia/driver"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			target, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			require.NoError(t, os.Symlink(target, filepath.Join(root, tc.link)))
			h := installUnder(t, root)
			// The kernel lists the mount where it is, past the symlink.
			mountPoint := filepath.Join(target, strings.TrimPrefix(tc.rel, tc.link+"/"))
			writeMountinfo(t, root, mountPoint)

			var out bytes.Buffer
			err = purge(h, noAgentSocket(t), true, &out)
			require.EqualError(t, err, "refusing to purge across mounts: "+mountPoint+"; unmount them first")
			requireUntouched(t, root)
			require.Empty(t, out.String())
		})
	}
}

// The mount table writes a space, tab, newline or backslash in a mount point
// as its octal code. Purge reads it back, so a mount below a host root that
// holds one still blocks it.
func TestPurgeDecodesEscapedMountPoints(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ name, dir string }{
		{"space", "host root"},
		{"tab", "host\troot"},
		{"newline", "host\nroot"},
		{"backslash", `host\root`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			root := filepath.Join(t.TempDir(), tc.dir)
			h := installUnder(t, root)
			sys := filepath.Join(root, "var/lib/nvml-mock/sys")
			writeMountinfo(t, root, sys)

			err := purge(h, noAgentSocket(t), false, io.Discard)
			require.EqualError(t, err, "refusing to purge across mounts: "+sys+"; unmount them first")
			requireUntouched(t, root)
		})
	}
}

// Only a mount at or under a path purge removes blocks it. One beside such a
// path, or above it as the host's own / and /run are, does not.
func TestPurgeIgnoresMountsBesideItsPaths(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	h := installUnder(t, root)
	writeMountinfo(t, root,
		"/",
		filepath.Join(root, "run"),
		filepath.Join(root, "run/nvidia-persistenced"),
		filepath.Join(root, "run/mokka-old"),
		filepath.Join(root, "var/lib/nvml-mock-old"),
	)

	var out bytes.Buffer
	require.NoError(t, purge(h, noAgentSocket(t), false, &out))
	requireGone(t, root, "var/lib/nvml-mock", "run/mokka", "run/nvidia")
	require.Equal(t, removedLines(root), out.String())
}

// /run/nvidia goes only once it is empty: what another component keeps there
// stays.
func TestPurgeKeepsNonEmptyRunNvidia(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	h := installUnder(t, root)
	touch(t, root, "run/nvidia/other")

	require.NoError(t, purge(h, noAgentSocket(t), false, io.Discard))
	require.FileExists(t, filepath.Join(root, "run/nvidia/other"))
	requireGone(t, root, "run/nvidia/driver")
}

// A host root that is not absolute, as a set but empty MOKKA_AGENT_HOST_ROOT
// gives, would purge below the working directory: purge refuses it before it
// touches anything. Not parallel: it changes the working directory.
func TestPurgeRefusesRelativeHostRoot(t *testing.T) {
	for _, tc := range []struct{ name, hostRoot string }{
		{"relative", "rel"},
		{"empty", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			installUnder(t, filepath.Join(dir, tc.hostRoot))
			kept := filepath.Join(dir, tc.hostRoot, "var/lib/nvml-mock/x")
			touch(t, dir, filepath.Join(tc.hostRoot, "var/lib/nvml-mock/x"))
			t.Chdir(dir)

			var out bytes.Buffer
			err := purge(host.New(tc.hostRoot), noAgentSocket(t), false, &out)
			require.EqualError(t, err, "refusing to purge: --host-root must be an absolute path")
			require.FileExists(t, kept)
			requireUntouched(t, filepath.Join(dir, tc.hostRoot))
			require.Empty(t, out.String())
		})
	}
}

// purgeFlags parses args through the real purge command and returns it, with
// the purge itself replaced, so a test reads what the flags produce without
// removing anything from the host.
func purgeFlags(t *testing.T, args ...string) *cli.Command {
	t.Helper()

	var got *cli.Command
	command := newCLI()
	command.Command("purge").Action = func(_ context.Context, cmd *cli.Command) error {
		got = cmd

		return nil
	}
	require.NoError(t, command.Run(t.Context(), append([]string{"node-agent", "purge"}, args...)))

	return got
}

// Purge serves standalone installs: the host is its own root, and a running
// agent answers on the standalone socket.
func TestPurgeCommandDefaults(t *testing.T) {
	t.Parallel()

	cmd := purgeFlags(t)
	require.Equal(t, "/", cmd.String("host-root"))
	require.Equal(t, "/run/mokka/api.sock", cmd.String("api-socket"))
	require.False(t, cmd.Bool("force"))
}

// --host-root reads the variable start's --host-root reads. Not parallel: it
// sets the environment.
func TestPurgeCommandReadsHostRootFromEnv(t *testing.T) {
	t.Setenv("MOKKA_AGENT_HOST_ROOT", "/srv/host")

	require.Equal(t, "/srv/host", purgeFlags(t).String("host-root"))
}

// --api-socket reads the variable start's --api-socket reads, so a shell
// carrying the unit's environment dials the socket the agent serves. Not
// parallel: it sets the environment.
func TestPurgeCommandReadsAPISocketFromEnv(t *testing.T) {
	t.Setenv("MOKKA_AGENT_API_SOCKET", "/srv/mokka/api.sock")

	require.Equal(t, "/srv/mokka/api.sock", purgeFlags(t).String("api-socket"))
}

// A blank MOKKA_AGENT_API_SOCKET, which turns start's socket off, leaves
// purge no socket to tell a running agent by, so it refuses rather than
// reading that as no agent. Not parallel: it sets the environment.
func TestPurgeCommandRefusesABlankAPISocketEnv(t *testing.T) {
	t.Setenv("MOKKA_AGENT_API_SOCKET", "")
	root := t.TempDir()
	installUnder(t, root)

	err := newCLI().Run(t.Context(), []string{"node-agent", "purge", "--host-root", root})
	require.ErrorContains(t, err, "cannot tell whether mokka-agent is running: ")
	requireUntouched(t, root)
}

// The command dials the --api-socket it is given, so an agent serving the
// fault API anywhere but the default socket still blocks the purge.
func TestPurgeCommandChecksItsAPISocket(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	installUnder(t, root)

	socket := filepath.Join(socketDir(t), "api.sock")
	live, err := net.Listen("unix", socket)
	require.NoError(t, err)
	t.Cleanup(func() { _ = live.Close() })

	err = newCLI().Run(t.Context(), []string{"node-agent", "purge", "--host-root", root, "--api-socket", socket})
	require.EqualError(t, err, "mokka-agent is running (fault API answers on "+socket+"); stop it first")
	requireUntouched(t, root)
}

// The command purges below --host-root, past an attachment with --force, and
// prints what it removed to the command's output.
func TestPurgeCommandPurgesBelowHostRoot(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	installUnder(t, root)
	touch(t, root, "var/lib/nvml-mock/vms/vm1/attachment.yaml")

	var out bytes.Buffer
	command := newCLI()
	command.Writer = &out
	require.NoError(t, command.Run(t.Context(), []string{
		"node-agent", "purge", "--host-root", root, "--api-socket", noAgentSocket(t), "--force",
	}))

	requireGone(t, root, "var/lib/nvml-mock", "run/mokka", "run/nvidia")
	require.Equal(t, removedLines(root), out.String())
}
