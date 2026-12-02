// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package source

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/delivery"
	nvmlconfig "github.com/NVIDIA/k8s-test-infra/pkg/gpu/mocknvml/config"
)

func TestPollCandidateFence(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		failReconcile bool
		nextDelta     int64
	}{
		{name: "invalid higher allows usable lower", nextDelta: 1},
		{name: "invalid candidate allows correction at equal cursor", nextDelta: 2},
		{name: "partial mutation fences usable lower", failReconcile: true, nextDelta: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			node := delivery.NodeIdentity{NodeName: "worker-01", NodeUID: "node-instance-a"}
			data, err := os.ReadFile("../../sgpu/delivery/testdata/assigned-a100.json")
			require.NoError(t, err)
			saved, err := delivery.DecodeResponse(data, delivery.Request{Node: node})
			require.NoError(t, err)
			store := &memoryCheckpoint{stored: saved}
			offered := saved
			s := ControlPlaneSource{
				name: node.NodeName, store: store,
				lookup: func(context.Context, string) (string, error) { return node.NodeUID, nil },
				client: fetchSnapshot(func(_ context.Context, req delivery.Request) (delivery.Response, error) {
					// Every offer, including the bad NVML profile, passes wire validation.
					require.NoError(t, offered.Validate(req))
					return offered, nil
				}),
			}
			var p deliveryProgress
			var mutations []int64
			high := saved.RackDeliveryGeneration + 2
			stageErr := errors.New("stage failed after writing host state")
			failReconcile := tc.failReconcile
			apply := func(_ context.Context, state *agent.State, claim func() error) error {
				require.NotNil(t, state)
				require.NoError(t, claim())
				mutations = append(mutations, state.RackDeliveryGeneration)
				if failReconcile && state.RackDeliveryGeneration == high {
					return stageErr
				}
				return nil
			}

			require.NoError(t, s.poll(ctx, &p, apply)) // restore the last-applied snapshot
			offered.RackDeliveryGeneration = high
			if tc.failReconcile {
				require.ErrorIs(t, s.poll(ctx, &p, apply), stageErr)
				require.Equal(t, []int64{saved.RackDeliveryGeneration, high}, mutations)
			} else {
				configuration := *saved.Configuration
				nvml := *configuration.NVML
				nvml.DeviceDefaults.GPUOperationMode = &nvmlconfig.GPUOperationModeConfig{Current: "invalid"}
				configuration.NVML = &nvml
				offered.Configuration = &configuration
				require.ErrorContains(t, s.poll(ctx, &p, apply), "gpu_operation_mode.current")
				require.Equal(t, []int64{saved.RackDeliveryGeneration}, mutations)
			}
			require.Equal(t, saved, store.stored)

			offered = saved
			offered.RackDeliveryGeneration += tc.nextDelta
			if tc.failReconcile {
				require.ErrorContains(t, s.poll(ctx, &p, apply), "regresses the last-applied cursor")
				require.Equal(t, []int64{saved.RackDeliveryGeneration, high, high}, mutations,
					"retry the partial mutation without applying the lower candidate")
				require.Equal(t, saved, store.stored)
				failReconcile = false
				offered.RackDeliveryGeneration = high
			}
			require.NoError(t, s.poll(ctx, &p, apply))
			require.Equal(t, offered.RackDeliveryGeneration, mutations[len(mutations)-1])
			require.Equal(t, offered, store.stored)
		})
	}
}
