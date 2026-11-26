// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

// Package dataplane runs one replica of the rack-scoped KWOK data plane.
package dataplane

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"

	"github.com/NVIDIA/k8s-test-infra/internal/health"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/inventory"
	sgpumetadata "github.com/NVIDIA/k8s-test-infra/internal/sgpu/metadata"
	mokkaclient "github.com/NVIDIA/k8s-test-infra/pkg/generated/clientset/versioned"
	mokkainformers "github.com/NVIDIA/k8s-test-infra/pkg/generated/informers/externalversions/api/v1alpha1"
)

// FieldManager names the data plane in its API requests. All replicas share it,
// so a replica that gains a rack can take over the fields another one applied.
const FieldManager = sgpumetadata.KWOKFieldManager

const rackUIDIndex = "rackUID"

// Replica serves the racks the control plane assigns to one shard.
type Replica struct {
	claimWatch    *cache.Reflector
	kube          kubernetes.Interface
	features      Features
	prerequisites atomic.Value
	shard         string
	rackEvents    cache.ResourceEventHandlerRegistration
	events        coreclient.EventInterface
	racks         cache.SharedIndexInformer
	pods          *shardPods
	podClient     coreclient.PodInterface
	podWatch      *cache.Reflector
	nodeResources *nodeResourcePublisher
	fetcher       *rackFetcher
	allocator     *rackAllocator
}

// New validates cfg and builds the replica's clients and caches.
func New(cfg Config) (*Replica, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}

	restConfig, err := cfg.Kubernetes.restConfig()
	if err != nil {
		return nil, err
	}

	mokka, err := mokkaclient.NewForConfig(restConfig)
	if err != nil {
		return nil, fmt.Errorf("create Mokka client: %w", err)
	}

	kube, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return nil, fmt.Errorf("create Kubernetes client: %w", err)
	}

	var domains *domainChannels
	if cfg.ComputeDomains {
		domainMeta, err := metadata.NewForConfig(restConfig)
		if err != nil {
			return nil, fmt.Errorf("create ComputeDomain metadata client: %w", err)
		}
		client, err := dynamic.NewForConfig(restConfig)
		if err != nil {
			return nil, fmt.Errorf("create ComputeDomain client: %w", err)
		}
		domains = newDomainChannels(domainMeta, newDaemonReports(client, kube.CoreV1(), cfg.DriverNamespace))
	}
	return newReplica(mokka, kube, cfg, domains)
}

func newReplica(mokka mokkaclient.Interface, kube kubernetes.Interface, c Config, domains *domainChannels) (*Replica, error) {
	racks := mokkainformers.NewFilteredSGPURackInformer(mokka, 0, cache.Indexers{
		rackUIDIndex: func(obj any) ([]string, error) {
			rack, err := meta.Accessor(obj)
			if err != nil {
				return nil, err
			}
			return []string{string(rack.GetUID())}, nil
		},
	}, func(o *metav1.ListOptions) { o.LabelSelector = labels.Set{inventory.KWOKShardLabel: c.Shard}.String() })
	client := kube.CoreV1().Pods(metav1.NamespaceAll)
	bound := fields.OneTermNotEqualSelector("spec.nodeName", "").String()
	lw := &cache.ListWatch{
		ListWithContextFunc: func(ctx context.Context, opts metav1.ListOptions) (runtime.Object, error) {
			opts.FieldSelector = bound
			return client.List(ctx, opts)
		},
		WatchFuncWithContext: func(ctx context.Context, opts metav1.ListOptions) (watch.Interface, error) {
			opts.FieldSelector = bound
			return client.Watch(ctx, opts)
		},
	}
	pods := newShardPods()
	podWatch := cache.NewReflectorWithOptions(cache.ToListWatcherWithWatchListSemantics(lw, kube), &corev1.Pod{}, pods, cache.ReflectorOptions{Name: "bound Pods"})
	nodeResources := newNodeResourcePublisher(kube, racks)
	nodeResources.dra = c.GPUPublishing == "DRA"
	var claimWatch *cache.Reflector
	if nodeResources.dra || c.ComputeDomains {
		pods.claims = &shardClaims{pods: pods, client: kube.ResourceV1(), driver: c.GPUDriver, locations: make(map[cache.ObjectName]sets.Set[string])}
		claims := kube.ResourceV1().ResourceClaims(metav1.NamespaceAll)
		lw := &cache.ListWatch{ListWithContextFunc: func(ctx context.Context, o metav1.ListOptions) (runtime.Object, error) { return claims.List(ctx, o) }, WatchFuncWithContext: claims.Watch}
		claimWatch = cache.NewReflectorWithOptions(cache.ToListWatcherWithWatchListSemantics(lw, kube), &resourcev1.ResourceClaim{}, pods.claims, cache.ReflectorOptions{Name: "allocated ResourceClaims"})

		nodeResources.slices = &nodeSlices{client: kube.ResourceV1().ResourceSlices()}
		if nodeResources.dra {
			nodeResources.slices.driver = c.GPUDriver
		}
		if c.ComputeDomains {
			nodeResources.slices.domains = domains
			domains.claims = pods.claims
			nodeResources.slices.domains.retry = func(name string, delay time.Duration) { nodeResources.queue.AddAfter(labelTarget{name: name}, delay) }
			pods.notifyNode = nodeResources.enqueueName
		}
	}
	views := newRackViews(pods, nodeResources.queue.Add)
	nodeResources.views = views
	fetcher, err := newRackFetcher(c, views)
	if err != nil {
		return nil, err
	}

	allocator := &rackAllocator{
		claims:  pods.claims,
		slices:  nodeResources.slices,
		dra:     nodeResources.dra,
		records: mokka.MokkaV1alpha1().SGPURackAllocations(),
		rackAPI: mokka.MokkaV1alpha1().SGPURacks(),
		core:    kube.CoreV1(),
		racks:   racks.GetStore(),

		views: views,
	}
	rackEvents, err := racks.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    fetcher.observe,
		UpdateFunc: func(_, current any) { fetcher.observe(current) },
		DeleteFunc: fetcher.remove,
	})
	if err != nil {
		return nil, err
	}
	replica := &Replica{
		claimWatch: claimWatch,
		kube:       kube, features: c.Features,
		shard: c.Shard, rackEvents: rackEvents, fetcher: fetcher,
		events:        kube.CoreV1().Events(metav1.NamespaceAll),
		allocator:     allocator,
		racks:         racks,
		pods:          pods,
		podClient:     client,
		podWatch:      podWatch,
		nodeResources: nodeResources,
	}
	replica.prerequisites.Store("checking the configured Kubernetes APIs")
	return replica, nil
}

