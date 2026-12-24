// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package traceguard

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	spb "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

func TestGuardLifecycle(t *testing.T) {
	guard := mustNewGuard(t, HTTPConfig{}, defaultLimits)
	require.NoError(t, guard.Start(context.Background(), nil))
	require.NoError(t, guard.Shutdown(context.Background()))
}

func TestHTTPGuardRestoresAndReleasesBody(t *testing.T) {
	payload := traceRequestWithSpans(1, 2)
	originalBody := &trackingBody{Reader: bytes.NewReader(payload)}
	request := httptest.NewRequest(http.MethodPost, "/custom/traces", originalBody)
	request.Header.Set("Content-Type", "application/x-protobuf; charset=utf-8")

	var restoredBody *releasingBody
	var restoredBodyOK bool
	var actual []byte
	var readErr error
	var released bool
	handler := wrapHTTPGuard(t, mustNewGuard(t, HTTPConfig{TracesURLPath: "/custom/traces"}, defaultLimits), http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		restoredBody, restoredBodyOK = request.Body.(*releasingBody)
		actual, readErr = io.ReadAll(request.Body)
		if restoredBodyOK {
			released = restoredBody.data == nil
		}
		response.WriteHeader(http.StatusNoContent)
	}))

	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	require.Equal(t, http.StatusNoContent, response.Code)
	require.True(t, originalBody.closed)
	require.True(t, restoredBodyOK)
	require.NoError(t, readErr)
	require.Equal(t, payload, actual)
	require.True(t, released)
	require.NotNil(t, restoredBody)
	require.Nil(t, restoredBody.data)
}

func TestHTTPGuardPassesUnmatchedRequestsThrough(t *testing.T) {
	tests := []struct {
		name        string
		method      string
		path        string
		contentType string
	}{
		{name: "method", method: http.MethodGet, path: "/v1/traces", contentType: protobufContentType},
		{name: "path", method: http.MethodPost, path: "/other", contentType: protobufContentType},
		{name: "content type", method: http.MethodPost, path: "/v1/traces", contentType: "text/plain"},
		{name: "invalid content type", method: http.MethodPost, path: "/v1/traces", contentType: "not a media type;"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			called := false
			handler := wrapHTTPGuard(t, mustNewGuard(t, HTTPConfig{}, defaultLimits), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				called = true
			}))
			request := httptest.NewRequest(test.method, test.path, bytes.NewReader([]byte{0x80}))
			request.Header.Set("Content-Type", test.contentType)
			handler.ServeHTTP(httptest.NewRecorder(), request)
			require.True(t, called)
		})
	}
}

func TestHTTPGuardMirrorsServeMuxPatterns(t *testing.T) {
	tests := []struct {
		name    string
		pattern string
		path    string
	}{
		{name: "subtree", pattern: "/custom/traces/", path: "/custom/traces/bypass"},
		{name: "wildcard", pattern: "/custom/{tenant}", path: "/custom/acme"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			handler := wrapHTTPGuard(t, mustNewGuard(t, HTTPConfig{TracesURLPath: test.pattern}, defaultLimits), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				t.Fatal("downstream handler must not be called")
			}))
			request := httptest.NewRequest(http.MethodPost, test.path, bytes.NewReader([]byte{0x80}))
			request.Header.Set("Content-Type", protobufContentType)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			require.Equal(t, http.StatusBadRequest, response.Code)
		})
	}
}

func TestHTTPGuardSkipsMoreSpecificSignalRoutes(t *testing.T) {
	guard := mustNewGuard(t, HTTPConfig{TracesURLPath: "/", OtherURLPaths: []string{"/v1/metrics", "/v1/logs"}}, defaultLimits)
	tests := []struct {
		path    string
		guarded bool
	}{
		{path: "/v1/traces", guarded: true},
		{path: "/anything", guarded: true},
		{path: "/v1/metrics", guarded: false},
		{path: "/v1/logs", guarded: false},
	}
	for _, test := range tests {
		t.Run(test.path, func(t *testing.T) {
			called := false
			handler := wrapHTTPGuard(t, guard, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				called = true
			}))
			request := httptest.NewRequest(http.MethodPost, test.path, bytes.NewReader([]byte{0x80}))
			request.Header.Set("Content-Type", protobufContentType)
			handler.ServeHTTP(httptest.NewRecorder(), request)
			require.Equal(t, !test.guarded, called)
		})
	}
}

