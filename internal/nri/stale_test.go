// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package nri

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/containerd/nri/pkg/api"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/internal/nri/inject"
	"github.com/NVIDIA/k8s-test-infra/internal/syslayer"
)

// staleNode is the node's /sys with one simulated port and its interface
// index.
func staleNode(t *testing.T, index string) string {
	t.Helper()
	sysfs := t.TempDir()
	setIfindex(t, sysfs, index)
	return sysfs
}

func setIfindex(t *testing.T, sysfs, index string) {
	t.Helper()
	dir := filepath.Join(sysfs, syslayer.NetRelPath, "enp3s0f0np0")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ifindex"), []byte(index+"\n"), 0o644))
}

var topograph = &api.PodSandbox{Id: "sandbox-1", Name: "topograph-abcde", Namespace: "topograph"}

func servedContainerNRI(id, ports string) *api.Container {
	c := &api.Container{Id: id, PodSandboxId: "sandbox-1", Name: "topograph"}
	if ports != "" {
		c.Annotations = map[string]string{inject.HostSysPortsAnnotation: ports}
	}
	return c
}

// A container lists as stale once a port it was given has another
// interface, as after a node agent restart; a container the plugin gave no
// port record never does.
func TestListsContainersWhosePortsWereRecreated(t *testing.T) {
	t.Parallel()
	sysfs := staleNode(t, "38")
	var served servedPorts
	c := servedContainerNRI("c1", "enp3s0f0np0=38")
	served.remember(topograph, c, c.Annotations)
	served.remember(topograph, servedContainerNRI("c2", ""), nil)

	require.Empty(t, served.stale(sysfs), "the same interface")

	setIfindex(t, sysfs, "57")
	require.Equal(t, []string{"topograph/topograph-abcde/topograph"}, served.stale(sysfs))

	served.forget("c1")
	require.Empty(t, served.stale(sysfs))
}

// A port that leaves the node's network namespace, as when a DRA driver
// moves it into a pod, doesn't make the container stale, nor does its return
// with the same interface; deleting it and creating it again, as the agent
// does on a restart, does once the new interface is there.
func TestAPortMovedAwayAndBackIsNotStale(t *testing.T) {
	t.Parallel()
	sysfs := staleNode(t, "38")
	var served servedPorts
	c := servedContainerNRI("c1", "enp3s0f0np0=38")
	served.remember(topograph, c, c.Annotations)

	port := filepath.Join(sysfs, syslayer.NetRelPath, "enp3s0f0np0")
	require.NoError(t, os.RemoveAll(port))
	require.Empty(t, served.stale(sysfs), "the port is in a pod")

	setIfindex(t, sysfs, "38")
	require.Empty(t, served.stale(sysfs), "the port is back with the same interface")

	require.NoError(t, os.RemoveAll(port))
	setIfindex(t, sysfs, "61")
	require.Equal(t, []string{"topograph/topograph-abcde/topograph"}, served.stale(sysfs), "the port was re-created")
}

// Every stale container is listed, sorted, not only the first one found.
func TestListsEveryStaleContainerSorted(t *testing.T) {
	t.Parallel()
	sysfs := staleNode(t, "38")
	var served servedPorts
	for _, name := range []string{"b", "c", "a"} {
		c := servedContainerNRI("id-"+name, "enp3s0f0np0=38")
		c.Name = name
		served.remember(topograph, c, c.Annotations)
	}

	setIfindex(t, sysfs, "57")
	require.Equal(t, []string{
		"topograph/topograph-abcde/a",
		"topograph/topograph-abcde/b",
		"topograph/topograph-abcde/c",
	}, served.stale(sysfs))
}

// After a plugin restart or chart upgrade the runtime lists its running
// containers on registration: the plugin takes the ports from their
// annotations, and drops what it remembered before.
func TestSynchronizeReadsTheServedPortsBack(t *testing.T) {
	t.Parallel()
	sysfs := staleNode(t, "57")
	plugin := NewPlugin(DefaultConfig())
	old := servedContainerNRI("gone", "enp3s0f0np0=1")
	plugin.served.remember(topograph, old, old.Annotations)

	_, err := plugin.Synchronize(t.Context(), []*api.PodSandbox{topograph},
		[]*api.Container{servedContainerNRI("c1", "enp3s0f0np0=38"), servedContainerNRI("c2", "")})
	require.NoError(t, err)
	require.Equal(t, []string{"topograph/topograph-abcde/topograph"}, plugin.served.stale(sysfs))
	require.NotContains(t, plugin.served.containers, "gone")
}