// Run watches the shard's racks and bound Pods until ctx ends.
func (r *Replica) Run(ctx context.Context) error {
	if !r.features.waitForAPIs(ctx, r.kube, 10*time.Second, func(reason string) { r.prerequisites.Store(reason) }) {
		return nil
	}
	group, ctx := errgroup.WithContext(ctx)

	b := record.NewBroadcaster(record.WithContext(ctx))
	defer b.Shutdown()
	b.StartRecordingToSink(&coreclient.EventSinkImpl{Interface: r.events})
	recorder := b.NewRecorder(scheme.Scheme, corev1.EventSource{Component: FieldManager})
	r.nodeResources.recorder = recorder
	r.allocator.recorder = recorder
	if r.nodeResources.dra {
		group.Go(func() error { return r.nodeResources.watchSlices(ctx, r.kube, gpuSliceKey) })
	}
	if r.features.ComputeDomains {
		group.Go(func() error { return r.nodeResources.watchSlices(ctx, r.kube, domainSliceKey) })
		group.Go(func() error { return r.nodeResources.watchDomains(ctx) })
		group.Go(func() error { return r.nodeResources.slices.domains.reports.run(ctx, r.nodeResources.enqueueName) })
	}
	if r.claimWatch != nil {
		group.Go(func() error {
			if cache.WaitForCacheSync(ctx.Done(), r.rackEvents.HasSynced) && r.fetcher.waitInitialReads(ctx) {
				r.claimWatch.RunWithContext(ctx)
			}
			return nil
		})
	}
	group.Go(func() error { return r.nodeResources.run(ctx) })
	group.Go(func() error { return r.fetcher.run(ctx) })
	group.Go(func() error { r.racks.RunWithContext(ctx); return nil })
	group.Go(func() error {
		// Populate initial rack membership before the first cluster-wide Pod list.
		if cache.WaitForCacheSync(ctx.Done(), r.rackEvents.HasSynced) && r.fetcher.waitInitialReads(ctx) {
			r.podWatch.RunWithContext(ctx)
		}
		return nil
	})
	group.Go(func() error { r.pods.runBackfills(ctx, r.podClient); return nil })
	group.Go(func() error {
		<-ctx.Done()
		r.pods.backfills.ShutDown()
		r.pods.allocations.ShutDown()
		return nil
	})
	group.Go(func() error {
		if cache.WaitForCacheSync(ctx.Done(), r.pods.hasSynced, r.claimsSynced) {
			zap.L().Info("Rack and Pod caches synced",
				zap.String("shard", r.shard),
				zap.Int("racks", len(r.racks.GetStore().ListKeys())),
				zap.Int("boundPods", r.pods.podCount()))
			r.allocator.run(ctx)
		}
		return nil
	})
	return group.Wait()
}

// Readiness reports whether the replica has synced the required caches.
func (r *Replica) Readiness() health.Probe {
	if reason := r.prerequisites.Load().(string); reason != "" {
		return health.Unhealthy("%s", reason)
	}
	if !r.rackEvents.HasSynced() || !r.pods.hasSynced() {
		return health.Unhealthy("waiting for rack and pod caches")
	}
	if !r.claimsSynced() {
		return health.Unhealthy("waiting for ResourceClaim cache")
	}
	if r.features.ComputeDomains && !r.nodeResources.slices.domains.hasSynced() {
		return health.Unhealthy("waiting for ComputeDomain cache")
	}
	return health.OK()
}

func (r *Replica) claimsSynced() bool { return r.pods.claims == nil || r.pods.claims.hasSynced() }