func TestHTTPGuardRejectsMalformedPayload(t *testing.T) {
	tests := []struct {
		name        string
		contentType string
		payload     []byte
	}{
		{name: "protobuf", contentType: protobufContentType, payload: []byte{0x80}},
		{name: "json", contentType: jsonContentType, payload: []byte(`{"resourceSpans":`)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			called := false
			handler := wrapHTTPGuard(t, mustNewGuard(t, HTTPConfig{}, defaultLimits), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				called = true
			}))
			request := httptest.NewRequest(http.MethodPost, "/v1/traces", bytes.NewReader(test.payload))
			request.Header.Set("Content-Type", test.contentType)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)

			require.False(t, called)
			require.Equal(t, http.StatusBadRequest, response.Code)
			require.Equal(t, test.contentType, response.Header().Get("Content-Type"))
			statusMessage := decodeHTTPStatus(t, test.contentType, response.Body.Bytes())
			require.Equal(t, int32(codes.InvalidArgument), statusMessage.Code)
			require.Contains(t, statusMessage.Message, "malformed OTLP")
			restored, ok := request.Body.(*releasingBody)
			require.True(t, ok)
			require.Nil(t, restored.data)
		})
	}
}

func TestHTTPGuardRejectsLimits(t *testing.T) {
	limits := defaultLimits
	limits.maxSpans = 1
	guard := mustNewGuard(t, HTTPConfig{}, limits)
	tests := []struct {
		name        string
		contentType string
		payload     []byte
	}{
		{name: "protobuf", contentType: protobufContentType, payload: traceRequestWithSpans(2, 2)},
		{name: "json", contentType: jsonContentType, payload: []byte(`{"resourceSpans":[{"scopeSpans":[{"spans":[{},{}]}]}]}`)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			handler := wrapHTTPGuard(t, guard, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				t.Fatal("downstream handler must not be called")
			}))
			request := httptest.NewRequest(http.MethodPost, "/v1/traces", bytes.NewReader(test.payload))
			request.Header.Set("Content-Type", test.contentType)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)

			require.Equal(t, http.StatusRequestEntityTooLarge, response.Code)
			statusMessage := decodeHTTPStatus(t, test.contentType, response.Body.Bytes())
			require.Equal(t, int32(codes.ResourceExhausted), statusMessage.Code)
			require.Contains(t, statusMessage.Message, "span budget")
		})
	}
}

func TestHTTPGuardBodyErrors(t *testing.T) {
	tests := []struct {
		name       string
		body       io.ReadCloser
		statusCode int
	}{
		{
			name:       "read",
			body:       &failingBody{readErr: errors.New("read failure")},
			statusCode: http.StatusBadRequest,
		},
		{
			name:       "too large",
			body:       &failingBody{readErr: &http.MaxBytesError{Limit: 1}},
			statusCode: http.StatusRequestEntityTooLarge,
		},
		{
			name:       "close",
			body:       &failingBody{data: []byte{}, closeErr: errors.New("close failure")},
			statusCode: http.StatusBadRequest,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			handler := wrapHTTPGuard(t, mustNewGuard(t, HTTPConfig{}, defaultLimits), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				t.Fatal("downstream handler must not be called")
			}))
			request := httptest.NewRequest(http.MethodPost, "/v1/traces", http.NoBody)
			request.Body = test.body
			request.Header.Set("Content-Type", protobufContentType)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			require.Equal(t, test.statusCode, response.Code)
		})
	}
}

func TestReleasingBodyCloseDropsData(t *testing.T) {
	body := &releasingBody{data: []byte("payload")}
	require.NoError(t, body.Close())
	require.Nil(t, body.data)
	buffer := make([]byte, 1)
	count, err := body.Read(buffer)
	require.Zero(t, count)
	require.ErrorIs(t, err, io.EOF)
}

func TestReadAndRestoreNilBody(t *testing.T) {
	request := &http.Request{}
	data, err := readAndRestoreBody(httptest.NewRecorder(), request, defaultMaxRequestBodySize)
	require.NoError(t, err)
	require.Empty(t, data)
	require.IsType(t, &releasingBody{}, request.Body)
}

func TestReleasingBodyPartialRead(t *testing.T) {
	body := &releasingBody{data: []byte("payload")}
	buffer := make([]byte, 2)
	count, err := body.Read(buffer)
	require.NoError(t, err)
	require.Equal(t, 2, count)
	require.Equal(t, []byte("pa"), buffer)
	require.Equal(t, []byte("yload"), body.data)
}

func mustNewGuard(t *testing.T, cfg HTTPConfig, limits limits) *Guard {
	guard, err := newGuard(cfg, limits)
	require.NoError(t, err)
	return guard
}

func wrapHTTPGuard(t *testing.T, guard *Guard, next http.Handler) http.Handler {
	middleware, err := guard.GetHTTPHandler(context.Background())
	require.NoError(t, err)
	handler, err := middleware(context.Background(), next)
	require.NoError(t, err)
	return handler
}

func decodeHTTPStatus(t *testing.T, contentType string, body []byte) *spb.Status {
	result := &spb.Status{}
	var err error
	if contentType == protobufContentType {
		err = proto.Unmarshal(body, result)
	} else {
		err = protojson.Unmarshal(body, result)
	}
	require.NoError(t, err)
	return result
}

type trackingBody struct {
	*bytes.Reader
	closed bool
}

