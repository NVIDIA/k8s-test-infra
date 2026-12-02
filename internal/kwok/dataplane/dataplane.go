// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

// Package dataplane runs one replica of the rack-scoped KWOK data plane.
package dataplane

import (
	"context"
	"fmt"

	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/tools/cache"

	"github.com/NVIDIA/k8s-test-infra/internal/health"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/inventory"
	mokkaclient "github.com/NVIDIA/k8s-test-infra/pkg/generated/clientset/versioned"
	mokkainformers "github.com/NVIDIA/k8s-test-infra/pkg/generated/informers/externalversions/api/v1alpha1"
)

// FieldManager names the data plane in its API requests. All replicas share it,
// so a replica that gains a rack can take over the fields another one applied.
const FieldManager = "mokka-kwok-data-plane"

const rackUIDIndex = "rackUID"

// Replica serves the racks the control plane assigns to one shard.
type Replica struct {
	shard      string
	rackEvents cache.ResourceEventHandlerRegistration
	racks      cache.SharedIndexInformer
	pods       *shardPods
	podClient  coreclient.PodInterface
	podWatch   *cache.Reflector
	discovery  *labelPublisher
	fetcher    *rackFetcher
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

	nodes, err := metadata.NewForConfig(restConfig)
	if err != nil {
		return nil, fmt.Errorf("create metadata client: %w", err)
	}
	return newReplica(mokka, kube, nodes, cfg)
}

func newReplica(mokka mokkaclient.Interface, kube kubernetes.Interface, nodes metadata.Interface, c Config) (*Replica, error) {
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
	discovery := newLabelPublisher(kube, nodes, racks)
	views := newRackViews(pods, discovery.queue.Add)
	discovery.views = views
	fetcher := newRackFetcher(c, views)
	rackEvents, err := racks.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    fetcher.observe,
		UpdateFunc: func(_, current any) { fetcher.observe(current) },
		DeleteFunc: fetcher.remove,
	})
	if err != nil {
		return nil, err
	}
	return &Replica{
		shard: c.Shard, rackEvents: rackEvents, fetcher: fetcher,
		racks:     racks,
		pods:      pods,
		podClient: client,
		podWatch:  podWatch,
		discovery: discovery,
	}, nil
}

// Run watches the shard's racks and bound Pods until ctx ends.
func (r *Replica) Run(ctx context.Context) error {
	group, ctx := errgroup.WithContext(ctx)

	group.Go(func() error { return r.discovery.run(ctx) })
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
		return nil
	})
	group.Go(func() error {
		if cache.WaitForCacheSync(ctx.Done(), r.pods.hasSynced) {
			zap.L().Info("Rack and Pod caches synced", zap.String("shard", r.shard), zap.Int("racks", len(r.racks.GetStore().ListKeys())),
				zap.Int("boundPods", r.pods.podCount()))
		}
		return nil
	})
	return group.Wait()
}

// Readiness reports whether the replica has synced the required caches.
func (r *Replica) Readiness() health.Probe {
	if !r.rackEvents.HasSynced() || !r.pods.hasSynced() || !r.discovery.nodeWatch.HasSynced() {
		return health.Unhealthy("waiting for rack, pod and node caches")
	}
	return health.OK()
}
