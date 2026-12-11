// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Package download fetches a file the e2e pins by SHA-256, such as a script
// or a chart archive, and refuses it when the checksum differs.
package download

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"time"
)

// File is a pinned file: where to fetch it and the hex SHA-256 its body must
// have. Name is how errors call it, such as "rdma_topo".
type File struct {
	Name   string
	URL    string
	SHA256 string
}

// Retry bounds a download, so one failed answer doesn't fail the run and one
// stall doesn't hang it until the suite's timeout. Each wait is Backoff times
// the attempt number.
type Retry struct {
	Attempts int
	Backoff  time.Duration
}

var client = &http.Client{Timeout: time.Minute}

// Get returns the body of f once its checksum matches. A transport error or a
// 5xx answer is retried; a 4xx answer or another checksum is final, since
// asking again would get the same bytes.
func (f File) Get(ctx context.Context, r Retry) ([]byte, error) {
	var last error
	for attempt := 1; attempt <= r.Attempts; attempt++ {
		body, final, err := f.get(ctx)
		if err == nil {
			if got := Checksum(body); got != f.SHA256 {
				return nil, fmt.Errorf("%s from %s has sha256 %s, the lock pins %s", f.Name, f.URL, got, f.SHA256)
			}
			return body, nil
		}
		if final {
			return nil, fmt.Errorf("download %s: %w", f.Name, err)
		}
		last = err
		if attempt == r.Attempts {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(attempt) * r.Backoff):
		}
	}
	return nil, fmt.Errorf("download %s after %d attempts: %w", f.Name, r.Attempts, last)
}

func (f File) get(ctx context.Context) (body []byte, final bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.URL, nil)
	if err != nil {
		return nil, true, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, false, err
	}
	// The body is read in full or abandoned; a failed close changes neither.
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		final = resp.StatusCode >= 400 && resp.StatusCode < 500
		return nil, final, fmt.Errorf("%s: %s", f.URL, resp.Status)
	}
	body, err = io.ReadAll(resp.Body)
	return body, false, err
}

// Checksum is the hex SHA-256 of body, as a lock pins it.
func Checksum(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}
