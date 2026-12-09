// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package headerforwarding_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jaegertracing/jaeger/internal/headerforwarding"
	"github.com/jaegertracing/jaeger/internal/testutils"
)

func TestHTTPServerMiddleware(t *testing.T) {
	headers := []headerforwarding.ForwardedHeader{
		{HTTPName: "x-user", Role: headerforwarding.RoleUsername},
		{HTTPName: "x-email", Role: headerforwarding.RoleEmail},
	}

	tests := []struct {
		name     string
		reqHdrs  map[string]string
		wantVals map[string]string // httpName -> value
	}{
		{
			name:     "no headers",
			reqHdrs:  nil,
			wantVals: nil,
		},
		{
			name:     "one matching header",
			reqHdrs:  map[string]string{"x-user": "alice"},
			wantVals: map[string]string{"x-user": "alice"},
		},
		{
			name:     "both headers",
			reqHdrs:  map[string]string{"x-user": "alice", "x-email": "alice@example.com"},
			wantVals: map[string]string{"x-user": "alice", "x-email": "alice@example.com"},
		},
		{
			name:     "unknown header ignored",
			reqHdrs:  map[string]string{"x-other": "value"},
			wantVals: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotVals map[string]string
			inner := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				captured := headerforwarding.CapturedFromContext(r.Context())
				if captured != nil {
					gotVals = make(map[string]string)
					for _, c := range captured {
						gotVals[c.Header.HTTPName] = c.Value
					}
				}
			})
			h := headerforwarding.HTTPServerMiddleware(headers, inner)

			req := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
			for k, v := range tt.reqHdrs {
				req.Header.Set(k, v)
			}
			h.ServeHTTP(httptest.NewRecorder(), req)
			assert.Equal(t, tt.wantVals, gotVals)
		})
	}
}

func TestHTTPServerMiddleware_RejectsDuplicateHeader(t *testing.T) {
	headers := []headerforwarding.ForwardedHeader{
		{HTTPName: "x-user", Role: headerforwarding.RoleUsername},
	}
	called := false
	inner := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true })
	h := headerforwarding.HTTPServerMiddleware(headers, inner)

	req := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
	req.Header.Add("x-user", "alice") // sent by the client
	req.Header.Add("x-user", "bob")   // appended by an authenticating proxy
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "duplicate x-user header")
	assert.False(t, called, "handler must not run for a request with a duplicated header")
}

func TestHTTPServerMiddleware_IgnoresEmptyHeader(t *testing.T) {
	headers := []headerforwarding.ForwardedHeader{{HTTPName: "x-user"}}
	var captured []headerforwarding.CapturedHeader
	inner := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		captured = headerforwarding.CapturedFromContext(r.Context())
	})
	h := headerforwarding.HTTPServerMiddleware(headers, inner)

	req := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
	req.Header.Set("x-user", "")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Empty(t, captured)
}

func TestHTTPServerMiddleware_GateDisabledUsesFirstValue(t *testing.T) {
	testutils.SetFeatureGate(t, headerforwarding.RejectDuplicatesGate, false)
	headers := []headerforwarding.ForwardedHeader{{HTTPName: "x-user"}}
	var captured []headerforwarding.CapturedHeader
	inner := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		captured = headerforwarding.CapturedFromContext(r.Context())
	})
	h := headerforwarding.HTTPServerMiddleware(headers, inner)

	req := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
	req.Header.Add("x-user", "alice")
	req.Header.Add("x-user", "bob")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	require.Len(t, captured, 1)
	assert.Equal(t, "alice", captured[0].Value)
}
