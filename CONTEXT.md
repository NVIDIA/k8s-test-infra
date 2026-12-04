# Mokka

Mokka simulates NVIDIA GPU and network infrastructure on CPU-only Kubernetes nodes. It presents the same low-level surfaces real hardware and drivers would, so unmodified software above the driver runs as if the devices were present.

## Language

### Simulation

**Simulate**:
What Mokka does: make software believe NVIDIA devices are present by providing the surfaces those devices would produce, without reproducing their ability to do work.
_Avoid_: Emulate, fake

**Simulated surface**:
One thing inside the Linux OS or a fabric that software reads to learn which NVIDIA devices (GPUs, NICs, switches) are present and in what state, as provided by Mokka. Examples: an NVML call, a sysfs file, a `/proc` entry, a device node, a CDI spec. Shortened to **surface** when the context is clear. Informally also called a mocked surface.
_Avoid_: Footprint, evidence surface, contract surface

**Emulator**:
An external tool that reproduces a device's function, not just its presence (for example SimX or the DSX Air hardware emulators). Mokka is not one.

**Consumer**:
Any unmodified software above the driver that reads surfaces: nvidia-smi, the device plugin, the DRA driver, GPU Operator, Slurm. An operator that creates its own surfaces is still a consumer; Mokka simulates the driver's reaction so it runs unchanged.

### Hardware description

**File mode**:
Running Mokka from the Helm chart alone, where GPU profiles and Helm values declare each node.

**Control-plane mode**:
Running Mokka with the control plane, where Kubernetes resources (rack profiles, inventories, runtime policies) declare the simulated cluster.

**sGPU**:
A simulated GPU. Used mostly as the prefix of control-plane resources describing racks and inventories of simulated GPUs (`SGPURackProfile`, `SGPUInventory`), as opposed to resources describing a simulated network fabric.

**GPU profile**:
In file mode, the description of a simulated node of one GPU type (for example GB300), holding everything needed to create its simulated surfaces, including its NIC slots. Adding one makes a new GPU type available to simulate.
_Avoid_: Hardware profile, chip profile

**Rack profile**:
In control-plane mode, one rack design: its GPUs and its NIC slots. A rack with another NIC model, or an extra card, is another rack design with its own rack profile.

**NIC profile**:
One NIC model as packaged on a card (for example `cx8-c8280z`): what the NIC reports about itself and every NIC configuration it can run. It holds nothing about a particular node. Built-in profiles ship with the chart; custom ones are added by an administrator.

**NIC configuration**:
One firmware configuration a NIC profile can run, declared by the device layout it produces (ports, PCI functions, RDMA devices). The same NIC shows different devices in different configurations.

**NIC slot**:
One NIC instance on a node: which NIC profile it is, where its PCI devices sit, and which GPUs it serves. Declared in a GPU profile (file mode) or a rack profile (control-plane mode).

**Inventory**:
In control-plane mode, the description of one simulated cluster: its rack groups and the NIC configuration each slot runs. The profile is the menu; the inventory places the order.

**Rack group**:
Racks in an inventory that share a rack profile and the NIC configurations selected for their slots.

**Node state**:
Every value one node's surfaces show, resolved from several sources: its GPU and NIC profiles (file mode) or what the control plane declares for the node, plus its overrides. Simulators render it again when it changes; they do not correct drift away from it.
_Avoid_: Desired state, resolved state

**Override**:
A sparse runtime change to the values devices report, layered on top of a profile without mutating it. It never changes which devices exist.

**Runtime policy**:
In control-plane mode, the resource that declares overrides for the sGPUs it targets.

**Capture**:
A recorded dump of the surfaces of a real node, used to derive profiles and to check generated surfaces against real hardware.
_Avoid_: Capture profile (a profile derived from a capture is still a profile)

### Cluster shape

**Fleet**:
Every simulated node in one cluster; it can mix GPU profiles.

**Node set**:
In file mode, the simulated nodes that run one GPU profile.

**Node agent**:
The per-node Mokka process that creates the simulated surfaces on its host and supervises the long-lived ones.
_Avoid_: Node daemon

### Multi-node NVLink

**Rack**:
A physical data-centre cabinet holding a fixed number of trays. A GB300 rack, for example, holds 18 compute trays of 4 GPUs, 9 NVLink switch trays and 2 top-of-rack switches for out-of-band management and BMC/console access.

**Compute tray**:
A tray in a rack that holds GPUs.

**NVLink switch tray**:
A tray in a rack that holds the NVLink switches connecting the compute trays.

**NVLink domain**:
The nodes connected through one multi-node NVLink fabric, regardless of how IMEX is configured. Defined by connectivity, not by physical placement: on NVL72 systems one rack happens to be one NVLink domain.
_Avoid_: Rack (when connectivity is meant)

**Clique**:
A partition of the NVLink fabric within an NVLink domain.
_Avoid_: NVLink clique (same thing; the short form is used)

**NVLink fabric identity**:
The pair of cluster UUID and clique ID that NVML reports for a GPU, naming the NVLink domain and clique it belongs to. It does not identify an IMEX domain or a ComputeDomain.
_Avoid_: ComputeDomain identity

**IMEX domain**:
NVLink-connected nodes whose IMEX daemons are configured as peers to coordinate GPU memory export and import. An NVIDIA term.

**IMEX channel**:
The isolation mechanism for GPU memory sharing within an IMEX domain, exposed on a node as a channel device. It controls access; it does not carry the memory traffic, which travels over NVLink.

### Failure

**Fault**:
An abnormal device state injected through a GPU profile or an override, such as an ECC error, a lost GPU, or a GPU fallen off the bus.

**Health**:
The device state a consumer reads back from the surfaces; a fault is the cause, health is what consumers observe.
