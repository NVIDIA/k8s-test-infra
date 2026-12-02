// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"github.com/NVIDIA/k8s-test-infra/internal/controlplane/apierror"
)

// writeError answers with the API error that err carries: every error the
// HTTP API returns is an apierror.Error. Any other error is an internal error.
// The probes keep the health package's format.
func writeError(w http.ResponseWriter, err error) {
	apiErr, ok := errors.AsType[*apierror.Error](err)
	if !ok {
		apiErr = apierror.Internal(err)
	}

	body, encodeErr := json.Marshal(apiErr)
	if encodeErr != nil {
		zap.L().Error("Failed to encode an API error",
			zap.String("message", apiErr.Message),
			zap.Error(encodeErr),
		)
		http.Error(w, apiErr.Message, apiErr.Code)
		return
	}

	if delay, ok := apiErr.RetryAfter(); ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(delay.Seconds())))
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(apiErr.Code)
	if _, err := w.Write(body); err != nil {
		zap.L().Debug("Failed to write an API error", zap.Error(err))
	}
}

// codeOf returns the HTTP status code that err answers with.
func codeOf(err error) int {
	if apiErr, ok := errors.AsType[*apierror.Error](err); ok {
		return apiErr.Code
	}
	return http.StatusInternalServerError
}

// notFound answers a path the API doesn't serve.
func notFound(w http.ResponseWriter, r *http.Request) {
	writeError(w, apierror.New(apierror.UnknownPath, "the API serves nothing at "+r.URL.Path))
}

// methodNotAllowed answers a method the API doesn't serve on a path it
// serves, and lists the methods it serves there, as a 405 response must.
func methodNotAllowed(router *chi.Mux) http.HandlerFunc {
	methods := []string{
		http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut,
		http.MethodPatch, http.MethodDelete, http.MethodOptions,
	}

	return func(w http.ResponseWriter, r *http.Request) {
		for _, method := range methods {
			if router.Match(chi.NewRouteContext(), method, r.URL.Path) {
				w.Header().Add("Allow", method)
			}
		}
		writeError(w, apierror.New(apierror.MethodNotAllowed,
			fmt.Sprintf("the API doesn't serve %s on %s", r.Method, r.URL.Path)))
	}
}

// recoverPanics answers a handler's panic with an internal error and logs it.
func recoverPanics(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			recovered := recover()
			if recovered == nil {
				return
			}
			// net/http aborts the response on purpose with this panic.
			if recovered == http.ErrAbortHandler {
				panic(recovered)
			}

			zap.L().Error("HTTP handler panicked",
				zap.String("method", r.Method),
				zap.String("path", r.URL.Path),
				zap.Any("panic", recovered),
				zap.Stack("stack"),
			)
			writeError(w, apierror.Internal(errors.New("the request handler failed")))
		}()

		next.ServeHTTP(w, r)
	})
}