// A stopped or removed container is no longer listed.
func TestStoppedAndRemovedContainersAreForgotten(t *testing.T) {
	t.Parallel()
	sysfs := staleNode(t, "57")
	plugin := NewPlugin(DefaultConfig())
	for _, id := range []string{"c1", "c2"} {
		c := servedContainerNRI(id, "enp3s0f0np0=38")
		plugin.served.remember(topograph, c, c.Annotations)
	}

	_, err := plugin.StopContainer(t.Context(), topograph, servedContainerNRI("c1", ""))
	require.NoError(t, err)
	require.NoError(t, plugin.RemoveContainer(t.Context(), topograph, servedContainerNRI("c2", "")))
	require.Empty(t, plugin.served.stale(sysfs))
}

// The plugin writes the list for the node agent each time it changes.
func TestWritesTheStaleListForTheAgent(t *testing.T) {
	t.Parallel()
	cfg := DefaultConfig()
	cfg.Inject.NodeSysfsPath = staleNode(t, "38")
	cfg.StalePortsPath = filepath.Join(t.TempDir(), "containers")
	plugin := NewPlugin(cfg)
	plugin.staleInterval = time.Millisecond
	c := servedContainerNRI("c1", "enp3s0f0np0=38")
	plugin.served.remember(topograph, c, c.Annotations)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { plugin.watchStale(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })

	read := func() string { b, _ := os.ReadFile(cfg.StalePortsPath); return string(b) }
	require.Eventually(t, func() bool { _, err := os.Stat(cfg.StalePortsPath); return err == nil }, 5*time.Second, time.Millisecond)
	require.Empty(t, read())

	setIfindex(t, cfg.Inject.NodeSysfsPath, "57")
	require.Eventually(t, func() bool { return read() == "topograph/topograph-abcde/topograph" }, 5*time.Second, time.Millisecond)
}

// The plugin's annotation reaches the runtime with the adjustment.
func TestTheAdjustmentCarriesItsAnnotations(t *testing.T) {
	t.Parallel()
	adjustment := adjustmentToNRI(inject.Adjustment{Annotations: map[string]string{inject.HostSysPortsAnnotation: "enp3s0f0np0=38"}})
	require.Equal(t, map[string]string{inject.HostSysPortsAnnotation: "enp3s0f0np0=38"}, adjustment.GetAnnotations())
}

// A selected container that gets per-port mounts is remembered when it is
// created.
func TestCreateContainerRemembersTheServedPorts(t *testing.T) {
	t.Parallel()
	cfg := DefaultConfig()
	cfg.Inject.HostOverlayPath = t.TempDir()
	cfg.Inject.NodeNetworkSurfaces = true
	cfg.Inject.BootIDPath = filepath.Join(t.TempDir(), "boot_id")
	cfg.Inject.OwnSysfsPath = t.TempDir()
	cfg.Inject.NodeSysfsPath = staleNode(t, "38")
	const boot = "11111111-2222-3333-4444-555555555555"
	require.NoError(t, os.WriteFile(cfg.Inject.BootIDPath, []byte(boot+"\n"), 0o644))
	require.NoError(t, os.MkdirAll(syslayer.Dir(cfg.Inject.HostOverlayPath), 0o755))
	require.NoError(t, os.WriteFile(syslayer.ReadyPath(cfg.Inject.HostOverlayPath), syslayer.ReadyMarker(boot), 0o644))
	port := syslayer.PortDir(cfg.Inject.HostOverlayPath, "enp3s0f0np0")
	require.NoError(t, os.MkdirAll(port, 0o755))
	require.NoError(t, os.Symlink("../../../pci0003:00/0003:03:00.0", filepath.Join(port, syslayer.DeviceLinkName)))
	iface := filepath.Join(cfg.Inject.NodeSysfsPath, syslayer.NetRelPath, "enp3s0f0np0")
	require.NoError(t, os.WriteFile(filepath.Join(iface, syslayer.AliasName), []byte(syslayer.PortAlias+"\n"), 0o644))
	plugin := NewPlugin(cfg)
	pod := &api.PodSandbox{Id: "sandbox-1", Name: "topograph-abcde", Namespace: "topograph",
		Labels: map[string]string{cfg.Inject.HostSysLabel: "true"}}
	container := &api.Container{Id: "c1", Name: "topograph",
		Mounts: []*api.Mount{{Source: "/sys", Destination: "/host/sys", Type: "bind"}}}

	adjustment, _, err := plugin.CreateContainer(t.Context(), pod, container)
	require.NoError(t, err)
	require.Equal(t, "enp3s0f0np0=38", adjustment.GetAnnotations()[inject.HostSysPortsAnnotation])

	setIfindex(t, cfg.Inject.NodeSysfsPath, "57")
	require.Equal(t, []string{"topograph/topograph-abcde/topograph"}, plugin.served.stale(cfg.Inject.NodeSysfsPath))
}
