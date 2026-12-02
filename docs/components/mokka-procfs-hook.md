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
`rtc`, beside it, so the container still sees them.

## What it does

The runtime passes the container's state on standard input. The hook:

1. Waits, for at most `--wait`, until the node agent has staged `nvidia/`. If
   it is not staged by then, it mounts what is there.
2. Opens `proc/driver` under the container's root with `openat2` and
   `RESOLVE_IN_ROOT`, so a symlink in the image cannot point it anywhere on the
   node, and checks that the result is on procfs. On a kernel without
   `openat2` (before 5.6) it skips the container rather than resolve the path
   unsafely.
3. Binds the staged directory over it through `/proc/self/fd`, then remounts
   the bind read-only, `nosuid`, `nodev` and `noexec`, and makes it private.
   If the remount fails it removes the bind, so a container never gets a
   writable `/proc/driver`.

It exits 0 on every path, including a panic and its own `--deadline`, because
a hook that exits non-zero fails the container. A container it skips starts
with the node's own `/proc/driver`.

After each run it writes the outcome to `--report`. The node agent reads it and
reports a hook that timed out as the `procfs-hook` component of `/readyz` and
as a `ProcfsHookTimedOut` Warning Event.

## Command

```text
mokka-procfs-hook --source=<dir> --report=<file> [--deadline=2s] [--wait=1.5s]
```

| Option | Default | Purpose |
|---|---|---|
| `--source` | none | The staged `/proc/driver` to mount: `/var/lib/nvml-mock/driver/proc/driver` |
| `--report` | none | Where the outcome of the last run is written: `/var/lib/nvml-mock/procfs-hook/last-run.json` |
| `--deadline` | `2s` | When the hook gives up and exits 0. Below the 5-second timeout the plugin sets, after which the runtime would fail the container |
| `--wait` | `1.5s` | How long it waits for the staged `nvidia/` |

The node agent installs the statically linked executable at
`/var/lib/nvml-mock/procfs-hook/mokka-procfs-hook`, replacing it atomically,
and removes it only after the NRI plugin stops.
