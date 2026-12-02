// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package source

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/delivery"
)

const (
	deliveryRequestTimeout = 5 * time.Second
	maxDeliveryBodyBytes   = 1 << 20 // applied to the body after net/http's automatic gzip decoding
	maxDeliveryRetryAfter  = 2 * time.Minute
)

// DeliveryClient fetches snapshots without retaining or advancing an applied cursor.
type DeliveryClient struct {
	base  url.URL
	http  *http.Client
	token func(context.Context) (string, error)
}

// NewDeliveryClient accepts a root HTTPS URL (an optional trailing slash is
// allowed) and a client with a standard, verifying *http.Transport. Configure
// private roots on that transport before use. The client and transport are
// copied and the redirect and cookie policies are disabled. The optional token callback is called on each Fetch
// and must honor its context.
func NewDeliveryClient(baseURL string, client *http.Client, token func(context.Context) (string, error)) (*DeliveryClient, error) {
	base, err := parseDeliveryBase(baseURL)
	if err != nil {
		return nil, err
	}
	if client == nil {
		return nil, errors.New("delivery requires an HTTP client")
	}
	transport := client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	standard, ok := transport.(*http.Transport)
	if !ok || standard == nil {
		return nil, errors.New("delivery requires a standard HTTP transport")
	}
	private := standard.Clone()
	if err := checkDeliveryTransport(private, base.Hostname()); err != nil {
		return nil, err
	}

	copyClient := *client
	copyClient.Transport = private
	copyClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	copyClient.Jar = nil
	return &DeliveryClient{base: *base, http: &copyClient, token: token}, nil
}

func parseDeliveryBase(raw string) (*url.URL, error) {
	base, err := url.Parse(raw)
	if err != nil || base.Scheme != "https" || base.Hostname() == "" {
		return nil, errors.New("delivery base URL must be an absolute HTTPS URL")
	}
	if base.User != nil || base.RawQuery != "" || base.ForceQuery || strings.Contains(raw, "#") {
		return nil, errors.New("delivery base URL must not contain credentials, query, or fragment")
	}
	if path := base.EscapedPath(); path != "" && path != "/" {
		return nil, errors.New("delivery base URL must not contain a path prefix")
	}
	return base, nil
}

func checkDeliveryTransport(transport http.RoundTripper, hostname string) error {
	t, ok := transport.(*http.Transport)
	if !ok || t == nil || t.DialTLS != nil || t.DialTLSContext != nil { //nolint:staticcheck // Legacy DialTLS also bypasses transport verification.
		return errors.New("delivery requires a standard HTTP transport without custom TLS dialing")
	}
	if tls := t.TLSClientConfig; tls != nil && (tls.InsecureSkipVerify || (tls.ServerName != "" && tls.ServerName != hostname)) {
		return errors.New("delivery transport must verify TLS for the endpoint hostname")
	}
	return nil
}

// DeliveryHTTPError reports a non-200 response. Code is set only for a valid
// status/code pair; RetryAfter is a capped, advisory delay on 503. Neither a
// failure nor any server diagnostic text is a snapshot.
type DeliveryHTTPError struct {
	StatusCode int
	Code       delivery.ErrorCode
	RetryAfter time.Duration
}

func (e *DeliveryHTTPError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("delivery HTTP status %d (%s)", e.StatusCode, e.Code)
	}
	return fmt.Sprintf("delivery HTTP status %d", e.StatusCode)
}

