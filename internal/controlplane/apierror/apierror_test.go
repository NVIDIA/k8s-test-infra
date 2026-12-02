// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package apierror_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/internal/controlplane/apierror"
)

func TestErrorEncodesItsCodeMessageAndOnlyTheDetailsItHas(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		err  *apierror.Error
		want string
	}{
		{
			name: "no details",
			err:  apierror.New(apierror.UnreadableRequest, "decode the request: unexpected EOF"),
			want: `{"code": 400, "reason": "UnreadableRequest", "message": "decode the request: unexpected EOF"}`,
		},
		{
			name: "a retry delay",
			err:  apierror.New(apierror.TooManyBatches, "busy").WithRetryAfter(time.Second),
			want: `{"code": 429, "reason": "TooManyBatches", "message": "busy", "details": {"retryAfterSeconds": 1}}`,
		},
		{
			name: "an internal error",
			err:  apierror.Internal(errors.New("compile rack \"rack-b\"")),
			want: `{"code": 500, "reason": "InternalError", "message": "internal error: compile rack \"rack-b\""}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			encoded, err := json.Marshal(tt.err)

			require.NoError(t, err)
			require.JSONEq(t, tt.want, string(encoded))
			var decoded apierror.Error
			require.NoError(t, json.Unmarshal(encoded, &decoded))
			require.Equal(t, *tt.err, decoded, "a client decodes what the server encodes")
		})
	}
}

func TestErrorDecodesTheDetailsOfItsReasonInTheirType(t *testing.T) {
	t.Parallel()

	var retry apierror.Error
	require.NoError(t, json.Unmarshal(
		[]byte(`{"code": 429, "reason": "TooManyBatches", "message": "busy", "details": {"retryAfterSeconds": 2}}`), &retry))
	require.Equal(t, apierror.RetryDetails{RetryAfterSeconds: 2}, retry.Details)
	delay, asked := retry.RetryAfter()
	require.True(t, asked)
	require.Equal(t, 2*time.Second, delay)

	var now apierror.Error
	require.NoError(t, json.Unmarshal(
		[]byte(`{"code": 429, "reason": "TooManyBatches", "message": "busy", "details": {"retryAfterSeconds": 0}}`), &now))
	_, asked = now.RetryAfter()
	require.False(t, asked, "a zero delay asks for no wait, so no Retry-After header goes out")

	var newer apierror.Error
	require.NoError(t, json.Unmarshal(
		[]byte(`{"code": 500, "reason": "SomethingNewer", "message": "x", "details": {"spare": 1}}`), &newer))
	require.JSONEq(t, `{"spare": 1}`, string(newer.Details.(json.RawMessage)),
		"a client keeps the details of a reason it doesn't know as raw JSON")
	_, asked = newer.RetryAfter()
	require.False(t, asked)

	var broken apierror.Error
	require.Error(t, json.Unmarshal(
		[]byte(`{"code": 429, "reason": "TooManyBatches", "message": "busy", "details": {"retryAfterSeconds": "soon"}}`), &broken))
}

func TestEachReasonHasOneHTTPStatusCode(t *testing.T) {
	t.Parallel()
	codes := map[apierror.Reason]int{
		apierror.UnreadableRequest: http.StatusBadRequest,
		apierror.RequestTooLarge:   http.StatusRequestEntityTooLarge,
		apierror.InvalidRequest:    http.StatusUnprocessableEntity,
		apierror.TooManyRacks:      http.StatusUnprocessableEntity,
		apierror.TooManyBatches:    http.StatusTooManyRequests,
		apierror.NotReady:          http.StatusServiceUnavailable,
		apierror.InternalError:     http.StatusInternalServerError,
		apierror.UnknownPath:       http.StatusNotFound,
		apierror.MethodNotAllowed:  http.StatusMethodNotAllowed,
		"SomethingElse":            http.StatusInternalServerError,
	}
	for reason, code := range codes {
		require.Equal(t, code, reason.Code(), reason)
		require.Equal(t, code, apierror.New(reason, "message").Code, reason)
	}
}
