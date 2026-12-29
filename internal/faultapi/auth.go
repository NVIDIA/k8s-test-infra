// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package faultapi

import (
	"crypto/subtle"
	"errors"
	"net/http"
	"strings"
)

// errUnauthorized answers a TCP request without the bearer token.
var errUnauthorized = errors.New("missing or wrong bearer token")

// requireToken serves next only a request whose Authorization header is
// "Bearer <token>", comparing the tokens in constant time. Any other request
// is answered 401 with WWW-Authenticate: Bearer. An empty token admits no
// request.
func requireToken(token string, next http.Handler) http.Handler {
	want := []byte(token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, ok := bearerToken(r)
		if !ok || len(want) == 0 || subtle.ConstantTimeCompare([]byte(got), want) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeError(w, http.StatusUnauthorized, errUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// bearerToken returns the token of the request's Authorization header. The
// scheme name is case-insensitive (RFC 7235).
func bearerToken(r *http.Request) (string, bool) {
	scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	return token, true
}