// Fetch makes one request using an already verified Node identity. It checks
// the snapshot against the request, including the cursor lower bound. The
// caller must still check successor invariants against its stored snapshot(s).
func (c *DeliveryClient) Fetch(ctx context.Context, request delivery.Request) (delivery.Response, error) {
	if err := request.Validate(); err != nil {
		return delivery.Response{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, deliveryRequestTimeout)
	defer cancel()

	resp, err := c.get(ctx, request)
	if err != nil {
		return delivery.Response{}, err
	}
	defer func() { _ = resp.Body.Close() }() // Closing this read-only body can't change the result.

	if resp.StatusCode != http.StatusOK {
		return delivery.Response{}, deliveryStatusError(resp)
	}
	if !deliveryJSON(resp) {
		return delivery.Response{}, errors.New("delivery response must have application/json content type")
	}
	body, err := readDeliveryBody(resp)
	if err != nil {
		return delivery.Response{}, err
	}
	snapshot, err := delivery.DecodeResponse(body, request)
	if err != nil {
		// Decoder errors may echo values from the body.
		return delivery.Response{}, errors.New("invalid delivery snapshot")
	}
	return snapshot, nil
}

func (c *DeliveryClient) get(ctx context.Context, request delivery.Request) (*http.Response, error) {
	endpoint := c.base
	endpoint.Path = strings.Replace(delivery.RoutePattern, "{nodeName}", request.Node.NodeName, 1)
	query := url.Values{"nodeUID": {request.Node.NodeUID}}
	if cursor := request.LastApplied; cursor != nil {
		query.Set("lastAppliedAssignmentRevision", strconv.FormatInt(cursor.AssignmentRevision, 10))
		query.Set("lastAppliedRackDeliveryGeneration", strconv.FormatInt(cursor.RackDeliveryGeneration, 10))
	}
	endpoint.RawQuery = query.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return nil, errors.New("could not build delivery request")
	}
	req.Header.Set("Accept", "application/json")
	if c.token != nil {
		token, err := c.token(ctx)
		if err != nil {
			return nil, redactDeliveryError(err, "could not load delivery token")
		}
		if token == "" {
			return nil, errors.New("delivery token is empty")
		}
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, redactDeliveryError(err, "delivery HTTPS request failed")
	}
	return resp, nil
}

func deliveryJSON(resp *http.Response) bool {
	mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	return err == nil && mediaType == "application/json"
}

func readDeliveryBody(resp *http.Response) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxDeliveryBodyBytes+1))
	if err != nil {
		return nil, redactDeliveryError(err, "could not read delivery response")
	}
	if len(body) > maxDeliveryBodyBytes {
		return nil, errors.New("delivery response is too large")
	}
	return body, nil
}

func redactDeliveryError(err error, message string) error {
	// net/http errors can contain URLs; token supplier errors may contain secrets.
	switch {
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded
	default:
		return errors.New(message)
	}
}

func deliveryStatusError(resp *http.Response) *DeliveryHTTPError {
	failure := &DeliveryHTTPError{StatusCode: resp.StatusCode}
	var expected delivery.ErrorCode
	switch resp.StatusCode {
	case http.StatusBadRequest:
		expected = delivery.InvalidRequest
	case http.StatusConflict:
		expected = delivery.NodeUIDMismatch
	case http.StatusServiceUnavailable:
		expected = delivery.ConfigurationNotReady
		failure.RetryAfter = deliveryRetryAfter(resp.Header.Get("Retry-After"))
	default:
		return failure
	}
	if deliveryJSON(resp) {
		// An unreadable or malformed error envelope does not erase the status.
		var envelope delivery.ErrorResponse
		if body, err := readDeliveryBody(resp); err == nil && json.Unmarshal(body, &envelope) == nil && envelope.Code == expected {
			failure.Code = expected
		}
	}
	return failure
}

func deliveryRetryAfter(header string) time.Duration {
	header = strings.TrimSpace(header)
	if header != "" && strings.IndexFunc(header, func(r rune) bool { return r < '0' || r > '9' }) == -1 {
		// This branch accepts digits only, so ParseUint can fail only on overflow.
		seconds, err := strconv.ParseUint(header, 10, 64)
		if err != nil || seconds >= uint64(maxDeliveryRetryAfter/time.Second) {
			return maxDeliveryRetryAfter
		}
		return time.Duration(seconds) * time.Second
	}
	if retryAt, err := http.ParseTime(header); err == nil {
		return min(maxDeliveryRetryAfter, max(0, time.Until(retryAt)))
	}
	return 0
}
