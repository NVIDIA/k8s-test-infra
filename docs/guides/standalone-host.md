# Mokka on a standalone host

Serve mock GPUs on a Linux host that runs no Kubernetes, and change their
state from a test through a local API.

## What it is

The node agent that the nvml-mock DaemonSet runs in a pod, run instead as a
systemd service on the host itself, from a tarball cut from the same image. It
stages the mock driver under `/var/lib/nvml-mock` and bind-mounts it at
`/run/nvidia/driver`, so `nvidia-smi` there lists the profile's GPUs. It writes
CDI specs to `/run/cdi` and announces injected Xids on the kernel log, as a
real driver does. A test changes the simulated GPUs through the fault API on
the Unix socket `/run/mokka/api.sock`, or with `nvml-mock-ctl`.

The unit runs `node-agent start --mode=standalone`. The
[`--mode` row](../tools/node-agent.md#flags) lists the defaults that mode
changes, and
[Behaviour the flag list does not show](../tools/node-agent.md#behaviour-the-flag-list-does-not-show)
covers what it keeps across restarts.

## Requirements

- A Linux x86_64 host with systemd, and root on it. The host needs no
  Kubernetes and no container runtime.
- A Linux machine with Docker to cut the tarball. That can be another Linux
  machine, but not macOS: the script needs GNU `install -D`,
  `realpath --canonicalize-missing --no-symlinks` and `tar --owner`.
- `curl` and `openssl` for the examples below.

## Get the tarball

Standalone mode first ships in release 0.10.0. Release 0.9.0 and earlier
cannot run the unit: their `node-agent` has no `--payload-root` or `--mode`
flag, so it fails on the unit's command line.

From a checkout of this repository, on a Linux machine with Docker, check out
the tag of the release first. The profiles, the unit and the env file come
from the checkout, not from the image, so a checkout at another revision mixes
versions:

```bash
git checkout v<version>
make standalone-tarball MOKKA_IMAGE=ghcr.io/nvidia/nvml-mock:<version> STANDALONE_VERSION=<version>
```

`<version>` is a release of 0.10.0 or later. The image tag has no leading
`v`; the git tag has one. The target pulls the image for `linux/amd64` when it
is not local, copies the image's `/usr/local` tree, and writes two files:
`dist/mokka-<version>-linux-amd64.tar.gz` and
`dist/mokka-<version>-linux-amd64.tar.gz.sha256`.

Before 0.10.0 is published, or for an unreleased tree, build the image from
the checkout and cut the tarball from it:

```bash
make mokka-image MOKKA_IMAGE=mokka:dev
make standalone-tarball MOKKA_IMAGE=mokka:dev STANDALONE_VERSION=0.0.0-dev
```

The tarball unpacks to `/opt/mokka`:

| Path | Holds |
|---|---|
| `usr/local/bin/` | `node-agent`, `nvml-mock-ctl` and the image's other binaries |
| `usr/local/lib/` | The mock NVML library and the shims the agent stages |
| `usr/local/libexec/nvml-mock/` | One `nvidia-smi` per driver branch, and the container toolkit |
| `profiles/` | The GPU profiles the chart ships. `profiles/mig/` holds MIG profile tables, not profiles |
| `share/systemd/mokka-agent.service` | The systemd unit |
| `share/mokka/agent.env` | An example of `/etc/mokka/agent.env` |

The image's `usr/local/bin/nvidia-smi` is left out: it is an absolute link into
the image. Staging recreates it as `/opt/mokka/usr/local/bin/nvidia-smi`,
pointing at the `nvidia-smi` it stages, so `/opt/mokka` must stay writable.
The tarball keeps the `usr/local/bin/` directory, because staging recreates a
missing link but not its directory. Both checks below hold for a tarball the
target cut: the first prints `1`, the second `0`.

```bash
tar -tzf dist/mokka-<version>-linux-amd64.tar.gz | grep -cx './usr/local/bin/'
tar -tzf dist/mokka-<version>-linux-amd64.tar.gz | grep -cx './usr/local/bin/nvidia-smi'
```

## Install

Copy the tarball and its `.sha256` to the host, then run as root in the
directory that holds them:

```bash
sha256sum -c mokka-<version>-linux-amd64.tar.gz.sha256
mkdir -p /opt/mokka
tar -xzf mokka-<version>-linux-amd64.tar.gz -C /opt/mokka
install -m 0644 /opt/mokka/share/systemd/mokka-agent.service /etc/systemd/system/mokka-agent.service
install -D -m 0644 /opt/mokka/share/mokka/agent.env /etc/mokka/agent.env
systemctl daemon-reload
systemctl enable --now mokka-agent
```

`/etc/mokka/agent.env` sets the agent's environment variables, one per line;
[Flags](../tools/node-agent.md#flags) names the variable of each flag. As
shipped, it serves the `h100` profile and the health probes on
`127.0.0.1:9090`. To serve another profile, point `MOKKA_AGENT_CONFIG` at a
file in `/opt/mokka/profiles`, then run `systemctl restart mokka-agent`.

Comment a variable out to drop it. Never leave one blank: for most variables
an empty value counts as set and replaces the default, as the cases below show.
`GPU_COUNT`, `DRIVER_VERSION`, `MOKKA_LOG_LEVEL`, `MOKKA_LOG_FORMAT` and
`MOCK_IB` are exceptions, which read an empty value as unset.

- A blank `MOKKA_AGENT_API_SOCKET=` turns the fault API off, as
  `--api-socket=""` does.
- A blank `MOCK_NVML_KMSG=` stops the `NVRM: Xid` lines on the host kernel
  log: the agent then announces injected Xids nowhere. Set it where the
  kernel log feeds alerting, such as journald forwarding or
  node-problem-detector. Setting it back and restarting the agent prints an
  Xid line, stamped with the current time, for each Xid injected while it
  was blank and still in place: `announced.json` holds no record of it.
  Injecting a GPU again with the Xid that file still holds for it prints
  nothing.
- A blank `MOKKA_AGENT_CONFIG=` fails startup with `--config is required`.
- The unit's command line sets `--host-root`, `--payload-root` and `--mode`, and
  a flag wins over its variable, so those three variables change nothing under
  the unit. Where no flag overrides them, a blank `MOKKA_AGENT_MODE=` fails
  startup with `unknown --mode ""`, and a blank `MOKKA_AGENT_HOST_ROOT=` counts
  as set: `node-agent purge` refuses it with
  `refusing to purge: --host-root must be an absolute path`.

## Check

```bash
systemctl is-active mokka-agent
curl -fsS http://127.0.0.1:9090/readyz
/run/nvidia/driver/usr/bin/nvidia-smi -L
```

`/readyz` answers 503, so `curl -f` fails, until every component of the agent
is ready; its JSON names the components that are not. `nvidia-smi -L` lists
the profile's GPUs: eight for `h100`. `journalctl -u mokka-agent` shows the
agent's log.

If `systemctl is-active mokka-agent` prints `activating` and
`systemctl status mokka-agent` shows `activating (auto-restart)`, the agent
keeps exiting at startup, for example over a bad `/etc/mokka/agent.env`. The
unit restarts it every 5 s without end and never shows `failed`.
`journalctl -u mokka-agent` shows the error on each attempt.

## Inject a fault

As root on the host, through the socket:

```bash
# Every GPU, under each name a target can use: index, UUID, serial and bus ID.
curl -fsS --unix-socket /run/mokka/api.sock http://localhost/v1/gpus

# Uncorrectable ECC on the GPU with serial 1562821083901, raising Xid 79.
curl -fsS --unix-socket /run/mokka/api.sock -X POST \
  -d '{"mode":"ecc_uncorrectable","xid":79}' \
  http://localhost/v1/gpus/serial:1562821083901/fail

# The Xid on the kernel log, within about a second.
dmesg | grep 'NVRM: Xid'
```

The kernel line names the GPU by its bus ID, as a driver does. For that GPU of
the `h100` profile it ends in `NVRM: Xid (PCI:0000:1b:00): 79`.

The same with `nvml-mock-ctl`, which writes the same override document under
the same lock, so the two never lose each other's update:

```bash
/opt/mokka/usr/local/bin/nvml-mock-ctl fail --gpu serial:1562821083901 --mode ecc_uncorrectable --xid 79
/opt/mokka/usr/local/bin/nvml-mock-ctl fail --gpu serial:1562821083901 --mode healthy
```

On this host `nvml-mock-ctl` runs directly rather than through `kubectl exec`
as [Where it runs](../nvml-mock-ctl.md#where-it-runs) describes. Its default
`--file` and `--config` are the files the agent stages with `--host-root=/`, so
it needs no path flags. While the agent is stopped, the staged profile is gone,
so `serial:` and `bdf:` targets fail with
`serial and bdf targets need the profile`, and an index still works.

### Routes

| Method and path | Body | Does what `nvml-mock-ctl` does with |
|---|---|---|
| `GET /v1/gpus` | none | the profile's GPUs, as `{"gpus":[...]}` |
| `GET /v1/overrides` | none | `status` |
| `POST /v1/gpus/{target}/fail` | `mode`, required; `xid`; `after_calls` | `fail --mode --xid --after-calls` |
| `POST /v1/gpus/{target}/metrics` | any of `temp`, `power_w`, `fan`, `util`, `clocks_mhz`, `throttle` (a list), `pstate` | `temp`, `power`, `fan`, `util`, `clocks`, `throttle`, `pstate` |
| `POST /v1/gpus/{target}/set` | `fields`, the nested device fields to write | `set` |
| `DELETE /v1/gpus/{target}/overrides` | none | `reset` |

`{target}` is `all`, an index, a UUID, `serial:<serial>` or `bdf:<bus id>`, as
the [command reference](../nvml-mock-ctl.md#command-reference) describes for
`--gpu` under Targeting. A GPU
whose profile declares no `uuid` cannot be named by UUID: name it by index,
`serial:` or `bdf:`. A POST body may also carry `serial`: the change then
applies only if the GPU the target names has that serial, and otherwise fails
with 409. Field names are matched exactly, and an unknown field fails with 400.

A change answers 200 with `{"action":"<action>","gpus":[...]}`, the GPUs it
applied to. `<action>` is `fail`, `metrics` or `set` for a POST, and `reset`
for the DELETE. A failed request answers `{"error":"<text>"}` with one of these
statuses:

| Status | When |
|---|---|
| 400 | A body the route cannot use, or a value out of range |
| 404 | No GPU answers to the target |
| 409 | A target that names several GPUs, such as a serial two GPUs share, or a `serial` that does not match |
| 413 | A body over 64 KiB |
| 500 | The override document cannot be read or written |
| 503 | The agent has not staged a profile yet |

More examples:

```bash
S=/run/mokka/api.sock
# Pin GPU 0 at 85 C and 350 W.
curl -fsS --unix-socket "$S" -X POST -d '{"temp":85,"power_w":350}' http://localhost/v1/gpus/0/metrics
# Write a device field on the GPU at bus ID 0000:4a:00.0.
curl -fsS --unix-socket "$S" -X POST -d '{"fields":{"thermal":{"temperature_gpu_c":70}}}' \
  http://localhost/v1/gpus/bdf:0000:4a:00.0/set
# The overrides in effect, then clear them all.
curl -fsS --unix-socket "$S" http://localhost/v1/overrides
curl -fsS --unix-socket "$S" -X DELETE http://localhost/v1/gpus/all/overrides
```

The socket has mode 0660 and belongs to the agent's user and group, root under
the unit, so it serves root, or a user in the agent's group. A request on it
needs no token. Callers on other machines use the TCP listener below.

## Remote callers

The fault API also serves over TCP, with TLS and a bearer token. As root on the
host, make a certificate, a key and a token. Put every name a caller will use
for the host in `subjectAltName`:

```bash
install -d -m 0700 /etc/mokka/tls
openssl req -x509 -newkey rsa:3072 -nodes -days 365 \
  -subj "/CN=$(hostname)" \
  -addext "subjectAltName=DNS:$(hostname),DNS:localhost,IP:127.0.0.1" \
  -keyout /etc/mokka/tls/tls.key -out /etc/mokka/tls/tls.crt
(umask 077; openssl rand -hex 32 > /etc/mokka/api-token)
chmod 0600 /etc/mokka/api-token /etc/mokka/tls/tls.key
```

Then turn on the four `MOKKA_AGENT_API_*` lines in `/etc/mokka/agent.env` and
restart the agent. It now listens on port 9443 on every interface:

```bash
sed -i 's/^#MOKKA_AGENT_API_/MOKKA_AGENT_API_/' /etc/mokka/agent.env
systemctl restart mokka-agent
```

A caller needs `tls.crt`, not the key, and the token. On the host itself:

```bash
curl -fsS --cacert /etc/mokka/tls/tls.crt \
  -H "Authorization: Bearer $(cat /etc/mokka/api-token)" \
  https://localhost:9443/v1/gpus
```

A request without the token answers 401. The agent trims the newline that
`openssl rand` writes. With `MOKKA_AGENT_API_ADDR` set and any of the other
three missing, the agent refuses to start; [Flags](../tools/node-agent.md#flags)
lists the errors.

## Restarts and reboots

- `systemctl restart mokka-agent` keeps the injected faults, and the record of
  the Xids already announced, so a restarted agent prints no second Xid line
  for a fault that still stands.
- A host reboot clears both, as a reboot resets real GPUs.
- The agent decides at start: it clears the faults when the boot ID or the
  profile differs from those of the last reset, which it records in
  `/var/lib/nvml-mock/standalone/boot`. The agent re-reads a live edit of the
  profile file about 100 ms after it is saved, or at the next resync, every
  `--resync-interval` (a minute by default), when no file event reaches it.
  That edit does not reset faults until the next start. So after a profile
  switch, restart the agent before injecting; otherwise that restart clears
  what you injected.
- To return to the pristine profile without a reboot, delete the record and
  restart the agent:

  ```bash
  rm /var/lib/nvml-mock/standalone/boot
  systemctl restart mokka-agent
  ```

- The agent keeps the Xid it announced for each GPU in
  `/var/lib/nvml-mock/kernellog/announced.json` across restarts, so a fault
  cleared and injected again with the same Xid code while the agent is down,
  for example with `nvml-mock-ctl`, prints no new Xid line: the restarted agent
  reads the same code it already announced. While the agent runs, the same
  blind spot lasts one poll interval, about a second.

## What changes on the host

| Path | What the agent keeps there |
|---|---|
| `/var/lib/nvml-mock` | The staging area: the driver tree, the runtime overrides, `standalone/boot` and `kernellog/announced.json` |
| `/run/nvidia/driver` | A bind mount of `/var/lib/nvml-mock/driver`, while the agent runs |
| `/run/cdi` | The CDI specs `nvidia.yaml`, `nvidia-none.yaml` and `nvml-mock-nri.yaml`, while the agent runs |
| `/run/mokka` | The fault API socket, `api.sock` |
| `/dev/kmsg` | One `NVRM: Xid` line per injected Xid and GPU |

In `/etc`, only the unit and `/etc/mokka` change; the agent leaves the
container runtime and NFD alone.

## Uninstall

Stop the unit first, then purge, as root:

```bash
systemctl disable --now mokka-agent
/opt/mokka/usr/local/bin/node-agent purge
rm -rf /etc/systemd/system/mokka-agent.service /etc/mokka /opt/mokka
systemctl daemon-reload
```

Purge tells that an agent runs only from the fault API socket, so an agent
started with `--api-socket=""`, or with another socket, passes its check. If
you moved the socket, pass the same path to purge as `--api-socket`.

Purge removes `/var/lib/nvml-mock`, `/run/mokka` and `/run/nvidia/driver`, and
prints `removed <path>` for each that existed. It refuses, and exits 1, while an agent
answers on the socket, while a VM attachment exists, or while a mount sits at
or under a path it removes. A refusal over a mount comes after purge has
released the agent's own bind mount of the driver tree, so that mount is gone
when it refuses. [purge](../tools/node-agent.md#purge) lists every refusal and
its message.

A clean stop leaves `/run/mokka` and `/run/nvidia/driver` empty, and purge
removes them. Purge keeps `/run/cdi`, because other CDI producers share it;
the agent removes its own specs on a clean stop. On a host that had no
`/run/cdi`, an empty one stays.

## Limits

- x86_64 only: the tarball ships for `amd64`.
- InfiniBand: an `--ib-mode` other than `off` is untested on a standalone host.
  The tarball holds only the image's `/usr/local`, so it lacks the
  `/etc/libibverbs.d` provider configuration and the rdma-core libraries in
  `/usr/lib` that the image keeps.
- The network surfaces are off: `--mode=standalone` turns the
  `NodeNetworkSurfaces` feature gate off, so the agent renders no NICs, runs no
  `lldpd` and serves no `/sys` overlay. `lldpd` and `lldpcli` are not in the
  tarball.
- MIG partitioning is not wired. The agent finds a board's MIG profile table
  through `MOCK_MIG_PROFILES_CONFIG`, or as a `<profile>.mig.yaml` sibling of
  the profile. The install provides neither, so the agent logs
  `MIG profile table not readable; treating the board as unpartitioned` at
  debug level and serves no MIG geometry. The chart sets
  `MOCK_MIG_PROFILES_CONFIG` to a mount of `profiles/mig/<profile>.yaml`
  whenever it ships a table for the profile.
- IMEX: on a multi-node NVLink profile (`gb200`, `gb300`, `vrnvl72`) the agent
  downloads the pinned IMEX archive from NVIDIA unless `/opt/mokka/imex` holds
  it. See `--imex-provided-dir` in [Flags](../tools/node-agent.md#flags).

## See also

- [node-agent](../tools/node-agent.md): every flag of `start` and `purge`
- [Runtime Control](../nvml-mock-ctl.md): every `nvml-mock-ctl` command
- [Node Daemon](../components/node-daemon.md): what the agent does on a node
