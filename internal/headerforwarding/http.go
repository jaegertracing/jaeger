// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package headerforwarding

import (
	"fmt"
	"net/http"
)

// HTTPServerMiddleware returns an http.Handler that extracts the configured headers from
// inbound HTTP requests and stores them in the request context for downstream propagation.
//
// A request that carries a configured header more than once is rejected with 400.
// The captured value is forwarded as the caller's identity, and when an
// authenticating proxy appends its header to one the client already sent, picking
// either value would let the client or the proxy win by position alone.
func HTTPServerMiddleware(headers []ForwardedHeader, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		captured := make([]CapturedHeader, 0, len(headers))
		for i := range headers {
			vals := r.Header.Values(headers[i].HTTPName)
			if len(vals) > 1 {
				http.Error(w, fmt.Sprintf("duplicate %s header", headers[i].HTTPName), http.StatusBadRequest)
				return
			}
			if len(vals) == 1 && vals[0] != "" {
				captured = append(captured, CapturedHeader{Header: &headers[i], Value: vals[0]})
			}
		}
		if len(captured) > 0 {
			r = r.WithContext(ContextWithCaptured(r.Context(), captured))
		}
		next.ServeHTTP(w, r)
	})
}
