# mokka-procfs-hook

An OCI `createContainer` hook that shows the simulated GPUs at
`/proc/driver/nvidia` inside a node daemon's container. The
[NRI plugin](nri-plugin.md#node-daemons-that-read-the-node) adds it only to
containers selected as node daemons, and only on a node where the node agent
installed it. Nobody runs it by hand.

## Why a hook

A static Go binary reads `/proc/driver/nvidia/gpus/*/information` directly, so
neither `LD_PRELOAD` nor the overlay reaches it. runc refuses a spec mount
inside `/proc`, so the mount has to be made by a hook, which runc runs in the
container's mount namespace after its mounts and before `pivot_root`.

procfs has no `mkdir`, so `/proc/driver/nvidia` cannot be created on its own.
The hook binds the whole staged `/proc/driver` instead: the node agent stages
the simulated `nvidia/` there and mirrors the node's own entries, such as
`rtc`, beside it, so the container still finds them, as copies from the
last staging (see below).

The runtime starts the hook once for every selected container, as root,
inside container setup and under a two-second deadline. So it parses its flags
with the standard library and logs plain lines to stderr rather than pull in
the project's CLI and logging libraries: fewer dependencies in a root
process, and a faster start.

## What it does

The runtime passes the container's state on standard input. The hook:

1. Waits, for at most `--wait`, until the node agent has staged `nvidia/`. If
   it is not staged by then, it mounts what is there.
2. Opens `proc/driver` under the container's root with `openat2` and
   `RESOLVE_IN_ROOT`, so a symlink in the image cannot point it anywhere on the
   node, and checks that the result is on procfs. On a kernel without
   `openat2` (before 5.6) it skips the container rather than resolve the path
   unsafely.
3. Clones the staged directory into a detached mount, makes that mount
   read-only, `nosuid`, `nodev`, `noexec` and private, and only then attaches
   it to the descriptor it resolved. A container therefore never has a
   writable `/proc/driver`, not even when the deadline ends the run halfway.
   This takes the mount API of Linux 5.12 (`open_tree`, `mount_setattr`,
   `move_mount`); on an older kernel the hook skips the container.

It exits 0 on every path, including a panic and its own `--deadline`, because
a hook that exits non-zero fails the container. At the deadline it exits
within half a second even if writing its report or log is stuck. A
container it skips starts with the node's own `/proc/driver`.

After each run it writes the outcome to a file of its own in `--reports`. The
node agent reads every report there, removes each once recorded, and reports
each run that timed out or skipped its container with a Warning Event, and the
newest run as the `procfs-hook` component of `/readyz`; see
[the component](nri-plugin.md#node-daemons-that-read-the-node).

## Command

```text
mokka-procfs-hook --source=<dir> --reports=<dir> [--deadline=2s] [--wait=1.5s]
```

| Option | Default | Purpose |
|---|---|---|
| `--source` | none | The staged `/proc/driver` to mount: `/var/lib/nvml-mock/driver/proc/driver` |
| `--reports` | none | The directory the outcome of each run is written to: `/var/lib/nvml-mock/procfs-hook/runs` |
| `--deadline` | `2s` | When the hook gives up and exits 0. Below the 5-second timeout the plugin sets, after which the runtime would fail the container |
| `--wait` | `1.5s` | How long it waits for the staged `nvidia/` |

The node agent installs the statically linked executable at
`/var/lib/nvml-mock/procfs-hook/mokka-procfs-hook`, replacing it atomically,
and marks the node as serving with `/var/lib/nvml-mock/procfs-hook/serving`,
which records the executable's size and SHA-256. The NRI plugin adds the hook
only while the marker is there and the executable still has that size: a
truncated one would crash in the runtime and fail the container, so the plugin
logs a Warning and leaves that container its own `/proc/driver` instead. The
SHA-256 is there for debugging a node; the plugin does not hash the
executable. When the node stops serving, the agent removes the marker at
once, so no new container gets the hook. It never removes the executable,
because a container the plugin adjusted just before it stopped may still run
it; the next install replaces it atomically.

The agent copies the node's own `/proc/driver` entries beside the simulated
ones each time it stages, except those named `nvidia*`, which the GPU simulators own:
on a node with a real NVIDIA driver the simulated entries still win. The
copies are snapshots from the last time it staged, so an entry whose content
changes, such as the time in `rtc`, shows the value from then, not the node's
current one.