func (b *trackingBody) Close() error {
	b.closed = true
	return nil
}

type failingBody struct {
	data     []byte
	readErr  error
	closeErr error
	read     bool
}

func (b *failingBody) Read(destination []byte) (int, error) {
	if b.read {
		return 0, io.EOF
	}
	b.read = true
	return copy(destination, b.data), b.readErr
}

func (b *failingBody) Close() error {
	return b.closeErr
}

func TestHTTPGuardBoundsBodyRead(t *testing.T) {
	payload := traceRequestWithSpans(4, 2)
	tests := []struct {
		name       string
		limit      int64
		statusCode int
	}{
		{name: "at limit", limit: int64(len(payload)), statusCode: http.StatusNoContent},
		{name: "over limit", limit: int64(len(payload)) - 1, statusCode: http.StatusRequestEntityTooLarge},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			guard := mustNewGuard(t, HTTPConfig{MaxRequestBodySize: test.limit}, defaultLimits)
			handler := wrapHTTPGuard(t, guard, http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
				body, err := io.ReadAll(request.Body)
				assert.NoError(t, err)
				assert.Equal(t, payload, body)
				response.WriteHeader(http.StatusNoContent)
			}))
			request := httptest.NewRequest(http.MethodPost, "/v1/traces", bytes.NewReader(payload))
			request.Header.Set("Content-Type", protobufContentType)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			require.Equal(t, test.statusCode, response.Code)
			if test.statusCode == http.StatusRequestEntityTooLarge {
				statusMessage := decodeHTTPStatus(t, protobufContentType, response.Body.Bytes())
				require.Equal(t, int32(codes.ResourceExhausted), statusMessage.Code)
				require.Equal(t, "request body too large", statusMessage.Message)
			}
		})
	}
}

func TestHTTPGuardErrorDoesNotEchoPayload(t *testing.T) {
	const marker = "payload-marker-value"
	payloads := []string{
		`{"resourceSpans":"` + marker + `"}`,
		`{"resourceSpans":[{"scopeSpans":[{"spans":[{"name":"` + marker + `"}]}]}],"x":"` + marker + `"} "` + marker + `"`,
		`{"resourceSpans":[` + marker + `]}`,
		`{"resourceSpans":[{"resource":{"entityRefs":[{"idKeys":"` + marker + `"}]}}]}`,
		`{"resourceSpans":[{"scopeSpans":[{"spans":[{"events":{"` + marker + `":1}}]}]}]}`,
	}
	for index, payload := range payloads {
		t.Run(fmt.Sprintf("case_%d", index), func(t *testing.T) {
			handler := wrapHTTPGuard(t, mustNewGuard(t, HTTPConfig{}, defaultLimits), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				t.Fatal("downstream handler must not be called")
			}))
			request := httptest.NewRequest(http.MethodPost, "/v1/traces", strings.NewReader(payload))
			request.Header.Set("Content-Type", jsonContentType)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			require.Equal(t, http.StatusBadRequest, response.Code)
			statusMessage := decodeHTTPStatus(t, jsonContentType, response.Body.Bytes())
			require.Contains(t, statusMessage.Message, "malformed OTLP JSON payload")
			require.NotContains(t, statusMessage.Message, marker)
		})
	}
}

func TestReleasingBodyConcurrentReadAndClose(t *testing.T) {
	for range 100 {
		body := &releasingBody{data: bytes.Repeat([]byte("x"), 4096)}
		var wg sync.WaitGroup
		wg.Go(func() {
			buffer := make([]byte, 16)
			for {
				if _, err := body.Read(buffer); err != nil {
					return
				}
			}
		})
		wg.Go(func() {
			_ = body.Close()
		})
		wg.Wait()
		count, err := body.Read(make([]byte, 1))
		require.Zero(t, count)
		require.ErrorIs(t, err, io.EOF)
	}
}

func TestNewRejectsInvalidRoutes(t *testing.T) {
	tests := []struct {
		name string
		cfg  HTTPConfig
	}{
		{name: "empty other path", cfg: HTTPConfig{OtherURLPaths: []string{""}}},
		{name: "invalid wildcard", cfg: HTTPConfig{TracesURLPath: "/v1/{traces"}},
		{name: "conflicting wildcards", cfg: HTTPConfig{TracesURLPath: "/{a}/x", OtherURLPaths: []string{"/y/{b}"}}},
		{name: "duplicate traces and other path", cfg: HTTPConfig{TracesURLPath: "/v1/traces", OtherURLPaths: []string{"/v1/metrics", "/v1/traces"}}},
		{name: "duplicate default traces path", cfg: HTTPConfig{OtherURLPaths: []string{"/v1/traces"}}},
		{name: "duplicate other paths", cfg: HTTPConfig{OtherURLPaths: []string{"/v1/metrics", "/v1/metrics"}}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := New(test.cfg)
			require.ErrorContains(t, err, "invalid OTLP HTTP route")
		})
	}
}
