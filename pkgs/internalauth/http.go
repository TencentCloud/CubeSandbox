// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package internalauth

import (
	"net/http"
	"slices"
)

// VerifyRequest avoids logging query parameters, including signed download tokens.
func (v *Verifier) VerifyRequest(r *http.Request) Status {
	return v.VerifyCall(r.Header.Get("Authorization"), r.Method, r.URL.Path, r.RemoteAddr)
}

// HTTPMiddleware enforces bearer-token auth on a net/http handler.
// Paths listed in skipPaths bypass authentication (e.g. "/health").
func HTTPMiddleware(v *Verifier, skipPaths ...string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if slices.Contains(skipPaths, r.URL.Path) {
				next.ServeHTTP(w, r)
				return
			}
			status := v.VerifyRequest(r)
			if status != StatusOK {
				code, msg := HTTPStatus(status)
				http.Error(w, msg, code)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
