// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Package apierror defines the body of every error the control plane's HTTP
// API returns, so the server and its clients share one type.
package apierror

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

// Reason identifies what failed, so that code can tell errors apart. Each
// reason has one HTTP status code.
type Reason string

const (
	// UnreadableRequest means the body isn't this API's JSON, or it didn't arrive.
	UnreadableRequest Reason = "UnreadableRequest"
	// RequestTooLarge means the body is larger than the API reads.
	RequestTooLarge Reason = "RequestTooLarge"
	// InvalidRequest means the body is this API's JSON, but its values are invalid.
	InvalidRequest Reason = "InvalidRequest"
	// TooManyRacks means the request names more racks than one request may.
	TooManyRacks Reason = "TooManyRacks"
	// TooManyBatches means the replica already serves its limit of batches.
	TooManyBatches Reason = "TooManyBatches"
	// NotReady means the replica can't serve yet.
	NotReady Reason = "NotReady"
	// InternalError means the server failed, and a retry doesn't fix it.
	InternalError Reason = "InternalError"
	// UnknownPath means the API serves nothing at the path.
	UnknownPath Reason = "UnknownPath"
	// MethodNotAllowed means the API doesn't serve the method at the path.
	MethodNotAllowed Reason = "MethodNotAllowed"
)

var codes = map[Reason]int{
	UnreadableRequest: http.StatusBadRequest,
	RequestTooLarge:   http.StatusRequestEntityTooLarge,
	InvalidRequest:    http.StatusUnprocessableEntity,
	TooManyRacks:      http.StatusUnprocessableEntity,
	TooManyBatches:    http.StatusTooManyRequests,
	NotReady:          http.StatusServiceUnavailable,
	InternalError:     http.StatusInternalServerError,
	UnknownPath:       http.StatusNotFound,
	MethodNotAllowed:  http.StatusMethodNotAllowed,
}

// Code returns the HTTP status code that answers with the reason. A reason
// this package doesn't define is an internal error.
func (r Reason) Code() int {
	if code, ok := codes[r]; ok {
		return code
	}
	return http.StatusInternalServerError
}

// Error is an error the control plane's HTTP API answers with, and the JSON
// body of that answer.
type Error struct {
	// Code is the answer's HTTP status code.
	Code int `json:"code"`
	// Reason identifies what failed.
	Reason Reason `json:"reason"`
	// Message says what failed, for a person to read.
	Message string `json:"message"`
	// Details holds data specific to the reason, when it has any, in the type
	// the reason defines: TooManyBatches carries RetryDetails.
	Details any `json:"details,omitempty"`
}

// RetryDetails tells a client when to retry.
type RetryDetails struct {
	// RetryAfterSeconds is how long a client waits before it retries.
	RetryAfterSeconds int `json:"retryAfterSeconds"`
}

// detailsOf decodes the details of each reason that has them, so a client
// reads them in the type the server wrote. The details of any other reason
// stay raw JSON.
var detailsOf = map[Reason]func(json.RawMessage) (any, error){
	TooManyBatches: decodeAs[RetryDetails],
}

func decodeAs[T any](raw json.RawMessage) (any, error) {
	var details T
	if err := json.Unmarshal(raw, &details); err != nil {
		return nil, err
	}
	return details, nil
}

func (e *Error) Error() string {
	return e.Message
}

// UnmarshalJSON decodes an error and its details in the type its reason
// defines.
func (e *Error) UnmarshalJSON(data []byte) error {
	var wire struct {
		Code    int             `json:"code"`
		Reason  Reason          `json:"reason"`
		Message string          `json:"message"`
		Details json.RawMessage `json:"details,omitempty"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return fmt.Errorf("decode an API error: %w", err)
	}
	*e = Error{Code: wire.Code, Reason: wire.Reason, Message: wire.Message}
	if len(wire.Details) == 0 {
		return nil
	}

	decode, defined := detailsOf[wire.Reason]
	if !defined {
		e.Details = wire.Details
		return nil
	}
	details, err := decode(wire.Details)
	if err != nil {
		return fmt.Errorf("decode the details of a %s error: %w", wire.Reason, err)
	}
	e.Details = details

	return nil
}

// RetryAfter returns how long the error asks a client to wait before it
// retries, if it asks.
func (e *Error) RetryAfter() (time.Duration, bool) {
	retry, ok := e.Details.(RetryDetails)
	if !ok || retry.RetryAfterSeconds <= 0 {
		return 0, false
	}
	return time.Duration(retry.RetryAfterSeconds) * time.Second, true
}

// New returns an error that answers with the reason and its HTTP status code.
func New(reason Reason, message string) *Error {
	return &Error{Code: reason.Code(), Reason: reason, Message: message}
}

// Internal reports a failure of the server, which a retry doesn't fix.
func Internal(err error) *Error {
	return New(InternalError, fmt.Sprintf("internal error: %v", err))
}

// WithRetryAfter asks a client to retry after the delay.
func (e *Error) WithRetryAfter(delay time.Duration) *Error {
	e.Details = RetryDetails{RetryAfterSeconds: int(delay.Seconds())}
	return e
}
