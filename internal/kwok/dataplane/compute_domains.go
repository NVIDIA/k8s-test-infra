// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package dataplane

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"k8s.io/apimachinery/pkg/util/sets"
	applycore "k8s.io/client-go/applyconfigurations/core/v1"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/metadata/metadatainformer"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/ptr"

	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/projection"
)

const (
	domainDriver   = "compute-domain.nvidia.com"
	domainLabel    = "resource.nvidia.com/computeDomain"
	domainSliceKey = "mokka.nvidia.com/kwok-compute-domain-slice"
	domainManager  = "mokka-kwok-compute-domain"
	domainAPI      = "resource.nvidia.com/v1beta1"
)

type domainChannels struct {
	reports *daemonReports
	retry   func(string, time.Duration)
	claims  *shardClaims
	watch   cache.SharedIndexInformer
}

func newDomainChannels(client metadata.Interface, reports *daemonReports) *domainChannels {
	gvr := schema.GroupVersionResource{Group: "resource.nvidia.com", Version: "v1beta1", Resource: "computedomains"}
	index := func(obj any) ([]string, error) {
		m := obj.(metav1.Object)
		return []string{m.GetNamespace() + "/" + string(m.GetUID())}, nil
	}
	return &domainChannels{reports: reports, watch: metadatainformer.NewFilteredMetadataInformer(client, gvr, metav1.NamespaceAll, 0, cache.Indexers{domainLabel: index}, nil).Informer()}
}

func (d *domainChannels) hasSynced() bool {
	return d.watch.HasSynced() && d.reports.watch.HasSynced()
}

func (p *nodeResourcePublisher) watchDomains(ctx context.Context) error {
	w := p.slices.domains.watch
	_, err := w.AddEventHandler(p.domainEvents())
	if err != nil {
		return err
	}
	w.RunWithContext(ctx)
	return nil
}

func (p *nodeResourcePublisher) domainEvents() cache.ResourceEventHandlerFuncs {
	removed := func(obj any) {
		if t, ok := obj.(cache.DeletedFinalStateUnknown); ok {
			obj = t.Obj
		}
		m, ok := obj.(metav1.Object)
		if !ok {
			return
		}
		p.views.mu.RLock()
		defer p.views.mu.RUnlock()
		for uid, n := range p.views.nodes {
			if n.domain == string(m.GetUID()) {
				p.queue.Add(labelTarget{rack: rackKey(n.rack), index: n.Index, uid: uid})
			}
		}
	}
	return cache.ResourceEventHandlerFuncs{
		DeleteFunc: removed,
		UpdateFunc: func(old, cur any) {
			// A relist can report a delete and recreate at the same key as an update.
			if old.(metav1.Object).GetUID() != cur.(metav1.Object).GetUID() {
				removed(old)
			}
		},
	}
}

func domainSliceName(uid types.UID) string { return "mokka-kwok-domain-" + string(uid) }

func domainDevices() []resourcev1.Device {
	devices := make([]resourcev1.Device, 0, 2)
	for _, kind := range []string{"channel", "daemon"} {
		devices = append(devices, resourcev1.Device{Name: kind + "-0", Attributes: map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{
			"type": {StringValue: ptr.To(kind)}, "id": {IntValue: ptr.To(int64(0))},
		}})
	}
	return devices
}

func (p *nodeResourcePublisher) publishDomain(ctx context.Context, node *corev1.Node, slot nodeState) error {
	name := domainSliceName(node.UID)
	if slot.rack.Node.Topology == nil || slot.rack.Node.Topology.GPUFabric == nil || slot.rack.Node.Topology.GPUFabric.Type != "NVLink" {
		if err := p.slices.removeNamed(ctx, name, node.Name, node.UID); err != nil {
			return err
		}
		_, err := p.clearDomain(ctx, node)
		return err
	}
	node, err := p.markSlice(ctx, node, domainSliceKey, name)
	if err != nil {
		return err
	}
	if err := p.slices.writePool(ctx, node, name, domainSliceKey, domainDriver, domainDevices()); err != nil {
		return err
	}
	return p.prepareChannels(ctx, node, slot)
}

func (p *nodeResourcePublisher) prepareChannels(ctx context.Context, node *corev1.Node, slot nodeState) error {
	d := p.slices.domains
	pods, _ := d.claims.pods.allocationSnapshot(node.Name)
	if pods == nil || !d.claims.hasSynced() || !d.hasSynced() {
		p.queue.AddAfter(labelTarget{name: node.Name}, time.Second)
		return nil
	}
	if err := p.preparePods(ctx, node, pods); err != nil {
		return err
	}
	pod, err := d.daemonPod(ctx, node, pods)
	if err != nil {
		return err
	}
	return d.reports.sync(ctx, node.Name, slot, pod)
}

func (p *nodeResourcePublisher) preparePods(ctx context.Context, node *corev1.Node, pods map[types.UID]*corev1.Pod) error {
	holders := sets.New[string]()
	for _, pod := range pods {
		if terminalPod(pod) {
			continue
		}
		if err := p.slices.domains.addHolders(ctx, pod, holders); err != nil {
			return err
		}
	}
	current := node.Labels[domainLabel]
	p.rememberDomain(node.UID, current)
	if holders.Has(current) {
		return nil
	}
	var desired string
	if len(holders) > 0 {
		desired = sets.List(holders)[0]
	}
	updated, err := p.applyDomainLabel(ctx, node, desired)
	if err == nil {
		p.rememberDomain(node.UID, updated.Labels[domainLabel])
	}
	return err
}

