// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package rackstate_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/rackstate"
)

func TestBatchGetRequestReadsMEP0008sExample(t *testing.T) {
	t.Parallel()

	var request rackstate.BatchGetRequest
	require.NoError(t, json.Unmarshal([]byte(`{
		"racks": [
			{"name": "dev-ci-0-3f9c2a17b04e", "uid": "rack-0-uid", "minPublishedGeneration": 13},
			{"name": "dev-ci-7-9b1e04c2a6d1", "uid": "rack-7-uid"}
		]
	}`), &request))

	require.Equal(t, []rackstate.RackRequest{
		{Name: "dev-ci-0-3f9c2a17b04e", UID: "rack-0-uid", MinPublishedGeneration: 13},
		{Name: "dev-ci-7-9b1e04c2a6d1", UID: "rack-7-uid"},
	}, request.Racks)
}

func TestBatchEntryEncodesAStateOrTheRackAndItsStatus(t *testing.T) {
	t.Parallel()
	state, err := rackstate.Compile(published(t, "a100-pcie", 1))
	require.NoError(t, err)
	document, err := json.Marshal(state)
	require.NoError(t, err)

	served, err := json.Marshal(rackstate.BatchEntry{State: &state})
	require.NoError(t, err)
	require.JSONEq(t, string(document), string(served), "a served rack is its state's own document")

	notReady, err := json.Marshal(rackstate.BatchEntry{
		Rack: rackstate.RackKey{Name: "dev-ci-7-9b1e04c2a6d1", UID: "rack-7-uid"}, Status: rackstate.StatusNotReady,
	})
	require.NoError(t, err)
	require.JSONEq(t, `{"rack": {"name": "dev-ci-7-9b1e04c2a6d1", "uid": "rack-7-uid"}, "status": "NotReady"}`,
		string(notReady), "MEP0008's form: the rack the request named, and the status")

	_, err = json.Marshal(rackstate.BatchEntry{})
	require.Error(t, err, "an entry with neither a state nor a status")
}

func TestBatchGetResponseDecodesWhatItEncodes(t *testing.T) {
	t.Parallel()
	state, err := rackstate.Compile(published(t, "gb300-nvl72", 2))
	require.NoError(t, err)
	response := rackstate.BatchGetResponse{APIVersion: rackstate.APIVersion, Racks: []rackstate.BatchEntry{
		{State: &state},
		{Rack: rackstate.RackKey{Name: "late", UID: "late-uid"}, Status: rackstate.StatusNotReady},
		{Rack: rackstate.RackKey{Name: "gone", UID: "gone-uid"}, Status: rackstate.StatusNotFound},
	}}

	encoded, err := json.Marshal(response)
	require.NoError(t, err)
	var decoded rackstate.BatchGetResponse
	require.NoError(t, json.Unmarshal(encoded, &decoded))

	require.Equal(t, response, decoded)
}
