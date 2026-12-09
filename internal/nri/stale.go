// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package nri

import (
	"context"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/containerd/nri/pkg/api"
	"go.uber.org/zap"

	"github.com/NVIDIA/k8s-test-infra/internal/fsutil"
	"github.com/NVIDIA/k8s-test-infra/internal/nri/inject"
)

// staleCheckInterval paces the comparison of served ports with the node's.
const staleCheckInterval = 10 * time.Second

// servedPorts are the running containers the plugin gave per-port mounts,
// with each port's interface index at the time. A port's mount shows the
// interface as it was then: once netdev re-creates the port, as every node
// agent restart does, the container sees the old interface, without its
// device link, until it restarts. The plugin lists those containers in a
// file the node agent turns into a Warning Event.
type servedPorts struct {
	mu         sync.Mutex
	containers map[string]servedContainer
}

type servedContainer struct {
	name  string // namespace/pod/container
	ports map[string]string
}

// remember records a container whose annotations hold its ports; any other
// is left out.
func (s *servedPorts) remember(pod *api.PodSandbox, container *api.Container, annotations map[string]string) {
	value, ok := annotations[inject.HostSysPortsAnnotation]
	id := container.GetId()
	if !ok || id == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.containers == nil {
		s.containers = map[string]servedContainer{}
	}
	s.containers[id] = servedContainer{
		name:  pod.GetNamespace() + "/" + pod.GetName() + "/" + container.GetName(),
		ports: inject.ParsePorts(value),
	}
}

func (s *servedPorts) forget(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.containers, id)
}

// reset replaces the record with the runtime's running containers.
func (s *servedPorts) reset(pods []*api.PodSandbox, containers []*api.Container) {
	byID := map[string]*api.PodSandbox{}
	for _, pod := range pods {
		byID[pod.GetId()] = pod
	}
	s.mu.Lock()
	s.containers = nil
	s.mu.Unlock()
	for _, c := range containers {
		s.remember(byID[c.GetPodSandboxId()], c, c.GetAnnotations())
	}
}

// stale lists the containers that have a port whose interface the node
// re-created since they were created, sorted. A port that is only absent
// from the node's network namespace doesn't count: a DRA driver moves ports
// into pods by design, and one it hands back keeps its interface index, so
// the container still resolves it. A port the agent deletes and creates
// again gets a new index, and counts once it is back.
func (s *servedPorts) stale(nodeSysfs string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var names []string
	for _, c := range s.containers {
		now := inject.PortIndexes(nodeSysfs, slices.Collect(maps.Keys(c.ports)))
		for port, index := range c.ports {
			if got, present := now[port]; present && got != index {
				names = append(names, c.name)
				break
			}
		}
	}
	slices.Sort(names)
	return names
}

// watchStale writes the stale containers to path, one per line, each time
// the list changes, until ctx ends.
func (p *Plugin) watchStale(ctx context.Context) {
	if p.cfg.StalePortsPath == "" {
		return
	}
	var last *string
	tick := time.NewTicker(p.staleInterval)
	defer tick.Stop()
	for {
		content := strings.Join(p.served.stale(p.cfg.Inject.NodeSysfsPath), "\n")
		if last == nil || content != *last {
			if err := fsutil.Write(p.cfg.StalePortsPath, []byte(content), 0o644); err != nil {
				zap.L().Warn("could not write the containers that need a restart to see re-created ports", zap.Error(err))
			} else {
				last = &content
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// Synchronize implements stub.SynchronizeInterface: on each registration,
// such as after a plugin restart or chart upgrade, the runtime lists its
// running containers, whose annotations say which ports the plugin gave them.
func (p *Plugin) Synchronize(_ context.Context, pods []*api.PodSandbox, containers []*api.Container) ([]*api.ContainerUpdate, error) {
	p.served.reset(pods, containers)
	return nil, nil
}

// StopContainer implements stub.StopContainerInterface.
func (p *Plugin) StopContainer(_ context.Context, _ *api.PodSandbox, container *api.Container) ([]*api.ContainerUpdate, error) {
	p.served.forget(container.GetId())
	return nil, nil
}

// RemoveContainer implements stub.RemoveContainerInterface.
func (p *Plugin) RemoveContainer(_ context.Context, _ *api.PodSandbox, container *api.Container) error {
	p.served.forget(container.GetId())
	return nil
}