func (d *domainChannels) addHolders(ctx context.Context, pod *corev1.Pod, holders sets.Set[string]) error {
	for _, use := range podClaimNames(pod) {
		claim, err := d.claims.get(ctx, pod.Spec.NodeName, cache.ObjectName{Namespace: pod.Namespace, Name: use.claim})
		if err != nil {
			return err
		}
		if !use.ready(claim, pod) {
			continue
		}
		if err := d.addClaim(pod.Spec.NodeName, claim, holders); err != nil {
			return err
		}
	}
	return nil
}

func (d *domainChannels) addClaim(node string, claim *resourcev1.ResourceClaim, holders sets.Set[string]) error {
	for _, r := range claim.Status.Allocation.Devices.Results {
		if r.Driver != domainDriver || r.Pool != node || r.Device != "channel-0" {
			continue
		}
		id := channelDomain(claim.Status.Allocation.Devices.Config, r.Request)
		if id == "" {
			continue
		}
		// Match the real plugin's namespace check. The UID in opaque claim
		// configuration alone does not establish which namespace owns a domain.
		known, err := d.watch.GetIndexer().ByIndex(domainLabel, claim.Namespace+"/"+id)
		if err != nil {
			return err
		}
		if len(known) > 0 {
			holders.Insert(id)
		} else if d.retry != nil {
			d.retry(node, 10*time.Second)
		}
	}
	return nil
}

// Decode the driver's configs before using the last matching entry from each
// source. An invalid claim override must not select a DeviceClass default.
func channelDomain(configs []resourcev1.DeviceAllocationConfiguration, request string) string {
	selected := make(map[resourcev1.AllocationConfigSource]string, 2)
	for _, c := range configs {
		if c.Opaque == nil || (c.Source != resourcev1.AllocationConfigSourceClass && c.Source != resourcev1.AllocationConfigSourceClaim) {
			return ""
		}
		if c.Opaque.Driver != domainDriver {
			continue
		}
		id, matches, err := matchChannelConfig(c, request)
		if err != nil {
			return ""
		}
		if matches {
			selected[c.Source] = id
		}
	}
	if id, ok := selected[resourcev1.AllocationConfigSourceClaim]; ok {
		return id
	}
	return selected[resourcev1.AllocationConfigSourceClass]
}

func matchChannelConfig(c resourcev1.DeviceAllocationConfiguration, request string) (id string, matches bool, err error) {
	var config struct {
		metav1.TypeMeta
		DomainID string `json:"domainID"`
	}
	if err := json.Unmarshal(c.Opaque.Parameters.Raw, &config); err != nil {
		return "", false, err
	}
	if config.APIVersion != domainAPI {
		return "", false, fmt.Errorf("unknown ComputeDomain config version %q", config.APIVersion)
	}
	explicit := slices.Contains(c.Requests, request)
	switch config.Kind {
	case "ComputeDomainChannelConfig":
		return config.DomainID, explicit || len(c.Requests) == 0, nil
	case "ComputeDomainDaemonConfig":
		// An unscoped daemon config applies only to daemons. A daemon
		// config explicitly selected for a channel cannot prepare it.
		return "", explicit, nil
	default:
		return "", false, fmt.Errorf("unknown ComputeDomain config kind %q", config.Kind)
	}
}

func (p *nodeResourcePublisher) applyDomainLabel(ctx context.Context, node *corev1.Node, id string) (*corev1.Node, error) {
	old := node.Labels[domainLabel]
	owned := projection.ManagerOwnsLabel(node, domainManager, domainLabel)
	if old == id || old != "" && !owned {
		return node, nil
	}
	cfg := applycore.Node(node.Name).WithUID(node.UID).WithResourceVersion(node.ResourceVersion)
	if id != "" {
		cfg.WithLabels(map[string]string{domainLabel: id})
	}
	return p.nodes.Apply(ctx, cfg, metav1.ApplyOptions{FieldManager: domainManager})
}

func (p *nodeResourcePublisher) clearDomain(ctx context.Context, node *corev1.Node) (*corev1.Node, error) {
	if err := p.slices.withdrawReports(ctx, node.Name); err != nil {
		return nil, err
	}
	n, err := p.applyDomainLabel(ctx, node, "")
	if err != nil {
		return nil, err
	}
	return p.markSlice(ctx, n, domainSliceKey, "")
}

func (p *nodeResourcePublisher) withdrawPools(ctx context.Context, node *corev1.Node) (*corev1.Node, error) {
	if node.Annotations[domainSliceKey] != "" && (p.slices == nil || p.slices.domains == nil) {
		return nil, fmt.Errorf("release the ComputeDomain slice on %s with ComputeDomains enabled", node.Name)
	}
	if p.slices == nil {
		return node, nil
	}
	if err := p.slices.remove(ctx, node.Name, node.UID); err != nil {
		return nil, err
	}
	var err error
	if p.slices.domains != nil {
		node, err = p.clearDomain(ctx, node)
		if err != nil {
			return nil, err
		}
	}
	if p.dra {
		return p.markSlice(ctx, node, gpuSliceKey, "")
	}
	return node, nil
}

func (p *nodeResourcePublisher) rememberDomain(uid types.UID, id string) {
	p.views.mu.Lock()
	defer p.views.mu.Unlock()
	if n, ok := p.views.nodes[uid]; ok {
		n.domain = id
		p.views.nodes[uid] = n
	}
}
