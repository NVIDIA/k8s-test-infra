# MEP-0018: Simulate GPU passthrough to virtual machines

Author: [Fabiano Fidêncio](https://github.com/fidencio)

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [What Mokka does today](#what-mokka-does-today)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Proposal](#proposal)
  - [What is mocked](#what-is-mocked)
  - [User Stories](#user-stories)
  - [Notes/Constraints/Caveats](#notesconstraintscaveats)
  - [Risks and Mitigations](#risks-and-mitigations)
- [Design Details](#design-details)
  - [Host module](#host-module)
  - [Guest stub driver](#guest-stub-driver)
  - [Mock libraries](#mock-libraries)
  - [Guest userspace stand-ins](#guest-userspace-stand-ins)
  - [Firmware, switches and fabric](#firmware-switches-and-fabric)
  - [Board-specific behaviour](#board-specific-behaviour)
  - [Packaging and licensing](#packaging-and-licensing)
  - [Guest image](#guest-image)
  - [Test plan](#test-plan)
  - [Current state](#current-state)
  - [Open questions](#open-questions)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
<!-- /toc -->

## Summary

This MEP adds a way to simulate an NVIDIA GPU that is passed through to a
virtual machine. A host kernel module creates PCI devices with the identity of
the GPU models Mokka already has profiles for, and lets them be bound to VFIO
and handed to a VM the way a real GPU is. Inside the VM, a stub `nvidia`
kernel module binds the device, and the mock NVML and CUDA libraries discover
their GPUs from what the kernel sees instead of from a configuration file.
Stand-ins for the daemons that a guest starts around the driver let the
guest's own bring-up run to the end.

The result is that the whole passthrough path runs unmodified on a CPU node:
the device plugin that advertises VFIO devices, the VMM that maps the device
into the guest, the guest kernel that enumerates it, and whatever brings the
driver up in the guest. `nvidia-smi` and a CUDA program in the guest then
report the GPU that was passed through.

Nothing here is specific to one VMM. The first consumer is Kata Containers,
which is where the prototype was built and tested, and the same module works
with QEMU run by hand. KubeVirt, libvirt and Cloud Hypervisor are expected to
work and are not tested yet.

## Motivation

A growing share of GPU workloads on Kubernetes run in virtual machines: Kata
Containers and Confidential Containers for isolation, KubeVirt for VM
workloads. In all of them the GPU reaches the workload by PCI passthrough, and
that path has more moving parts than the container one: IOMMU groups, VFIO,
the VMM's PCI topology, guest firmware, the guest kernel's resource
assignment, and a driver bring-up that happens inside the guest.

All of that needs hardware to test today. A change to how a runtime builds
its PCI topology, or to how the guest loads the driver, cannot be exercised in
CI without a GPU node, and a new board cannot be exercised at all until
someone has one. The boards differ in ways that matter to the VMM and the
runtime, not just to the driver: GB200 and GB300 need the GPU at its host
address in the guest, VR NVL72 is a CXL Type-2 device and needs a CXL host
bridge and memory window in the guest. Those are exactly the things a runtime
gets wrong, and exactly the things that are hard to get hardware for.

### What Mokka does today

Mokka simulates a GPU at the library boundary. The mock NVML and CUDA
libraries answer from a profile, and the node agent stages what the userspace
stack expects to find. There is no PCI device, so there is nothing to bind to
VFIO and nothing to pass to a VM.
[MEP-0007](../0007-vgpu-host-guest/README.md) describes what a vGPU guest looks
like from the inside; it does not put a device in a VM either.

### Goals

- A CPU node can expose simulated GPUs as PCI devices that bind to VFIO and
  can be passed to a VM by any VMM that supports VFIO.
- The GPU models are the ones Mokka has profiles for, selected per device,
  with the PCI identity taken from the profile.
- Inside the guest, the mock libraries report the GPUs that were actually
  passed through: their model, their count, their PCI address, and whether
  the driver is bound.
- Where a board needs something from the VMM or the runtime beyond plain
  passthrough, the simulated board needs it too, and reports it clearly when
  it is missing.
- The pieces are usable without Kubernetes, with a VMM run by hand.

### Non-Goals

- Emulating the GPU. The device has an identity and BARs backed by memory. It
  does not run firmware, and the real NVIDIA driver cannot drive it.
- Implementing the driver's ioctl interface in the stub. The real NVML and
  CUDA libraries will not work against it; the mock ones are what answers.
- Performance, interrupts, DMA, power management, SR-IOV, hot-plug. Some of
  these may come later; none is needed to exercise the passthrough path.
- vGPU and mediated devices. MEP-0007 covers the vGPU view; this MEP is about
  whole-device passthrough.
- The runtime-side support the boards turn out to need. That belongs to each
  runtime; this MEP is what makes it testable.

## Proposal

Add four things to Mokka:

1. **A host kernel module**, `mokka_pci`, that creates a PCI host bridge of
   its own with one simulated GPU per requested slot, a mock IOMMU so that
   each device has an IOMMU group, and a VFIO driver for those devices.
2. **A guest stub driver**, a kernel module named `nvidia` that binds the
   simulated devices in the guest and provides what the software around the
   driver looks for: the module and its version, the device nodes, and the
   entries under `/proc/driver/nvidia`.
3. **PCI discovery in the mock libraries**, so that with no configuration
   file they report the GPUs bound to the `nvidia` driver, pick each one's
   profile from its PCI device ID, and take the driver version from the
   loaded module.
4. **Stand-ins for the guest's daemons**: `nvidia-persistenced`, and for
   boards with an NVLink fabric `nv-fabricmanager`, its client library
   `libnvfm` and the subnet manager `nvlsm`. A guest's init starts these
   and fails the boot when they do not come up, and the real ones need the
   real driver or real links.

Success is a pod, or a VM started by hand, that was given simulated GPUs
through VFIO and in which `nvidia-smi` and a CUDA program report those GPUs,
with every component in between unmodified.

### What is mocked

The blue boxes are the mocks Mokka provides, each next to the real thing it
stands in for, drawn dashed. Everything in green is the real component,
unmodified, running against those mocks.

```mermaid
flowchart TB
    subgraph host["Host: a CPU node"]
        direction TB
        prov["Device provisioner<br/>binds devices, sets modes"]:::real
        plugin["Device plugin<br/>advertises VFIO devices"]:::real
        kubelet["kubelet and container runtime"]:::real
        runtime["VM runtime<br/>PCI topology, cold-plug"]:::real
        vmm["VMM<br/>maps BARs into the guest"]:::real
        vfio["Kernel: PCI core, VFIO, IOMMUFD"]:::real
        mokkapci["mokka_pci<br/>host bridge, mock IOMMU, VFIO driver<br/>GPUs, NVLink switches, ConnectX"]:::mock
        hw["GPU hardware and firmware"]:::replaced
    end

    subgraph guest["Guest VM"]
        direction TB
        gkernel["Guest kernel<br/>PCI enumeration, BAR assignment,<br/>module signature check"]:::real
        stub["nvidia stub module"]:::mock
        driver["NVIDIA driver"]:::replaced
        init["Guest init<br/>loads the driver, starts the daemons"]:::real
        standins["Stand-in daemons"]:::mock
        daemons["nvidia-persistenced, Fabric Manager,<br/>libnvfm, nvlsm"]:::replaced
        agent["Guest agent<br/>CDI injection, container start"]:::real
        tools["NVIDIA tools<br/>nvidia-ctk, nvidia-cdi-hook, nvidia-smi"]:::real
        mocklibs["Mock NVML and CUDA<br/>GPUs taken from the PCI bus"]:::mock
        reallibs["NVML and CUDA"]:::replaced
        workload["Container workload"]:::real
    end

    prov --> vfio
    plugin --> kubelet --> runtime --> vmm --> vfio --> mokkapci
    mokkapci -. "mocks" .-> hw
    vmm ==> gkernel
    gkernel --> stub
    stub -. "mocks" .-> driver
    init --> stub
    init --> standins
    standins -. "mocks" .-> daemons
    init --> agent --> tools --> mocklibs
    agent --> workload --> mocklibs
    mocklibs --> stub
    mocklibs -. "mocks" .-> reallibs

    classDef real fill:#d7f2dc,stroke:#2e7d32,color:#12301a
    classDef mock fill:#d9e8fb,stroke:#1f5fa8,color:#10263f
    classDef replaced fill:#f4f4f4,stroke:#9a9a9a,color:#5a5a5a,stroke-dasharray:4 3
```

### User Stories

#### A runtime developer changing the PCI topology

I change how my runtime places passed-through devices in the guest. I load
`mokka_pci` with two GPUs on my development machine, run a pod that asks for
both, and see whether the guest still finds them, at which addresses, and
whether the driver bring-up in the guest still succeeds.

#### A CI job for a GPU runtime class

The job runs on an ordinary runner. It loads the host module, deploys the
runtime and its device plugin, and runs the same GPU test pods that today
need a GPU node. A regression in the device plugin, the VMM arguments, the
guest image or the CDI generation in the guest fails the job.

#### Bringing up a new board before hardware arrives

A new board needs the VMM to do something new. The simulated board carries
the same requirement, so the runtime and VMM work can start, and be tested
for the failure modes, before anyone has the hardware on their desk.

### Notes/Constraints/Caveats

- The simulated device tests the path to the driver, not the driver. A bug in
  the real driver, or in how the real driver reacts to a topology, is out of
  reach.
- The link between the stub driver and the mock libraries is sysfs: which
  devices are bound, their IDs and addresses, the module version. Everything
  else `nvidia-smi` prints still comes from the profile.
- Board-specific behaviour is modelled from what the NVIDIA QEMU tree does
  for each board, since that is where the requirements are written down. It
  follows that tree and has to be kept in step with it.

### Risks and Mitigations

- **A kernel module on the test host.** A bug in it can take the node down.
  The module only creates devices in a PCI domain of its own, touches no real
  hardware, and is meant for disposable nodes and CI runners. The
  documentation says so.
- **Kernel API churn.** The module uses PCI host bridge, IOMMU and VFIO
  interfaces that change between kernel releases. CI builds it against the
  kernels we claim to support, and the supported range is stated.
- **Following unmerged interfaces.** The CXL presentation imitates a VFIO
  interface that is not upstream yet. It is isolated in the module and marked
  as provisional until the kernel side settles.
- **False confidence.** A passing simulated test is not a passing hardware
  test. The documentation lists what is and is not modelled per board.

## Design Details

### Host module

`mokka_pci` takes the list of devices as a module parameter, one PCI device
ID per slot. Most are GPUs; an NVLink switch and a ConnectX that manages
switches can be listed too, and are described further down:

```console
# modprobe mokka_pci gpus=2330,2330
# lspci -D -n -d 10de:
ff00:00:01.0 0302: 10de:2330
ff00:00:02.0 0302: 10de:2330
```

- **PCI.** A software host bridge in a PCI domain of its own (`ff00`) with an
  emulated configuration space per device: vendor, device and subsystem IDs
  and class from the model, three 64-bit BARs. The BAR sizes follow the
  model, and the large one can be overridden with `bar1_size`.
- **IOMMU.** A mock IOMMU driver attached to those devices only. It gives
  each device an IOMMU group and accepts mappings without programming
  anything, which is all VFIO and IOMMUFD need from it.
- **VFIO.** A variant driver on top of `vfio-pci-core`. BAR reads, writes and
  mmap are served from lazily allocated memory, so a VMM maps the BARs into
  the guest as it would real ones.
- **Binding.** The devices are claimed for the VFIO driver as they appear, so
  that a host GPU driver such as `nouveau` never probes them.
- **Removal.** The devices are unplugged through a parameter before the
  module is removed, so that a held device makes the unload fail cleanly.

The model table in the module has one row per profile: device ID, subsystem
ID, name, BAR size, and the board-specific flags below. It is the only place
where the module duplicates the profiles; generating it from them is an open
question.

### Guest stub driver

A kernel module named `nvidia` that binds devices with NVIDIA's vendor ID and
the class of a GPU. It provides:

- `MODULE_VERSION` and `/sys/module/nvidia/version`, set at build time. This
  is the single source of the driver version in the guest.
- The character devices the userspace stack opens, and
  `/proc/driver/nvidia/version` and `/proc/driver/nvidia/gpus/*/information`
  in the real driver's format.
- The board checks described below.

It implements none of the driver's ioctls. A second module,
`nvidia-uvm`, registers only its character device, so that software which
loads both and creates the device node finds both.

The same module binds simulated NVLink switches, as the real driver's
NVSwitch part does, and leaves under `/proc/driver/nvidia-nvswitch` what the
Fabric Manager stand-in needs to know about the board.

### Mock libraries

With no configuration file, the mock NVML library builds its configuration
from sysfs:

- A GPU is a PCI device with NVIDIA's vendor ID that is bound to the `nvidia`
  driver. Its device ID selects the profile, and its PCI address is what
  NVML reports as the bus ID.
- The driver version comes from `/sys/module/nvidia/version`.
- When there are GPUs and none is bound, initialisation returns
  `ERROR_DRIVER_NOT_LOADED`, as the real library does.
- The profiles are embedded in the library, so the guest needs no extra
  files.

The mock CUDA library counts devices the same way, and reports none when
there are GPUs and none is bound.

A configuration file still takes precedence, so nothing changes for existing
installs.

### Guest userspace stand-ins

A guest's init does more than load the driver. NVRC, the init of a Kata
guest, starts `nvidia-persistenced` and holds the boot until the daemon says
it is ready. In a guest that was given NVLink switches and no GPU, a Service
VM, it starts the subnet manager and Fabric Manager instead. The real
binaries cannot run here: they talk to the real driver or train real links.

- `nvidia-persistenced` creates the real daemon's socket, logs the line the
  init waits for, and stays alive.
- `nv-fabricmanager` comes up only where there are switches. It holds the
  partition table Fabric Manager has for a board of that many GPUs, and the
  table behaves like the real one when partitions are activated and
  deactivated. On a board with switches of its own it exits when the
  directory `TOPOLOGY_FILE_PATH` names cannot be opened.
- `libnvfm` has the real client library's name and the calls a client uses
  to list, activate and deactivate partitions. The SDK's structures are
  reproduced to the byte, so an unmodified client such as `fmclient` works.
- `nvlsm` takes the real subnet manager's options and stays alive. It exits
  when its options file, or a file that one names, cannot be read.

A stand-in has to fail where the real daemon fails, whenever the cause is
something the guest image or the guest's init got wrong. A guest that would
not boot with the real daemons must not boot with these, or the simulation
hides the bugs it is there to find. So the stand-ins keep more than the
start-up contract: they look for their configuration files where the real
ones do, at the paths the real packages use, and exit as the real ones do
when a file is out of reach. What they do not keep is any failure that comes
from the hardware.

The stand-ins are written from open sources only: the structures and
statuses from kata-device-plugin's bindings, the driver's names and files
from open-gpu-kernel-modules, the start-up contract from NVRC, and the
ConnectX's command interface from the Linux `mlx5` driver. The two options
of `nvlsm` that name another file are taken from the configuration file the
package ships. Fabric Manager's real protocol is not public and is not used;
the daemon and the library speak one of their own.

The NVIDIA tools that only read through NVML, such as `nvidia-smi`,
`nvidia-ctk` and `nvidia-cdi-hook`, run unmodified against the mock library.

### Firmware, switches and fabric

Tools on the host look at a GPU before any VM starts, and some boards have
more than GPUs on them. The host module covers what those tools touch:

- **Firmware mailbox.** The registers through which host tools read and
  switch a GPU's confidential computing mode are emulated for H100, and for
  Blackwell and Rubin GPUs, each with its own protocol. A mode switch takes
  effect at the next reset, as on hardware.
- **NVLink switches.** An H100 board's switches appear as PCI devices that
  bind to VFIO like the GPUs. Each GPU carries the firmware slot label that
  ties it to its position on the board.
- **ConnectX.** On B200 and later boards the switches are reached through
  management functions of a ConnectX. The simulated one has those functions
  and answers the kernel's `mlx5` driver well enough for a guest to bring up
  an InfiniBand port. The port carries no traffic.

### Board-specific behaviour

The aim is that a simulated board fails where the real one would when the VMM
or the runtime does not give it what it needs.

| Board | What it needs | How it is simulated |
| --- | --- | --- |
| All | BARs of up to 1 TiB mapped into the guest | BARs backed by lazily allocated memory |
| GB200, GB300 | GPU BAR1 at its host address in the guest, for direct GPU to NIC traffic | Host BARs placed where a Grace host has them; the host address is published in a register and the stub reports whether the guest matches it |
| VR NVL72 | CXL Type-2 passthrough: a CXL host bridge and fixed memory window in the guest | The host module presents the device through the VFIO CXL interface; the stub refuses a device whose memory is in no CXL window |

The GB200 and GB300 check is reported and not enforced, because the real
board works for compute without it. The VR check is enforced, because the
real driver cannot use the device without its CXL memory.

### Packaging and licensing

- The host module is delivered as a DKMS source tarball, so that it follows
  the node's kernel. DKMS skips kernels the module cannot be built for,
  those older than 7.0 or without the options it needs, and does not fail
  their installation.
- The guest stub is built against the guest kernel of whoever consumes it.
- Both modules have to be GPL-2.0 to load. They live in a directory of their
  own with their licence recorded there, separate from the Apache-2.0 code.

### Guest image

What goes into the guest has to agree with the guest it goes into, in more
ways than the kernel version:

- A guest kernel that enforces module signatures loads the stub only when it
  is signed with a key that kernel trusts. Kata's NVIDIA guest kernel does
  enforce them, with a key that exists only inside its kernel build.
- The stub has to claim the driver version the rest of the guest was built
  for, because the tools look the driver's libraries up by it.
- The mock libraries and stand-ins have to sit where the guest's init and
  its CDI generation look for the real ones.

So the guest image is not something Mokka can build ahead of time. Mokka
ships the sources and a build interface: the stub takes the kernel tree and
the driver version, the libraries take the version they are named after.
The consumer builds them in its own pipeline, from a pinned Mokka commit.

For Kata that means the stub is built in the job that builds the NVIDIA
guest kernel, where the signing key is, and comes out signed like the real
modules. A gpu extension image for simulated GPUs is then assembled next to
the real one, from the signed stub, the mock libraries, the stand-ins and
the unmodified NVIDIA tools.

The cost is a contract between the two repositories: the consumer depends
on Mokka's build interface staying stable, and a guest-side fix in Mokka
reaches a guest only after the consumer moves its pin.

### Test plan

- Unit tests for the PCI discovery in the mock libraries, against a fake
  sysfs tree: every profile, no GPUs, GPUs with no driver, the driver
  version.
- A build job for both modules against each supported kernel.
- An end-to-end job that loads the host module, starts a VM with QEMU and
  two simulated GPUs, loads the stub in the guest, and checks `nvidia-smi`
  and a CUDA program. One model per job is enough for most; GB200 and VR run
  as well because they take different paths.
- Load, unload and reload of the host module, including with a device held.

### Current state

A prototype exists and was tested with Kata Containers running inside a
virtual machine, on x86_64 and on arm64. It was not run on bare metal.

- All eight models, one and two GPUs per pod: `nvidia-smi` and a CUDA
  program report the passed-through GPUs.
- VR NVL72: fails as intended without CXL support in the VMM. When the VMM
  provides the CXL host bridge and window the stub binds the GPU, but a
  Kata pod still does not start, because the runtime and the agent do not
  handle that topology yet.
- GB200 and GB300: reach their host address only when the VMM is told to
  place them there, and report it otherwise.
- Host tools that read a GPU through sysfs before any VM starts see it too:
  kata-device-provisioner reads the confidential computing mode of every
  model that has one, switches it on H100, B200 and VR NVL72 through a
  simulated firmware mailbox, and binds all eight models to the VFIO driver.
  A simulated NVSwitch lets it put a board of H100s into protected PCIe,
  and a simulated ConnectX with switch-management functions lets it bind the
  fabric of a B200 board. In a guest, the stub driver binds the switches.
- An H100 board has a fabric to manage: the GPUs carry firmware slot labels,
  and stand-ins for Fabric Manager and its client library keep the board's
  partition table in the VM that gets the switches. The real client
  activates a layout there and publishes it, and kata-device-plugin then
  advertises the partitions as NVLink units. NVRC, as the guest's init,
  recognises the Service VM and starts the stand-in from the extension image.
- A B200 board's fabric goes through a ConnectX, and the simulated one
  answers the kernel's mlx5 driver well enough for the guest to have an
  InfiniBand port. NVRC finds that port and starts the subnet manager and
  Fabric Manager stand-ins on its GUID. The port carries no traffic.
- On a single-node Kubernetes cluster, a board of eight GPUs with a
  ConnectX-managed fabric was run end to end with Kata,
  kata-device-provisioner and kata-device-plugin installed from their Helm
  chart. The provisioner bound the devices, the Service VM published a
  partition layout, the plugin advertised the matching units, and one tenant
  VM per unit saw the GPUs of its partition in `nvidia-smi`. The layouts
  `8`, `4,4`, `4,2,2`, `2,2,2,2` and `1,1,1,1,1,1,1,1` all passed. With
  eight single-GPU units, the eight tenant VMs held eight different GPUs and
  a ninth pod was not scheduled. With the one 8-GPU unit, its tenant held
  all eight, and neither a single-GPU pod nor a second 8-GPU pod could be
  scheduled.

  That run used a guest kernel without module signature enforcement and a
  guest image put together by hand, which the item on signed guest modules
  and the guest image section are about.
- A guest that fails with the real daemons fails with the stand-ins. With
  NVRC v0.1.9 and a base plus extension image, the subnet manager's files
  are under the extension's mount while its options file names them by
  absolute path ([NVIDIA/nvrc#272](https://github.com/NVIDIA/nvrc/issues/272)).
  On the cluster above, with the packaged options file in the extension,
  NVRC panics because `nvlsm` exited, as reported there. With the change
  that issue asks for added to NVRC, the Service VM comes up. The
  `TOPOLOGY_FILE_PATH` check of the Fabric Manager stand-in was not run in
  a guest.
- DKMS: the tarball installs on Ubuntu 26.04, builds for the running
  kernel and for a second installed one, and the module DKMS built was
  loaded in place of the hand-built one, with a tenant VM run on it.
- Signed guest modules: Kata's NVIDIA kernel job, changed to build the stub
  from a pinned Mokka commit, signs it with the kernel's key. A guest that
  enforces signatures refuses the unsigned stub and loads the signed one.
  That change is not merged in Kata, and the extension image is still put
  together by hand.

The code is on the `kmod-gpu-passthrough` branch of
`fidencio/k8s-test-infra`, as one small commit per step: the host module,
the guest stubs, PCI discovery in the mock libraries, and the stand-ins.
The `nvlsm` and `nv-fabricmanager` stand-ins were run from the committed
sources. `libnvfm` and `nvidia-persistenced` were tested from the
prototype's copies; the committed ones differ in their licence headers only
and were built, not run in a guest.

Not done yet: bare metal, distribution packages and a release job for the
DKMS tarball, confidential guests, VMMs other than QEMU, the gpu extension
image built by Kata's pipeline, and Mokka's own CI for any of this. GB200
and GB300 at their host addresses, and VR with CXL, were only exercised on
arm64: an x86_64 machine has no room at the addresses a Grace host uses, and
there the module places those GPUs at ordinary addresses and says so.

### Open questions

- Should the model table in the host module be generated from the profiles?
- Should PCI discovery in the mock libraries be automatic when there is no
  configuration file, as prototyped, or opt-in? Automatic changes what an
  unconfigured library reports on any machine that has NVIDIA devices on its
  PCI bus, including a developer's machine with a real GPU, and Mokka's own
  tests outside the engine packages are not isolated from that today.
- Which kernel versions do we commit to, for the host and for the guest?
- Does the chart learn to load the host module, or is that left to whoever
  provisions the node?
- Where does the end-to-end job run, given that it needs to load a kernel
  module and start a VM?
- What is the build interface a consumer can rely on for the guest pieces,
  and how is it versioned?
- Models that have no profile yet, such as newer Rubin parts, need a BAR
  layout and a firmware protocol in the host module before there is a
  profile to take them from. Where do those come from?

## Drawbacks

- Mokka gains kernel code, with a different licence, toolchain and failure
  mode from everything else in the repository.
- The module has to track kernel interfaces, and the board behaviour has to
  track a QEMU tree that is not upstream.
- It widens what Mokka claims to simulate, and with it the room for a test
  that passes here and fails on hardware.

## Alternatives

- **Emulate the GPU in the VMM.** A QEMU device model would need no host
  module, but it ties the simulation to one VMM, needs a patched VMM, and
  skips VFIO, the IOMMU and the device plugin, which is half of what goes
  wrong.
- **vfio-user.** A userspace device server avoids the kernel module, but the
  VMM has to support vfio-user, the device plugin and runtime do not see a
  PCI device on the host, and the path tested is no longer the one used with
  hardware.
- **A mediated device.** The kernel's sample mdev drivers show the approach,
  but the device then appears as an mdev and not as a PCI device with an
  IOMMU group, and runtimes treat the two differently.
- **Keep the simulation in the guest only.** Run the mock libraries in the VM
  with a configuration file and pass nothing through. This is possible today
  and tests none of the passthrough path.
- **Use a real, cheap PCI device as a stand-in.** Passing any PCI device
  through exercises VFIO, but nothing downstream recognises it as a GPU, and
  it still needs hardware.
