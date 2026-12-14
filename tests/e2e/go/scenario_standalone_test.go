//go:build e2e

// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/assertions"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/assertions/nvidiasmi"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/config"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/harness"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/kube"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/profile"
)

const (
	ibPingRetries    = 5
	ibPingRetrySleep = 10 * time.Second
	// The fabric scans only need the peer registries to have converged, which
	// ibping's own retry budget has already waited out by the time these run.
	ibFabricRetries    = 3
	ibFabricRetrySleep = 5 * time.Second
)

// Go port of docs/guides/standalone/demo.sh. ONE shared multi-node cluster is
// created once (BeforeAll on the outer Ordered container); each selected GPU
// profile then re-installs the chart via `helm upgrade --install` (a chart
// upgrade, not a cluster rebuild) and runs the demo's validation steps against
// that same cluster. Set E2E_PROFILES to scope which profiles run (default:
// gb200); locally `make e2e E2E_PROFILES=a100` is the fast inner loop.
var _ = Describe("nvml-mock standalone", Ordered, func() {
	var h *harness.Harness
	selectedProfiles := config.SelectedProfileNames()

	BeforeAll(func(ctx SpecContext) {
		h = setupCluster(ctx, "standalone")
	})

	// demo.sh step 11: node labels. Cluster topology is static (set by
	// docs/guides/kind.yaml), so capture it once as an informational report entry
	// rather than per profile.
	It("records node labels (informational)", Label("labels"), func(ctx SpecContext) {
		out, err := h.Kube.KubectlCombined(ctx, "get", "nodes", "--show-labels")
		Expect(err).NotTo(HaveOccurred())
		AddReportEntry("node labels", out)
	})

	for _, name := range selectedProfiles {
		Context("profile "+name, Label(name), Ordered, func() {
			var (
				p   profile.Profile
				pod kube.PodRef
			)

			BeforeAll(func(ctx SpecContext) {
				p, pod, _ = setupStandaloneProfile(ctx, h, name)
				p = withRenderedNICs(ctx, h, p)
			})

			It("publishes profile ConfigMaps in the fake-GPU-operator's discovery shape", Label("fgo"), func(ctx SpecContext) {
				assertions.FGOProfileConfigMaps(ctx, h.Kube, nvmlMockNamespace, profile.KnownProfiles)
			})

			It("lays out the mock driver files on the profile node", Label("mockfiles"), func(ctx SpecContext) {
				assertions.DevicePluginMockFiles(ctx, h.Kube, pod, p.ExpectedGPUs())
			})

			It("reports the profile GPUs via nvidia-smi", Label("nvidia-smi"), func(ctx SpecContext) {
				nvidiasmi.Inventory(ctx, h.Kube, pod, p)
			})

			It("runs the nvidia-smi of the profile's driver branch", Label("nvidia-smi"), func(ctx SpecContext) {
				// The node agent picks it from the image by the profile's
				// driver, and points the pod's own nvidia-smi at what it
				// stages. A profile on a branch the image has no binary for
				// fails here rather than with misread field values elsewhere.
				nvidiasmi.Branch(ctx, h.Kube, pod, p)
			})

			It("reports architecture-correct temperature thresholds via nvidia-smi -q -x", Label("nvidia-smi"), func(ctx SpecContext) {
				// Issue #635: pre-Ada profiles must show absolute threshold
				// rows; Ada+ keep T.Limit. Focus profiles called out there are
				// a100 (ampere) and h100 (hopper); every selected profile is
				// checked so a regression cannot hide behind E2E_PROFILES.
				nvidiasmi.TemperatureThresholds(ctx, h.Kube, pod, p)
			})

			It("reports configured encoder and FBC stats via nvidia-smi -q -x", Label("nvidia-smi"), func(ctx SpecContext) {
				// Issue #636: encoder_stats / fbc_stats were accepted by the
				// engine but silently stubbed at the C ABI. Non-zero overrides
				// prove the path is live rather than a zeroed coincidence.
				assertEncoderFBCAccounting(ctx, h, pod)
			})

			It("reports SRAM ECC counters and row-remap availability via nvidia-smi -q -x", Label("nvidia-smi"), func(ctx SpecContext) {
				// Issue #641: every SRAM row and the bank availability
				// histogram read N/A, so a consumer saw an unsupported feature
				// where a healthy GPU reports 0. The histogram expectation
				// comes from the profile, which pins it populated on Ampere and
				// later and N/A on t4.
				assertSramECCBaseline(ctx, h, pod, p)
			})

			It("reports JPEG and OFA utilization via nvidia-smi -q -x", Label("nvidia-smi"), func(ctx SpecContext) {
				// Issue #637: both readings were N/A because the NVML entry
				// points were generated stubs, so every configured value was
				// dropped. First the deployed profile's own percentages, then
				// distinct non-zero values pinned at runtime.
				nvidiasmi.JpgOfaUtilization(ctx, h.Kube, pod, p.JPEGUtilizationPct(), p.OFAUtilizationPct())
				assertJpgOfaUtilizationOverride(ctx, h, pod)
			})

			It("reports valid per-GPU PCIe identity via nvidia-smi -q -x", Label("nvidia-smi"), func(ctx SpecContext) {
				// Issue #638: Board ID was 0x0 on every device, Device Max read
				// N/A from a generated stub, and Host Max read Gen0 because the
				// internal export-table slot behind it went unserved. Checked on
				// every selected profile so the generation tracks config.
				nvidiasmi.PCIeIdentity(ctx, h.Kube, pod, p)
			})

			It("reports the profile's C2C mode via nvidia-smi", Label("nvidia-smi"), func(ctx SpecContext) {
				// Issue #639: nvmlDeviceGetC2cModeInfoV was a generated stub, so
				// GPU C2C Mode read N/A even on gb200/gb300, whose defining
				// feature is the NVLink-C2C link to Grace. The expectation comes
				// from the profile, so this same spec pins Enabled on Grace
				// boards and N/A on every other selected profile.
				nvidiasmi.C2CMode(ctx, h.Kube, pod, p)
			})

			It("reports the bare-metal virtualization mode via nvidia-smi -q -x", Label("nvidia-smi"), func(ctx SpecContext) {
				// Issue #640: the reading was N/A because
				// nvmlDeviceGetVirtualizationMode was a generated stub, so the
				// mock claimed it could not tell whether it was virtualized
				// where bare metal answers None. pmon and topo -m are checked
				// alongside it because an earlier attempt at this fix moved pmon
				// onto a different code path and segfaulted it (PR #630).
				nvidiasmi.VirtualizationMode(ctx, h.Kube, pod)
				nvidiasmi.ProcessMonitorAndTopology(ctx, h.Kube, pod)
			})

			It("resets GPUs through nvidia-smi --gpu-reset", Label("nvidia-smi"), func(ctx SpecContext) {
				// Reset runs entirely through the internal export table, where
				// the dispatcher's catch-all used to fault writing a zero count
				// through an argument that carries none on the completion slot:
				// an operator reaching for the most common GPU remediation got a
				// bare exit 139 with no output at all.
				nvidiasmi.GpuReset(ctx, h.Kube, pod, p)
			})

			It("reports the profile's platform identity via nvidia-smi", Label("nvidia-smi"), func(ctx SpecContext) {
				// Issue #642: nvmlDeviceGetPlatformInfo was a generated stub, so
				// the whole Platform Info block read N/A even on gb200/gb300,
				// leaving a Grace-Blackwell rack indistinguishable from a PCIe
				// workstation card by physical location. The expectation comes
				// from the profile, so this same spec pins the configured
				// chassis/slot/tray/host and a per-GPU module id on the NVL72
				// profiles and N/A on every other selected profile.
				nvidiasmi.PlatformIdentity(ctx, h.Kube, pod, p)
			})

			It("reports the profile's addressing mode, PDI and EGM via nvidia-smi -q -x", Label("nvidia-smi"), func(ctx SpecContext) {
				// Issue #1042: the three getters were generated stubs, so the
				// rows read N/A on every board where real hardware reports the
				// host's addressing mode, a per-GPU identifier and EGM disabled.
				// The expectation comes from the profile's driver and declared
				// mode, so a pre-580 profile pins the Function Not Found a driver
				// without the symbols renders instead.
				nvidiasmi.DeviceIdentity(ctx, h.Kube, pod, p)
			})

			It("reports a healthy fabric via nvidia-smi -q -x", Label("nvidia-smi"), func(ctx SpecContext) {
				// Issue #677: every element of the fabric health block read
				// N/A, which says the driver answered nothing rather than that
				// the fabric is well, so a consumer could not tell a healthy
				// fabric from an unknown one.
				if !p.HasFabric() {
					Skip("profile " + name + " reports no fabric (GpuFabricInfo NOT_SUPPORTED)")
				}
				nvidiasmi.FabricHealth(ctx, h.Kube, pod)
			})

			It("reports zeroed clocks-event counters via nvidia-smi -q -x", Label("nvidia-smi"), func(ctx SpecContext) {
				// Issue #678: all five counters read N/A because the perf-policy
				// field ids behind them were unhandled, so the same output block
				// reported no throttle reason active and could not say whether
				// one ever had been. A profile that has never throttled reports
				// 0 us, which is an answer where N/A is not.
				nvidiasmi.ThrottleCounters(ctx, h.Kube, pod)
			})

			It("reports zeroed Conf Compute protected memory via nvidia-smi -q -x", Label("nvidia-smi"), func(ctx SpecContext) {
				// Issue #711: all three rows read N/A because both NVML getters
				// behind the block were generated stubs, so the mock could not
				// say whether any memory is protected. Every real board answers
				// 0 MiB there, CC-capable or not, so the expectation is the same
				// on every selected profile rather than derived from it.
				nvidiasmi.CoCoMemory(ctx, h.Kube, pod)
			})

			It("reports no S-class units via nvidia-smi -q -u", Label("nvidia-smi"), func(ctx SpecContext) {
				// The subcommand died with "Unable to determine number of
				// available units" and exit 3 while nvmlUnitGetCount was a
				// generated stub, which reads as a driver too broken to answer
				// rather than as a node with no S-class chassis. Nothing Mokka
				// models has one, and nor does any GPU a modern driver sees, so
				// 0 is the expectation on every profile.
				//
				// This is also the only nvidia-smi surface the fan and cooling
				// entry points reach: 575 and 580 reference exactly
				// nvmlDeviceGetFanSpeed, already covered by the fan command
				// above, and nvmlUnitGetFanSpeedInfo, which the empty
				// enumeration here is what makes correctly unreachable.
				nvidiasmi.UnitInventory(ctx, h.Kube, pod)
			})

			It("reports the OEM boost ceiling via nvidia-smi -q -x", Label("nvidia-smi"), func(ctx SpecContext) {
				// Issue #712: Max Customer Boost Clocks read N/A because both
				// nvmlDeviceGetMaxCustomerBoostClock and nvmlDeviceGetClock were
				// generated stubs, so the mock could not report an OEM ceiling
				// where every real board reports one. The expectation is the
				// profile's clocks.graphics_max, and the check also requires the
				// Max Clocks row to agree with it, which is the invariant every
				// hardware capture satisfies. pmon and topo -m are re-checked
				// because nvidia-smi calls nvmlDeviceGetClock once per GPU on
				// every -q run, and a new export on that path is what segfaulted
				// pmon in PR #630.
				if p.GraphicsMaxClockMHz() == 0 {
					Skip("profile " + name + " declares no clocks.graphics_max, so the row is N/A")
				}
				nvidiasmi.MaxCustomerBoostClock(ctx, h.Kube, pod, p)
				nvidiasmi.ProcessMonitorAndTopology(ctx, h.Kube, pod)
			})

			It("lists the profile's supported clocks via nvidia-smi -q -x", Label("nvidia-smi"), func(ctx SpecContext) {
				// The expectation is the profile's table, which a unit test
				// pins to the hardware captures. N/A here says the driver
				// cannot list a single clock, and leaves `nvidia-smi -ac` no
				// pair it would accept.
				if len(p.SupportedClocks()) == 0 {
					Skip("profile " + name + " declares no supported_clocks, so the section is N/A")
				}
				nvidiasmi.SupportedClocks(ctx, h.Kube, pod, p)
			})

			It("lists the workload power profiles via nvidia-smi power-profiles", Label("nvidia-smi"), func(ctx SpecContext) {
				// Both getters behind the subcommand were generated stubs, so
				// `nvidia-smi power-profiles -l` answered "Workload Power
				// Profiles feature is not supported on this device" on every
				// profile, Blackwell included — a consumer could not discover a
				// single profile the board offers, let alone which of them
				// conflict. The expectation comes from the profile, so this one
				// spec pins the configured list on gb200/gb300 and a refusal
				// everywhere else.
				nvidiasmi.PowerProfiles(ctx, h.Kube, pod, p)
			})

			It("reports power smoothing via nvidia-smi -q -x", Label("nvidia-smi"), func(ctx SpecContext) {
				// The expectation comes from the profile, so this spec pins a
				// populated block on b200/gb200/gb300 and N/A elsewhere.
				nvidiasmi.PowerSmoothing(ctx, h.Kube, pod, p)
			})

			It("reports the node's host interface cards via nvidia-smi -q -u -x", Label("nvidia-smi"), func(ctx SpecContext) {
				// The only nvidia-smi surface that renders
				// nvmlSystemGetHicVersion. Every shipped profile models a
				// modern board, so the honest answer is a unit query that
				// succeeds and reports no cards.
				nvidiasmi.HICInfo(ctx, h.Kube, pod, nil)
			})

			It("exposes the NVLink topology (gated on fabricmanager)", Label("nvlink"), func(ctx SpecContext) {
				assertions.FabricManagerGate(ctx, h.Kube, nvmlMockNamespace, "nvml-mock", pod, config.ReadyTimeout(), config.PollInterval())
				assertions.NVLink(ctx, h.Kube, pod, p)
			})

			It("prints the captured tray's nvidia-smi topo -m, NICs included", Label("nvidia-smi", "topo-nics"), func(ctx SpecContext) {
				// #1433: on a profile whose NIC slots lay out a captured tray,
				// mock NVML answers every GPU-NIC and NIC-NIC cell from the
				// rendered PCI tree. Skips on other profiles and with the
				// NodeNetworkSurfaces gate off.
				assertTopoMatchesCapture(ctx, h, pod, p)
			})

			It("exposes the InfiniBand mock", Label("ib"), func(ctx SpecContext) {
				assertions.IBStat(ctx, h.Kube, pod, p)
				if p.IBEnabled() {
					assertions.IBVDevinfo(ctx, h.Kube, pod, p)
					// demo.sh step 8: `ibstatus | head -40` — informational dump.
					if res, err := h.Kube.ExecSh(ctx, pod, "ibstatus | head -40"); err == nil {
						AddReportEntry("ibstatus (in-pod, first 40 lines)", res.Combined())
					}
				}
			})

			It("renders the NIC sysfs files health monitors read", Label("ib", "nic-sysfs"), func(ctx SpecContext) {
				if !p.IBEnabled() {
					Skip("InfiniBand disabled for profile " + name)
				}
				assertions.NICSysfs(ctx, h.Kube, pod, p)
			})

			It("renders the PCI sysfs topology", Label("pcisysfs"), func(ctx SpecContext) {
				nicFunctions, nicRoots := nicPCI(renderedNICs(ctx, h, name))
				assertions.PCISysfs(ctx, h.Kube, pod,
					p.ExpectedGPUs(), p.ExpectedPCIBridges(), nicFunctions, p.ExpectedPCIRoots()+nicRoots)
				assertions.PCIDriverLinks(ctx, h.Kube, pod, assertions.PCIDevicesDir, nicFunctions,
					config.NodeNetworkSurfaces())
			})

			It("renders the PCI tree off the domains the host uses", Label("pcisysfs", "pci-domains"), func(ctx SpecContext) {
				requirePCIDomainsMoved(ctx, h, pod, nriPluginEnabled(ctx, h))
			})

			It("renders each NIC below its PCIe switch port, with its VPD", Label("pcisysfs", "nic-pci"), func(ctx SpecContext) {
				requireNICsBelowTheirParents(ctx, h, pod)
			})

			It("renders each NIC's RDMA device, netdev and LLDP neighbor on its function", Label("nic", "nic-surfaces"), func(ctx SpecContext) {
				requireNICSurfaces(ctx, h, name)
			})

			It("makes each Ethernet port a tap with operstate up", Label("nic", "tap-ports"), func(ctx SpecContext) {
				requireTapPorts(ctx, h, name)
			})

			It("keeps the other ports' LLDP neighbors while one port moves away and back", Label("nic", "lldp-move"), func(ctx SpecContext) {
				requireLLDPKeptWhileAPortMoves(ctx, h, name)
			})

			It("renders the kernel-module surface", Label("kmod"), func(ctx SpecContext) {
				assertions.KernelModules(ctx, h.Kube, pod, p.RDMAFabric())
			})

			It("resolves the profile's NIC declaration on every node", Label("nic"), func(ctx SpecContext) {
				waitNoNICError(ctx, h)
			})

			It("performs cross-node ibping + iblinkinfo", Label("ibping"), func(ctx SpecContext) {
				if !p.IBEnabled() {
					Skip("InfiniBand disabled for profile " + name)
				}
				server, client := ibPodPair(ctx, h)
				assertions.IBPing(ctx, h.Kube, server, client, "both", ibPingRetries, ibPingRetrySleep)
				assertions.IBLinkInfo(ctx, h.Kube, server, client, p)
			})

			It("discovers the fabric cross-node via ibnetdiscover + sminfo", Label("ibfabric"), func(ctx SpecContext) {
				if !p.IBEnabled() {
					Skip("InfiniBand disabled for profile " + name)
				}
				server, client := ibPodPair(ctx, h)
				assertions.IBNetDiscover(ctx, h.Kube, server, client, ibRemotePods(ctx, h, server), p, ibFabricRetries, ibFabricRetrySleep)
				assertions.SMInfo(ctx, h.Kube, server, client, p, ibFabricRetries, ibFabricRetrySleep)
			})

			Context("failure injection", Label("failure-injection"), Ordered, func() {
				It("starts from a healthy baseline", func(ctx SpecContext) {
					assertFailureInjectionBaseline(ctx, h, pod, p.ExpectedGPUs())
				})

				// Runtime control runs before the Helm-driven injections below:
				// the consumer (pod) is still the original, running DaemonSet pod,
				// so we validate the "both observers, no restart" path against it.
				// Each scenario maps to a documented nvml-mock-ctl example
				// (docs/nvml-mock-ctl.md) and validates the effect via nvidia-smi.
				It("injects ECC at runtime via nvml-mock-ctl without restart", Label("runtime-control"), func(ctx SpecContext) {
					assertRuntimeECCInjection(ctx, h, pod)
				})

				It("injects and clears SRAM ECC errors at runtime via nvml-mock-ctl", Label("runtime-control"), func(ctx SpecContext) {
					// Issue #641: the inject-and-clear cycle is the point —
					// simulating an SRAM fault mid-test is the capability being
					// added, and the counters must come back to 0 rather than
					// staying stuck or reverting to N/A.
					assertRuntimeSramECCInjection(ctx, h, pod, p)
				})

				It("marks all GPUs lost and recovers via nvml-mock-ctl", Label("runtime-control"), func(ctx SpecContext) {
					assertRuntimeFailAllLost(ctx, h, pod, p.ExpectedGPUs())
				})

				It("sets a per-GPU field via nvml-mock-ctl set", Label("runtime-control"), func(ctx SpecContext) {
					assertRuntimeSetField(ctx, h, pod)
				})

				It("pins a per-GPU temperature via nvml-mock-ctl set", Label("runtime-control"), func(ctx SpecContext) {
					assertRuntimeSetTemperature(ctx, h, pod)
				})

				It("pins temperature via the nvml-mock-ctl temp command", Label("runtime-control"), func(ctx SpecContext) {
					assertRuntimeTempCommand(ctx, h, pod, p)
				})

				It("resets a GPU via nvidia-smi -r, clearing its overrides", Label("runtime-control"), Label("nvidia-smi"), func(ctx SpecContext) {
					// The remediation an operator reaches for first, and the
					// only coverage of the reset export-table slots doing real
					// work: nvidia-smi must clear the injected state, not just
					// exit without crashing.
					assertGpuResetViaNvidiaSmi(ctx, h, pod)
				})

				It("pins power draw via the nvml-mock-ctl power command", Label("runtime-control"), func(ctx SpecContext) {
					assertRuntimePowerCommand(ctx, h, pod)
				})

				It("pins fan speed via the nvml-mock-ctl fan command", Label("runtime-control"), func(ctx SpecContext) {
					assertRuntimeFanCommand(ctx, h, pod)
				})

				It("pins utilization via the nvml-mock-ctl util command", Label("runtime-control"), func(ctx SpecContext) {
					assertRuntimeUtilCommand(ctx, h, pod)
				})

				It("pins SM/graphics clocks via the nvml-mock-ctl clocks command", Label("runtime-control"), func(ctx SpecContext) {
					assertRuntimeClocksCommand(ctx, h, pod)
				})

				It("sets and resets applications clocks via nvidia-smi -ac/-rac", Label("runtime-control"), Label("nvidia-smi"), func(ctx SpecContext) {
					assertApplicationsClocksViaNvidiaSmi(ctx, h, pod, p)
				})

				It("locks and unlocks GPU and memory clocks via nvidia-smi -lgc/-lmc", Label("runtime-control"), Label("nvidia-smi"), func(ctx SpecContext) {
					assertLockedClocksViaNvidiaSmi(ctx, h, pod, p)
				})

				It("tunes, activates and toggles power smoothing via nvidia-smi power-smoothing", Label("runtime-control"), Label("nvidia-smi"), func(ctx SpecContext) {
					assertPowerSmoothingViaNvidiaSmi(ctx, h, pod, p)
				})

				It("sets a throttle reason via the nvml-mock-ctl throttle command", Label("runtime-control"), func(ctx SpecContext) {
					assertRuntimeThrottleCommand(ctx, h, pod)
				})

				It("seeds a clocks-event counter via nvml-mock-ctl set", Label("runtime-control"), Label("nvidia-smi"), func(ctx SpecContext) {
					// Issue #678: a GPU carrying accrued throttle time is the
					// case worth simulating — one cause must report its own
					// total while its four siblings and the node's other GPUs
					// stay at zero.
					assertRuntimeThrottleCounterSeeding(ctx, h, pod)
				})

				It("pins the performance state via the nvml-mock-ctl pstate command", Label("runtime-control"), func(ctx SpecContext) {
					assertRuntimePStateCommand(ctx, h, pod)
				})

				It("drives the running-process list via nvml-mock-ctl set", Label("runtime-control"), func(ctx SpecContext) {
					assertRuntimeProcesses(ctx, h, pod)
				})

				It("targets a GPU by UUID via nvml-mock-ctl", Label("runtime-control"), func(ctx SpecContext) {
					assertRuntimeUUIDTargeting(ctx, h, pod)
				})

				It("reports active overrides via nvml-mock-ctl status", Label("runtime-control"), func(ctx SpecContext) {
					assertRuntimeStatus(ctx, h, pod)
				})

				It("recovers a GPU via nvml-mock-ctl fail --mode healthy", Label("runtime-control"), func(ctx SpecContext) {
					assertRuntimeHealthyRecovery(ctx, h, pod)
				})

				It("injects rising NVLink DL errors via the nvml-mock-ctl nvlink-error command", Label("runtime-control"), func(ctx SpecContext) {
					if p.ExpectedNV() == 0 {
						Skip("profile " + name + " has no NVLink switch topology; nvlink-error has no links to fault")
					}
					// nvlink -e is read through fabricmanager; gate on it being
					// ready before injecting, matching the topology assertion.
					assertions.FabricManagerGate(ctx, h.Kube, nvmlMockNamespace, "nvml-mock", pod, config.ReadyTimeout(), config.PollInterval())
					assertRuntimeNVLinkErrorInjection(ctx, h, pod)
				})

				It("degrades and restores fabric health via the nvml-mock-ctl fabric-health command", Label("runtime-control"), Label("nvidia-smi"), func(ctx SpecContext) {
					// Issue #677: one named condition must flip its own row and
					// only its own row, then clear — a fabric that degrades
					// under a running workload is the case worth simulating.
					if !p.HasFabric() {
						Skip("profile " + name + " reports no fabric; fabric-health has no health to degrade")
					}
					assertRuntimeFabricHealthInjection(ctx, h, pod)
					assertRuntimeFabricMisconfiguration(ctx, h, pod)
				})

				It("hides excluded and draining GPUs from new nvidia-smi processes", Label("runtime-control"), Label("nvidia-smi"), func(ctx SpecContext) {
					// A draining GPU and one the driver must never manage are
					// both driver state, so a fresh process must see them.
					assertRuntimeExclusionAndDrain(ctx, h, pod)
				})

				It("disables persistence mode across processes via nvidia-smi -pm 0", Label("runtime-control"), Label("nvidia-smi"), func(ctx SpecContext) {
					// A GPU in persistence mode refuses to drain, so the
					// upgrade turns it off first; the next process must read it
					// off rather than the profile's value.
					assertPersistenceModeAcrossProcesses(ctx, h, pod)
				})

				It("injects ECC uncorrectable errors", func(ctx SpecContext) {
					assertECCUncorrectableFailure(ctx, h, p.ExpectedGPUs())
				})

				It("injects lost GPU errors", func(ctx SpecContext) {
					assertLostGPUFailure(ctx, h)
				})

				It("injects fallen-off-bus errors", func(ctx SpecContext) {
					assertFallenOffBusFailure(ctx, h)
				})
			})

			// Last, next to the Helm-driven injections: the upgrade restarts
			// the DaemonSet pods, so any spec after it would exec into a pod
			// that no longer exists.
			It("reports the cards a release declares via nvidia-smi -q -u -x", Label("nvidia-smi"), func(ctx SpecContext) {
				// The chart's hic[] entries reach NVML only through the config
				// the library reads at load, so this is what proves the
				// system overlay lands in the library rather than only in the
				// DaemonSet's environment.
				nvidiasmi.HICInfo(ctx, h.Kube, upgradeWithHICs(ctx, h), configuredHICs())
			})
		})
	}
})
