// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"compress/gzip"
	"context"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/NVIDIA/k8s-test-infra/internal/controlplane/controller"
	"github.com/NVIDIA/k8s-test-infra/internal/health"
)

// Replica is the control plane replica that the HTTP API serves from. A
// Manager is one.
type Replica interface {
	// Ready reports whether the replica takes part in service: its caches
	// are synchronized and, while it leads, its controllers run.
	Ready() bool
	// RackStates answers rack state requests from the replica's caches, in
	// request order.
	RackStates(ctx context.Context, requests []controller.RackStateRequest) ([]controller.RackStateResult, error)
}

// NewRouter routes the control plane's HTTP API to the replica: the rack
// state API, and the health probes that decide whether the Service sends the
// replica requests.
func NewRouter(cfg ServerConfig, replica Replica) http.Handler {
	router := chi.NewRouter()
	router.Use(middleware.RequestID)
	router.Use(recoverPanics)
	router.NotFound(notFound)
	router.MethodNotAllowed(methodNotAllowed(router))

	rackStates := newRackStateAPI(replica, cfg.RackAPI)
	router.With(middleware.Compress(gzip.DefaultCompression, "application/json")).
		Post(rackStateBatchPath, rackStates.batchGet)

	router.Get("/healthz", health.Handler(health.OK))
	router.Get("/readyz", health.Handler(func() health.Probe {
		if replica.Ready() {
			return health.OK()
		}
		return health.Unhealthy("controller is not ready")
	}))

	return router
}
