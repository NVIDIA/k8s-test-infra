# Security Policy

## Supported Versions

Only the latest release receives fixes. A security fix merges to `main` and
ships in the next release; when it cannot wait, maintainers cut an out-of-cycle
release from `main`. Older releases get no fixes, so upgrade to the latest
release. The [support policy](docs/support-policy.md#life-cycle) describes the
release life cycle.

## Reporting a Vulnerability

If you discover a security vulnerability in this project, please report it
responsibly.

**Please do NOT open a public GitHub issue for security vulnerabilities.**

Instead, please report them via GitHub's private vulnerability reporting:

1. Go to the [Security Advisories page](https://github.com/NVIDIA/k8s-test-infra/security/advisories)
2. Click **"Report a vulnerability"**
3. Fill in the details

Alternatively, email **psirt@nvidia.com** with:
- Description of the vulnerability
- Steps to reproduce
- Affected versions
- Any potential impact

## Response Timeline

- **Acknowledgment:** within 3 business days
- **Initial assessment:** within 10 business days
- **Fix timeline:** depends on severity, typically within 30-90 days

## Scope

This project provides **mock GPU infrastructure for testing**. It does not
handle real GPU workloads or sensitive data. However, we take security of
our CI/CD pipelines, container images, and supply chain seriously.

Areas of particular interest:
- Container image vulnerabilities
- GitHub Actions workflow security
- Supply chain integrity (dependencies, build process)
- Helm chart security (RBAC, privileges)

## Secure Development

Mokka is a test double for CI and test clusters, not production.

When enabled, the `control-plane` pod mounts a dedicated ServiceAccount token
for Kubernetes API access. Its ClusterRole grants Node reads and patches and
the Mokka resource permissions needed for reconciliation; its namespaced Role
grants leader-election Lease access in the release namespace. See the
[Mokka Control Plane](docs/control-plane.md) for its reconciliation and
single-writer lifecycle. In the node DaemonSet, only the node-agent container
mounts a ServiceAccount token, through a projected volume, since the pod
doesn't automount one. Its Role allows creating and patching Events in the
release namespace and nothing else, so the agent can record on its own pod
what it degrades without failing, such as an ignored NIC declaration. The
other containers, the optional NRI sidecar included, mount no token. The node
agent runs privileged to use bidirectional mount propagation; the other chart
containers are not privileged. The node pod shares the host's PID namespace to
restart containerd, and through it the node agent enters the host's network
namespace (`/proc/1/ns/net`): on a profile whose NICs have Ethernet ports,
such as the default `gb300`, it creates one tap per declared port there,
through the host's `/dev/net/tun`. It reads and discards every frame a port
transmits, also while a DRA driver has moved the port into a pod. It marks
each one with the alias `nvml-mock: simulated Ethernet port` and never
changes or deletes a link without it, and the kernel removes every one when
the agent process exits and closes the taps' file descriptors. When a port
has a stand-in switch, the agent also writes that switch's LLDP frames to the
port's tap through its file descriptor, and runs `lldpd` 1.0.18 as root in
the host's network namespace, limited to those ports. `lldpd` stops with the
agent. Its control socket, `/run/nvml-mock/lldpd/lldpd.socket` on the host,
and the socket's lock file belong to root with mode 0660, whatever user
`lldpd` gives them. Their directory stays root-only (0700) while `lldpd`
starts and opens (0755) only after that. The socket is read-write: a member of its group, `nodeAgent.lldp.socketGroup` (root
only by default), can reconfigure that `lldpd`, for example to send LLDP on
the node's real NICs. Setting the `NodeNetworkSurfaces` feature gate to
`false` turns all of this off. No component uses another host namespace.

Privilege is scoped per container:

| Container            | Security context                                               | Filesystem                              | User                |
|----------------------|----------------------------------------------------------------|-----------------------------------------|---------------------|
| `node-agent`         | privileged; enters the host network namespace                  | writable, to stage the mock driver tree | image default       |
| `allocation-watcher` | drops `ALL`; disallows privilege escalation                    | `readOnlyRootFilesystem`                | image default       |
| `control-plane`      | drops `ALL`; `RuntimeDefault` seccomp; no privilege escalation | `readOnlyRootFilesystem`                | non-root, UID 65532 |
| `nvml-mock-nri`      | capabilities not dropped; no privilege escalation              | writable                                | root (UID 0)        |

The privileged node agent is the exception to the other containers' explicit
`allowPrivilegeEscalation: false` setting.

Mokka's reach into a node comes from its host mounts. The node agent writes to
`/var/lib/nvml-mock`, `/run/nvidia`, `/run/cdi`, the fabricmanager state
directory, and the Node Feature Discovery features directory, and, to set up
the container runtime, to `/usr/bin`, `/usr/local/nvml-mock`,
`/etc/nvidia-container-runtime` and `/etc/containerd`, and, for `lldpd`'s
socket, to `/run/nvml-mock/lldpd`. `/sys`, the
pod-resources socket and the host's root filesystem are mounted read-only.

On GPU-only and NIC profiles, the [PCI discovery rule](docs/components/nri-plugin.md#pci-discovery)
allows the runtime to merge PCI entries from `/var/lib/nvml-mock/sys-layer`
into each eligible container's own `/sys/devices` and `/sys/bus/pci/devices`. It uses
read-only, `nosuid`, `nodev`, `noexec` overlays and private recursive binds of
host device directories outside simulated roots. Submounts retain their own
options. Selectors apply to the entire pod, including sidecars. Use narrow
selectors for trusted workloads because the merged view exposes host devices.
This rule adds no procfs hook.

On nodes whose profile declares NIC slots, with the `NodeNetworkSurfaces`
feature gate on, the NRI plugin has the container runtime run the
`mokka-procfs-hook` binary, as root, while it sets up a selected container:
only one whose pod mounts the node's `/sys` through a `hostPath` and opts in
by label or by the chart's pod selectors, outside `kube-system` and Mokka's
own pods. The hook resolves the container's `/proc/driver` with
`openat2(RESOLVE_IN_ROOT)`, so the image's symlinks cannot point it at the
node, refuses a target off procfs, and attaches a read-only, `nosuid`,
`nodev`, `noexec` mount to that resolved descriptor; it skips the container
rather than fall back to a weaker path. The node agent installs the binary in
`/var/lib/nvml-mock/procfs-hook`, which makes that directory a source of code
the runtime executes as root.

For the same containers, the NRI plugin has the runtime add read-only,
`nosuid`, `nodev`, `noexec` overlay mounts over parts of the `/sys` they mount,
whose upper entries come from `/var/lib/nvml-mock/sys-layer`, and binds each of
the node's own `/sys/devices` entries back over them with the same options
(mounts the node has under those entries keep their own options, even where
the container's `/sys` mount sets `recursiveReadOnly`).
On a node whose kernel lacks an RDMA class, it also overlays `/sys/class`
itself and binds each of the node's own classes back the same way. It skips
a `/sys` mount shared with the node, where those mounts would reach the node.
While the gate is on, and only on nodes whose profile declares NIC slots,
the NRI sidecar mounts only the node's `/sys/devices/virtual/net`,
read-only, to check that a port's interface exists. Before the plugin adds any of these
overlays, the node agent mounts one, once, in a child process with a private
mount namespace, to check that the kernel accepts it. On the same nodes, unless
`nodeAgent.rdmaModules.load` is false, the node agent mounts the node's
`/lib/modules` read-only and loads the `ib_core`, `ib_uverbs` and `ib_umad`
kernel modules where the kernel lacks their `/sys/class` directories; it never
unloads them. There the node agent also uses `CAP_MKNOD` to make the simulated
RDMA device files, mode 0666 or the profile's `umadMode`, in
`/var/lib/nvml-mock/dev/infiniband`, on character major 120, which Linux
reserves for local use; it makes none if the kernel lists a driver on 120. The
NRI plugin binds that directory read-only, `nosuid`, `nodev`, `noexec` over the
hostPath `/dev/infiniband` of a container that gets the merged `/sys`. A
privileged container's device list has the node's own files under
`/dev/infiniband`, which the runtime creates after the mounts; for each one
the simulation lacks, the plugin asks the node agent to make a placeholder of
that name, a character device on 120:129 that opens no device, in the same
directory. The agent takes these requests on a listener bound to
`127.0.0.1:9094`, which only the containers of its own pod reach, and refuses
a peer off loopback, a name that isn't a single file name, and more than 256
placeholders per node. Where it makes none, the container keeps the node's
directory, since the runtime can't create that file inside the bind.

Inputs come from the operator installing the chart rather than from untrusted
third parties, so validation is scoped accordingly: chart values are checked
against `deployments/nvml-mock/helm/nvml-mock/values.schema.json`, and the YAML
device profile is checked by `validateYAMLConfig` in
`pkg/gpu/mocknvml/engine/config.go`. Review attention goes to the error classes
this codebase can actually hit — memory handling across the CGo boundary in
`shims/` and `pkg/gpu/mocknvml`, and path handling in the code that writes to
hostPath mounts and performs NRI injection, including the procfs hook in
`internal/procfshook`.

Mokka implements no cryptography. It stores no passwords and generates no keys,
and where TLS is needed to reach the Kubernetes API server it calls `client-go`
and the Go standard library, which verify certificates by default.

## Security Analysis

CodeQL, `golangci-lint`, and `go test -race` run on every pull request and every
push to `main`. `-Wall -Wextra` gates the C shims, and
`pkg/gpu/mocknvml/engine/fuzz_test.go` provides a Go fuzz target. Dependabot
proposes weekly Go module and GitHub Actions updates, and
[OpenSSF Scorecard](https://scorecard.dev/viewer/?uri=github.com/NVIDIA/k8s-test-infra)
reports supply-chain posture publicly.
