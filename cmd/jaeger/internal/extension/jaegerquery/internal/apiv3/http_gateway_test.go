// Copyright (c) 2023 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package apiv3

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/gogo/protobuf/jsonpb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
	nooptrace "go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	expression "github.com/jaegertracing/jaeger-idl/query/expression/v1"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
	"github.com/jaegertracing/jaeger/components/extension/jaegerquery/queryinterceptor"
	"github.com/jaegertracing/jaeger/internal/proto/api_v3"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/spanstore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/testutils"
)

func setupHTTPGatewayNoServer(
	t *testing.T,
	basePath string,
) *testGateway {
	gw := &testGateway{
		qs: newQueryServiceMock(t),
	}

	hgw := &HTTPGateway{
		DependencyQuery: DefaultDependencyQueryConfig(),
		QueryService:    gw.qs,
		Logger:          zap.NewNop(),
		Tracer:          nooptrace.NewTracerProvider(),
		BasePath:        basePath,
	}

	gw.router = http.NewServeMux()
	hgw.RegisterRoutes(gw.router)
	return gw
}

func setupHTTPGateway(
	t *testing.T,
	basePath string,
) *testGateway {
	gw := setupHTTPGatewayNoServer(t, basePath)

	httpServer := httptest.NewServer(gw.router)
	t.Cleanup(func() { httpServer.Close() })

	gw.url = httpServer.URL
	if basePath != "/" {
		gw.url += basePath
	}
	return gw
}

func TestHTTPGateway(t *testing.T) {
	runGatewayTests(t, "/", func(_ *http.Request) {})
}

func TestHTTPGatewayBasePath(t *testing.T) {
	gw := setupHTTPGatewayNoServer(t, "/jaeger")
	gw.qs.On("GetServices", matchContext).Return([]string{"foo"}, nil).Once()

	r := httptest.NewRequest(http.MethodGet, "/jaeger/api/v3/services", http.NoBody)
	w := httptest.NewRecorder()
	gw.router.ServeHTTP(w, r)

	assert.Equal(t, http.StatusOK, w.Code)
}

func TestHTTPGatewayTryHandleError(t *testing.T) {
	gw := new(HTTPGateway)
	assert.False(t, gw.tryHandleError(nil, nil, 0), "returns false if no error")

	w := httptest.NewRecorder()
	assert.True(t, gw.tryHandleError(w, spanstore.ErrTraceNotFound, 0), "returns true if error")
	assert.Equal(t, http.StatusNotFound, w.Code, "sets status code to 404")

	// A well-formed query this deployment's storage cannot serve is a missing capability, not
	// a server fault and not a malformed request, so it is 501 rather than 500 or 400
	// (RFC 0013 §3.3).
	w = httptest.NewRecorder()
	assert.True(t, gw.tryHandleError(w, querysvc.ErrServiceNameRequired, http.StatusInternalServerError))
	assert.Equal(t, http.StatusNotImplemented, w.Code, "sets status code to 501")
	assert.Contains(t, w.Body.String(), "requires a service name", "explains the limitation")

	// A malformed query is the caller's mistake wherever it is sent, so it is 400.
	w = httptest.NewRecorder()
	assert.True(t, gw.tryHandleError(w, fmt.Errorf("%w: search depth", tracestore.ErrInvalidQuery), http.StatusInternalServerError))
	assert.Equal(t, http.StatusBadRequest, w.Code, "sets status code to 400")

	w = httptest.NewRecorder()
	assert.True(t, gw.tryHandleError(w, fmt.Errorf("denied: %w", queryinterceptor.ErrAccessDenied), http.StatusInternalServerError))
	assert.Equal(t, http.StatusForbidden, w.Code, "ErrAccessDenied maps to 403")

	logger, log := testutils.NewLogger()
	gw.Logger = logger
	w = httptest.NewRecorder()
	const e = "some err"
	assert.True(t, gw.tryHandleError(w, errors.New(e), http.StatusInternalServerError))
	assert.Contains(t, log.String(), e, "logs error if status code is 500")
	assert.Contains(t, string(w.Body.String()), e, "writes error message to body")
}

func TestHTTPGatewayStatusOfBackendFailure(t *testing.T) {
	expiredCtx, cancelExpired := context.WithTimeout(context.Background(), 0)
	defer cancelExpired()
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	tests := []struct {
		name           string
		ctx            context.Context
		expectedStatus int
		expectedLog    string
	}{
		{
			name:           "request with time left",
			ctx:            context.Background(),
			expectedStatus: http.StatusInternalServerError,
			expectedLog:    "HTTP handler, Internal Server Error",
		},
		{
			name:           "request past its deadline",
			ctx:            expiredCtx,
			expectedStatus: http.StatusGatewayTimeout,
			expectedLog:    "HTTP handler, Gateway Timeout",
		},
		{
			name:           "request canceled by the client",
			ctx:            canceledCtx,
			expectedStatus: http.StatusInternalServerError,
			expectedLog:    "HTTP handler, Internal Server Error",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			logger, log := testutils.NewLogger()
			qs := newQueryServiceMock(t)
			qs.On("GetServices", matchContext).Return(nil, context.DeadlineExceeded).Once()
			router := http.NewServeMux()
			(&HTTPGateway{QueryService: qs, Logger: logger}).RegisterRoutes(router)

			w := httptest.NewRecorder()
			router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v3/services", http.NoBody).WithContext(test.ctx))
			assert.Equal(t, test.expectedStatus, w.Code)
			assert.Contains(t, log.String(), test.expectedLog)
		})
	}
}

func TestHTTPGatewayGetTrace(t *testing.T) {
	testCases := []struct {
		name              string
		params            map[string]string
		expectedQuery     tracestore.GetTraceParams
		expectedRawTraces bool
	}{
		{
			name:   "no params",
			params: map[string]string{},
			expectedQuery: tracestore.GetTraceParams{
				TraceID: traceID,
			},
		},
		{
			name: "camelCase time window",
			params: map[string]string{
				"startTime": "2000-01-02T12:30:08.999999998Z",
				"endTime":   "2000-04-05T21:55:16.999999992+08:00",
			},
			expectedQuery: tracestore.GetTraceParams{
				TraceID: traceID,
				Start:   time.Date(2000, time.January, 2, 12, 30, 8, 999999998, time.UTC),
				End:     time.Date(2000, time.April, 5, 13, 55, 16, 999999992, time.UTC),
			},
		},
		{
			name: "deprecated snake_case time window",
			params: map[string]string{
				"start_time": "2000-01-02T12:30:08.999999998Z",
				"end_time":   "2000-04-05T21:55:16.999999992+08:00",
			},
			expectedQuery: tracestore.GetTraceParams{
				TraceID: traceID,
				Start:   time.Date(2000, time.January, 2, 12, 30, 8, 999999998, time.UTC),
				End:     time.Date(2000, time.April, 5, 13, 55, 16, 999999992, time.UTC),
			},
		},
		{
			name:   "raw traces",
			params: map[string]string{"rawTraces": "true"},
			expectedQuery: tracestore.GetTraceParams{
				TraceID: traceID,
			},
			expectedRawTraces: true,
		},
	}

	testUri := "/api/v3/traces/1"

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			gw := setupHTTPGatewayNoServer(t, "")
			expectedParams := querysvc.GetTraceParams{
				TraceIDs:  []tracestore.GetTraceParams{tc.expectedQuery},
				RawTraces: tc.expectedRawTraces,
			}
			gw.qs.
				On("GetTraces", matchContext, expectedParams).
				Return(asSeq2([]ptrace.Traces{makeTestTrace()})).Once()

			q := url.Values{}
			for k, v := range tc.params {
				q.Set(k, v)
			}
			testUrl := testUri
			if len(tc.params) > 0 {
				testUrl += "?" + q.Encode()
			}

			r, err := http.NewRequest(http.MethodGet, testUrl, http.NoBody)
			require.NoError(t, err)
			w := httptest.NewRecorder()
			gw.router.ServeHTTP(w, r)
			assert.Equal(t, http.StatusOK, w.Code)
			gw.qs.AssertCalled(t, "GetTraces", matchContext, expectedParams)
		})
	}
}

func TestHTTPGatewayGetTracePrettyPrint(t *testing.T) {
	testCases := []struct {
		name         string
		query        string
		expectPrefix string
	}{
		{name: "not set", query: "", expectPrefix: `{"result":`},
		{name: "true", query: "?prettyPrint=true", expectPrefix: "{\n    \"result\": {\n        "},
		{name: "false", query: "?prettyPrint=false", expectPrefix: `{"result":`},
	}

	var compactBodies []string
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			gw := setupHTTPGatewayNoServer(t, "")
			gw.qs.
				On("GetTraces", matchContext, querysvc.GetTraceParams{TraceIDs: []tracestore.GetTraceParams{{TraceID: traceID}}}).
				Return(asSeq2([]ptrace.Traces{makeTestTrace()})).Once()

			r := httptest.NewRequest(http.MethodGet, "/api/v3/traces/1"+tc.query, http.NoBody)
			w := httptest.NewRecorder()
			gw.router.ServeHTTP(w, r)

			require.Equal(t, http.StatusOK, w.Code)
			assert.Equal(t, "application/json", w.Header().Get("Content-Type"))
			assert.True(t, bytes.HasPrefix(w.Body.Bytes(), []byte(tc.expectPrefix)), "body: %s", w.Body.String())

			var compact bytes.Buffer
			require.NoError(t, json.Compact(&compact, w.Body.Bytes()))
			compactBodies = append(compactBodies, compact.String())
		})
	}
	// Indentation changes only whitespace, never the payload.
	require.Len(t, compactBodies, len(testCases))
	for _, body := range compactBodies[1:] {
		assert.Equal(t, compactBodies[0], body)
	}
}

func TestHTTPGatewayGetTraceBase64(t *testing.T) {
	tests := []struct {
		name    string
		urlPath string
		traceID pcommon.TraceID
	}{
		{
			name:    "standard base64 with padding",
			urlPath: "/api/v3/traces/AAAAAAAAAAAAAAAAAAAAAQ==",
			traceID: traceID, // [16]byte{0,...,0,1}
		},
		{
			// base64 contains "/" which must be percent-encoded in URL path
			name:    "base64 with slash (url-encoded)",
			urlPath: "/api/v3/traces/AAAAAAAAAP%2F%2F%2F%2F%2F%2F%2F%2F%2F%2F%2Fw==",
			traceID: pcommon.TraceID([16]byte{0, 0, 0, 0, 0, 0, 0, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}),
		},
		{
			// base64 contains "+" which must be percent-encoded in URL path
			name:    "base64 with plus (url-encoded)",
			urlPath: "/api/v3/traces/EjRWeJq83vD%2B3LqYdlQyEA==",
			traceID: pcommon.TraceID([16]byte{0x12, 0x34, 0x56, 0x78, 0x9A, 0xBC, 0xDE, 0xF0, 0xFE, 0xDC, 0xBA, 0x98, 0x76, 0x54, 0x32, 0x10}),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gw := setupHTTPGatewayNoServer(t, "")
			expectedParams := querysvc.GetTraceParams{TraceIDs: []tracestore.GetTraceParams{{TraceID: tc.traceID}}}
			gw.qs.
				On("GetTraces", matchContext, expectedParams).
				Return(asSeq2([]ptrace.Traces{makeTestTrace()})).Once()

			r, err := http.NewRequest(http.MethodGet, tc.urlPath, http.NoBody)
			require.NoError(t, err)
			w := httptest.NewRecorder()
			gw.router.ServeHTTP(w, r)
			assert.Equal(t, http.StatusOK, w.Code)
			gw.qs.AssertCalled(t, "GetTraces", matchContext, expectedParams)
		})
	}
}

func TestHTTPGatewayGetTraceEmptyResponse(t *testing.T) {
	gw := setupHTTPGatewayNoServer(t, "")
	gw.qs.On("GetTraces", matchContext, querysvc.GetTraceParams{TraceIDs: []tracestore.GetTraceParams{{TraceID: traceID}}}).
		Return(asSeq2([]ptrace.Traces{})).Once()

	r, err := http.NewRequest(http.MethodGet, "/api/v3/traces/1", http.NoBody)
	require.NoError(t, err)
	w := httptest.NewRecorder()
	gw.router.ServeHTTP(w, r)
	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.Contains(t, w.Body.String(), "No traces found")
}

func TestHTTPGatewayFindTracesEmptyResponse(t *testing.T) {
	q, qp := mockHTTPFindQueries()
	r, err := http.NewRequest(http.MethodGet, "/api/v3/traces?"+q.Encode(), http.NoBody)
	require.NoError(t, err)
	w := httptest.NewRecorder()

	gw := setupHTTPGatewayNoServer(t, "")
	mockFindTraces(t, gw.qs, qp, nil)

	gw.router.ServeHTTP(w, r)
	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.Contains(t, w.Body.String(), "No traces found")
}

func TestHTTPGatewayFindTracesRefusedByDefault(t *testing.T) {
	q, _ := mockHTTPFindQueries()
	r, err := http.NewRequest(http.MethodGet, "/api/v3/traces?"+q.Encode(), http.NoBody)
	require.NoError(t, err)
	w := httptest.NewRecorder()

	gw := setupHTTPGatewayNoServer(t, "")
	gw.router.ServeHTTP(w, r)
	assert.Equal(t, http.StatusNotImplemented, w.Code)
	var response api_v3.GRPCGatewayError
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
	assert.Equal(t, int32(http.StatusNotImplemented), response.Error.HttpCode)
	assert.Equal(t, querysvc.ErrFindTracesDisabled.Error(), response.Error.Message)
	assert.Empty(t, gw.qs.Calls)
}

// TestHTTPGatewayFindTracesDeprecatedParams verifies that deprecated snake_case query params
// are accepted as fallbacks for the canonical camelCase params.
func TestHTTPGatewayFindTracesDeprecatedParams(t *testing.T) {
	_, qp := mockHTTPFindQueries()
	// Build query using deprecated snake_case param names.
	time1 := qp.StartTimeMin
	time2 := qp.StartTimeMax
	q := url.Values{}
	q.Set("query.service_name", "foo")
	q.Set("query.operation_name", "bar")
	q.Set("query.start_time_min", time1.Format(time.RFC3339Nano))
	q.Set("query.start_time_max", time2.Format(time.RFC3339Nano))
	q.Set("query.duration_min", "1s")
	q.Set("query.duration_max", "2s")
	q.Set("query.search_depth", "10")

	r, err := http.NewRequest(http.MethodGet, "/api/v3/traces?"+q.Encode(), http.NoBody)
	require.NoError(t, err)
	w := httptest.NewRecorder()

	gw := setupHTTPGatewayNoServer(t, "")
	mockFindTraces(t, gw.qs, qp, nil)

	gw.router.ServeHTTP(w, r)
	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.Contains(t, w.Body.String(), "No traces found")
}

// TestHTTPGatewayFindTracesDeprecatedNumTraces verifies that the deprecated
// query.num_traces alias is accepted as a fallback for query.searchDepth.
func TestHTTPGatewayFindTracesDeprecatedNumTraces(t *testing.T) {
	q, qp := mockHTTPFindQueries()
	// Replace canonical searchDepth with the deprecated num_traces alias.
	q.Del("query.searchDepth")
	q.Set("query.num_traces", "10")
	r, err := http.NewRequest(http.MethodGet, "/api/v3/traces?"+q.Encode(), http.NoBody)
	require.NoError(t, err)
	w := httptest.NewRecorder()

	gw := setupHTTPGatewayNoServer(t, "")
	mockFindTraces(t, gw.qs, qp, nil)

	gw.router.ServeHTTP(w, r)
	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.Contains(t, w.Body.String(), "No traces found")
}

func TestHTTPGatewayGetTraceMalformedInputErrors(t *testing.T) {
	testCases := []struct {
		name          string
		requestUrl    string
		expectedError string
	}{
		{
			name:          "bad trace ID",
			requestUrl:    "/api/v3/traces/xyz",
			expectedError: "malformed parameter trace_id",
		},
		{
			name:          "invalid startTime (canonical)",
			requestUrl:    "/api/v3/traces/1?startTime=abc",
			expectedError: "malformed parameter startTime",
		},
		{
			name:          "invalid start_time (deprecated)",
			requestUrl:    "/api/v3/traces/1?start_time=abc",
			expectedError: "malformed parameter start_time",
		},
		{
			name:          "invalid endTime (canonical)",
			requestUrl:    "/api/v3/traces/1?endTime=xyz",
			expectedError: "malformed parameter endTime",
		},
		{
			name:          "invalid end_time (deprecated)",
			requestUrl:    "/api/v3/traces/1?end_time=xyz",
			expectedError: "malformed parameter end_time",
		},
		{
			name:          "invalid rawTraces (canonical)",
			requestUrl:    "/api/v3/traces/1?rawTraces=foobar",
			expectedError: "malformed parameter rawTraces",
		},
		{
			name:          "invalid raw_traces (deprecated)",
			requestUrl:    "/api/v3/traces/1?raw_traces=foobar",
			expectedError: "malformed parameter raw_traces",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			gw := setupHTTPGatewayNoServer(t, "")

			r, err := http.NewRequest(http.MethodGet, tc.requestUrl, http.NoBody)
			require.NoError(t, err)
			w := httptest.NewRecorder()
			gw.router.ServeHTTP(w, r)
			assert.Contains(t, w.Body.String(), tc.expectedError)
		})
	}
}

func TestDependencyQueryConfigValidate(t *testing.T) {
	cfg := DefaultDependencyQueryConfig()
	require.NoError(t, cfg.Validate())

	cfg.MaxLookback = -time.Second
	require.ErrorContains(t, cfg.Validate(), "max_lookback")

	cfg.MaxLookback = time.Second
	cfg.MaxResults = 0
	require.ErrorContains(t, cfg.Validate(), "max_results")
}

func TestHTTPGatewayGetDependenciesOverLimit(t *testing.T) {
	qs := newQueryServiceMock(t)
	cfg := DefaultDependencyQueryConfig()
	cfg.MaxResults = 1
	gw := HTTPGateway{QueryService: qs, DependencyQuery: cfg}
	qs.On("GetDependencies", matchContext, mock.Anything, 24*time.Hour).
		Return([]model.DependencyLink{{Parent: "a", Child: "b"}, {Parent: "b", Child: "a"}}, nil).Once()

	r := httptest.NewRequest(http.MethodGet,
		"/api/v3/dependencies?startTime=2026-10-26T00:00:00Z&endTime=2026-10-27T00:00:00Z", http.NoBody)
	w := httptest.NewRecorder()
	gw.getDependencies(w, r)
	require.Equal(t, http.StatusBadRequest, w.Code)
	assert.Contains(t, w.Body.String(), "max_results of 1")
}

func TestHTTPGatewayGetDependencies(t *testing.T) {
	startTime := time.Date(2026, 10, 26, 0, 0, 0, 0, time.UTC)
	endTime := startTime.Add(24 * time.Hour)
	testCases := []struct {
		name         string
		deps         []model.DependencyLink
		expectedJSON string
		expected     *api_v3.DependenciesResponse
	}{
		{
			name: "with data",
			deps: []model.DependencyLink{
				{Parent: "frontend", Child: "backend", CallCount: 100, Source: "traces"},
			},
			expectedJSON: `{"dependencies":[{"parent":"frontend","child":"backend","callCount":"100"}]}`,
			expected: &api_v3.DependenciesResponse{
				Dependencies: []*api_v3.Dependency{{Parent: "frontend", Child: "backend", CallCount: 100}},
			},
		},
		{
			name: "merge snapshots in first-seen order and preserve direction",
			deps: []model.DependencyLink{
				{Parent: "frontend", Child: "backend", CallCount: 10},
				{Parent: "backend", Child: "frontend", CallCount: 2},
				{Parent: "frontend", Child: "backend", CallCount: 5},
			},
			expectedJSON: `{"dependencies":[
				{"parent":"frontend","child":"backend","callCount":"15"},
				{"parent":"backend","child":"frontend","callCount":"2"}
			]}`,
			expected: &api_v3.DependenciesResponse{
				Dependencies: []*api_v3.Dependency{
					{Parent: "frontend", Child: "backend", CallCount: 15},
					{Parent: "backend", Child: "frontend", CallCount: 2},
				},
			},
		},
		{
			name:         "empty",
			deps:         []model.DependencyLink{},
			expectedJSON: `{"dependencies":[]}`,
			expected:     &api_v3.DependenciesResponse{Dependencies: []*api_v3.Dependency{}},
		},
		{
			name:         "nil from storage",
			deps:         nil,
			expectedJSON: `{"dependencies":[]}`,
			expected:     &api_v3.DependenciesResponse{Dependencies: []*api_v3.Dependency{}},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			gw := setupHTTPGatewayNoServer(t, "")
			gw.qs.On("GetDependencies", matchContext, endTime, endTime.Sub(startTime)).
				Return(tc.deps, nil).Once()

			r, err := http.NewRequest(http.MethodGet,
				"/api/v3/dependencies?startTime=2026-10-26T00:00:00Z&endTime=2026-10-27T00:00:00Z", http.NoBody)
			require.NoError(t, err)
			w := httptest.NewRecorder()
			gw.router.ServeHTTP(w, r)
			require.Equal(t, http.StatusOK, w.Code)
			assert.JSONEq(t, tc.expectedJSON, w.Body.String())

			var response api_v3.DependenciesResponse
			require.NoError(t, jsonpb.Unmarshal(w.Body, &response))
			assert.Equal(t, tc.expected, &response)
		})
	}
}

func TestHTTPGatewayGetDependenciesErrors(t *testing.T) {
	const (
		validStart = "2026-10-26T00:00:00Z"
		validEnd   = "2026-10-27T00:00:00Z"
	)
	testCases := []struct {
		name           string
		requestUrl     string
		queryErr       error
		expectedStatus int
		expectedError  string
	}{
		{
			name:           "no parameters",
			requestUrl:     "/api/v3/dependencies",
			expectedStatus: http.StatusBadRequest,
			expectedError:  "parameter startTime is required",
		},
		{
			name:           "missing endTime",
			requestUrl:     "/api/v3/dependencies?startTime=" + validStart,
			expectedStatus: http.StatusBadRequest,
			expectedError:  "parameter endTime is required",
		},
		{
			name:           "empty startTime",
			requestUrl:     "/api/v3/dependencies?startTime=&endTime=" + validEnd,
			expectedStatus: http.StatusBadRequest,
			expectedError:  "parameter startTime is required",
		},
		{
			name:           "deprecated snake_case names are not accepted",
			requestUrl:     "/api/v3/dependencies?start_time=" + validStart + "&end_time=" + validEnd,
			expectedStatus: http.StatusBadRequest,
			expectedError:  "parameter startTime is required",
		},
		{
			name:           "malformed startTime",
			requestUrl:     "/api/v3/dependencies?startTime=abc&endTime=" + validEnd,
			expectedStatus: http.StatusBadRequest,
			expectedError:  "malformed parameter startTime",
		},
		{
			name:           "malformed endTime",
			requestUrl:     "/api/v3/dependencies?startTime=" + validStart + "&endTime=xyz",
			expectedStatus: http.StatusBadRequest,
			expectedError:  "malformed parameter endTime",
		},
		{
			name:           "endTime equal to startTime",
			requestUrl:     "/api/v3/dependencies?startTime=" + validStart + "&endTime=" + validStart,
			expectedStatus: http.StatusBadRequest,
			expectedError:  "parameter endTime must be after startTime",
		},
		{
			name:           "endTime before startTime",
			requestUrl:     "/api/v3/dependencies?startTime=" + validEnd + "&endTime=" + validStart,
			expectedStatus: http.StatusBadRequest,
			expectedError:  "parameter endTime must be after startTime",
		},
		{
			name:           "range exceeds time.Duration",
			requestUrl:     "/api/v3/dependencies?startTime=1600-01-01T00:00:00Z&endTime=" + validEnd,
			expectedStatus: http.StatusBadRequest,
			expectedError:  "max_lookback",
		},
		{
			name:           "storage error",
			requestUrl:     "/api/v3/dependencies?startTime=" + validStart + "&endTime=" + validEnd,
			queryErr:       assert.AnError,
			expectedStatus: http.StatusInternalServerError,
			expectedError:  assert.AnError.Error(),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			gw := setupHTTPGatewayNoServer(t, "")
			if tc.queryErr != nil {
				gw.qs.On("GetDependencies", matchContext, mock.Anything, 24*time.Hour).
					Return(nil, tc.queryErr).Once()
			}

			r, err := http.NewRequest(http.MethodGet, tc.requestUrl, http.NoBody)
			require.NoError(t, err)
			w := httptest.NewRecorder()
			gw.router.ServeHTTP(w, r)
			assert.Equal(t, tc.expectedStatus, w.Code)
			assert.Contains(t, w.Body.String(), tc.expectedError)
		})
	}
}

func TestHTTPGatewayGetTraceInternalErrors(t *testing.T) {
	gw := setupHTTPGatewayNoServer(t, "")
	gw.qs.On("GetTraces", matchContext, querysvc.GetTraceParams{TraceIDs: []tracestore.GetTraceParams{{TraceID: traceID}}}).
		Return(asFailedSeq2[[]ptrace.Traces](assert.AnError)).Once()

	r, err := http.NewRequest(http.MethodGet, "/api/v3/traces/1", http.NoBody)
	require.NoError(t, err)
	w := httptest.NewRecorder()
	gw.router.ServeHTTP(w, r)
	assert.Contains(t, w.Body.String(), assert.AnError.Error())
}

func mockHTTPFindQueries() (url.Values, querysvc.TraceQueryParams) {
	// Truncate monotonic clock and force UTC to avoid comparison failures in mocks.
	tMin := time.Now().Add(-time.Hour).UTC().Truncate(time.Nanosecond)
	tMax := time.Now().UTC().Truncate(time.Nanosecond)
	q := url.Values{}
	q.Set("query.serviceName", "foo")
	q.Set("query.operationName", "bar")
	q.Set("query.startTimeMin", tMin.Format(time.RFC3339Nano))
	q.Set("query.startTimeMax", tMax.Format(time.RFC3339Nano))
	q.Set("query.durationMin", "1s")
	q.Set("query.durationMax", "2s")
	q.Set("query.searchDepth", "10")

	return q, querysvc.TraceQueryParams{
		ServiceName:   "foo",
		OperationName: "bar",
		Attributes:    pcommon.NewMap(),
		StartTimeMin:  tMin,
		StartTimeMax:  tMax,
		DurationMin:   1 * time.Second,
		DurationMax:   2 * time.Second,
		SearchDepth:   10,
	}
}

func TestHTTPGatewayFindTracesErrors(t *testing.T) {
	serveFindTraces(t)
	t.Run("missing time range returns 400", func(t *testing.T) {
		// The refusal comes from the query service, not the parser; the gateway has to report it
		// as a bad request rather than a server fault.
		r, err := http.NewRequest(http.MethodGet, "/api/v3/traces", http.NoBody)
		require.NoError(t, err)
		w := httptest.NewRecorder()

		gw := setupHTTPGatewayNoServer(t, "")
		gw.qs.
			On("FindTraceIDs", matchContext, querysvc.TraceQueryParams{Attributes: pcommon.NewMap()}).
			Return(asFailedSeq2[querysvc.PageChunk[[]tracestore.FoundTraceID]](errMissingTraceTimeRange)).Once()
		gw.router.ServeHTTP(w, r)
		assert.Equal(t, http.StatusBadRequest, w.Code)
		assert.Contains(t, w.Body.String(), "min and max start time are required")
	})
	t.Run("query service error", func(t *testing.T) {
		q, qp := mockHTTPFindQueries()
		r, err := http.NewRequest(http.MethodGet, "/api/v3/traces?"+q.Encode(), http.NoBody)
		require.NoError(t, err)
		w := httptest.NewRecorder()

		gw := setupHTTPGatewayNoServer(t, "")
		gw.qs.
			On("FindTraceIDs", matchContext, qp).
			Return(asFailedSeq2[querysvc.PageChunk[[]tracestore.FoundTraceID]](assert.AnError)).Once()

		gw.router.ServeHTTP(w, r)
		assert.Contains(t, w.Body.String(), assert.AnError.Error())
	})
}

func TestHTTPGatewayFindTracesAttributes(t *testing.T) {
	tMin := time.Now().Add(-time.Hour).UTC().Truncate(time.Nanosecond)
	tMax := time.Now().UTC().Truncate(time.Nanosecond)

	q := url.Values{}
	q.Set(paramServiceName, "svc")
	q.Set(paramTimeMin, tMin.Format(time.RFC3339Nano))
	q.Set(paramTimeMax, tMax.Format(time.RFC3339Nano))
	q.Set(paramAttributes, `{"http.status_code":"200","error":"true"}`)

	gw := setupHTTPGatewayNoServer(t, "")
	mockFindTraces(t, gw.qs,
		mock.MatchedBy(func(qp querysvc.TraceQueryParams) bool {
			v1, ok1 := qp.Attributes.Get("http.status_code")
			v2, ok2 := qp.Attributes.Get("error")
			return qp.ServiceName == "svc" &&
				qp.StartTimeMin.Equal(tMin) &&
				qp.StartTimeMax.Equal(tMax) &&
				qp.SearchDepth == 0 &&
				qp.Attributes.Len() == 2 &&
				ok1 && v1.AsString() == "200" &&
				ok2 && v2.AsString() == "true"
		}),
		[]pcommon.TraceID{traceID},
		makeTestTrace(),
	)

	r, err := http.NewRequest(http.MethodGet, "/api/v3/traces?"+q.Encode(), http.NoBody)
	require.NoError(t, err)
	w := httptest.NewRecorder()
	gw.router.ServeHTTP(w, r)
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestHTTPGatewayGetServicesErrors(t *testing.T) {
	gw := setupHTTPGatewayNoServer(t, "")

	gw.qs.
		On("GetServices", matchContext).
		Return(nil, assert.AnError).Once()

	r, err := http.NewRequest(http.MethodGet, "/api/v3/services", http.NoBody)
	require.NoError(t, err)
	w := httptest.NewRecorder()
	gw.router.ServeHTTP(w, r)
	assert.Contains(t, w.Body.String(), assert.AnError.Error())
}

// TestHTTPGatewayGetCapabilities pins the JSON shape of a full declaration, which is what a
// client or the UI reads.
func TestHTTPGatewayGetCapabilities(t *testing.T) {
	gw := setupHTTPGatewayNoServer(t, "")
	gw.qs.On("SearchCapabilities", matchContext).Return(tracestore.SearchCapabilities{
		WithoutServiceName:  true,
		SameSpanConjunction: true,
		Filter: &tracestore.FilterCapabilities{
			Levels:    []expression.Level{expression.LevelSpan, expression.LevelResource, expression.LevelEvent},
			Operators: []expression.Operator{expression.OpAnd, expression.OpOr, expression.OpNot, expression.OpEq},
		},
		Paginated:   true,
		SpanSearch:  true,
		SpanSorting: true,
	}, nil).Once()

	r, err := http.NewRequest(http.MethodGet, "/api/v3/capabilities", http.NoBody)
	require.NoError(t, err)
	w := httptest.NewRecorder()
	gw.router.ServeHTTP(w, r)
	require.Equal(t, http.StatusOK, w.Code)
	gw.verifySnapshot(t, w.Body.Bytes())
}

func TestHTTPGatewayGetCapabilitiesErrors(t *testing.T) {
	tests := []struct {
		name   string
		err    error
		status int
	}{
		{
			name:   "a query service that cannot report is 501",
			err:    fmt.Errorf("cannot ask: %w", errors.ErrUnsupported),
			status: http.StatusNotImplemented,
		},
		{
			name:   "any other failure is 500",
			err:    assert.AnError,
			status: http.StatusInternalServerError,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gw := setupHTTPGatewayNoServer(t, "")
			gw.qs.On("SearchCapabilities", matchContext).Return(tracestore.SearchCapabilities{}, tt.err).Once()

			r, err := http.NewRequest(http.MethodGet, "/api/v3/capabilities", http.NoBody)
			require.NoError(t, err)
			w := httptest.NewRecorder()
			gw.router.ServeHTTP(w, r)
			assert.Equal(t, tt.status, w.Code)
			assert.Contains(t, w.Body.String(), tt.err.Error())
		})
	}
}

func TestHTTPGatewayGetOperationsDefaultSpanKind(t *testing.T) {
	gw := setupHTTPGatewayNoServer(t, "")

	qp := tracestore.OperationQueryParams{ServiceName: "foo"}
	gw.qs.
		On("GetOperations", matchContext, qp).
		Return([]tracestore.Operation{
			{Name: "get_users", SpanKind: "server"},
			{Name: "unspecified_op", SpanKind: ""},
		}, nil).Once()

	r, err := http.NewRequest(http.MethodGet, "/api/v3/operations?service=foo", http.NoBody)
	require.NoError(t, err)
	w := httptest.NewRecorder()
	gw.router.ServeHTTP(w, r)
	require.Equal(t, http.StatusOK, w.Code)

	var response api_v3.GetOperationsResponse
	require.NoError(t, jsonpb.Unmarshal(w.Body, &response))
	require.Len(t, response.Operations, 2)
	assert.Equal(t, "server", response.Operations[0].SpanKind)
	assert.Equal(t, "internal", response.Operations[1].SpanKind, "empty SpanKind should default to 'internal'")
}

func TestHTTPGatewayGetOperationsErrors(t *testing.T) {
	gw := setupHTTPGatewayNoServer(t, "")

	qp := tracestore.OperationQueryParams{ServiceName: "foo", SpanKind: "server"}
	gw.qs.
		On("GetOperations", matchContext, qp).
		Return(nil, assert.AnError).Twice()

	// canonical camelCase
	r, err := http.NewRequest(http.MethodGet, "/api/v3/operations?service=foo&spanKind=server", http.NoBody)
	require.NoError(t, err)
	w := httptest.NewRecorder()
	gw.router.ServeHTTP(w, r)
	assert.Contains(t, w.Body.String(), assert.AnError.Error())

	// deprecated snake_case
	r, err = http.NewRequest(http.MethodGet, "/api/v3/operations?service=foo&span_kind=server", http.NoBody)
	require.NoError(t, err)
	w = httptest.NewRecorder()
	gw.router.ServeHTTP(w, r)
	assert.Contains(t, w.Body.String(), assert.AnError.Error())
}

func TestHTTPGatewayGetServicesEmptyResponse(t *testing.T) {
	gw := setupHTTPGatewayNoServer(t, "")
	gw.qs.
		On("GetServices", matchContext).
		Return(nil, nil).Once()

	r, err := http.NewRequest(http.MethodGet, "/api/v3/services", http.NoBody)
	require.NoError(t, err)
	w := httptest.NewRecorder()
	gw.router.ServeHTTP(w, r)
	assert.Equal(t, http.StatusOK, w.Code)
	assert.JSONEq(t, `{"services":[]}`, w.Body.String())
}

// TestJSONPBFixed64AsDecimalString confirms that gogoproto/jsonpb encodes fixed64
// fields as decimal strings (consistent with proto3 JSON spec and OTLP convention).
// This validates the assumption behind using marshalResponse for FindTraceSummaries.
func TestJSONPBFixed64AsDecimalString(t *testing.T) {
	summary := &api_v3.TraceSummary{
		MinStartTimeUnixNano: 1_000_000_000_000, // 1000s in ns
		MaxEndTimeUnixNano:   1_001_000_000_000, // 1001s in ns
	}
	var buf bytes.Buffer
	require.NoError(t, new(jsonpb.Marshaler).Marshal(&buf, summary))
	var m map[string]any
	require.NoError(t, json.Unmarshal(buf.Bytes(), &m))
	// fixed64 must be a decimal string, not a JSON number, to avoid float64 precision
	// loss for nanosecond values above 2^53 in JavaScript.
	assert.Equal(t, "1000000000000", m["minStartTimeUnixNano"])
	assert.Equal(t, "1001000000000", m["maxEndTimeUnixNano"])
}

func TestHTTPGatewayFindTraceSummaries(t *testing.T) {
	q, qp := mockHTTPFindQueries()
	gw := setupHTTPGatewayNoServer(t, "")

	gw.qs.
		On("FindTraceSummaries", matchContext, qp).
		Return(asSeq2(
			querysvc.PageChunk[[]tracestore.TraceSummary]{
				Results: []tracestore.TraceSummary{{
					RootServiceName:   "frontend",
					RootOperationName: "HTTP GET /",
					SpanCount:         1,
				}},
			},
			querysvc.PageChunk[[]tracestore.TraceSummary]{
				Results: []tracestore.TraceSummary{{
					RootServiceName:   "backend",
					RootOperationName: "SELECT",
					SpanCount:         2,
				}},
				NextPageToken: "next-page",
			},
		)).Once()

	r, err := http.NewRequest(http.MethodGet, "/api/v3/trace-summaries?"+q.Encode(), http.NoBody)
	require.NoError(t, err)
	w := httptest.NewRecorder()
	gw.router.ServeHTTP(w, r)

	require.Equal(t, http.StatusOK, w.Code)
	var resp api_v3.FindTraceSummariesResponse
	require.NoError(t, jsonpb.Unmarshal(w.Body, &resp))
	require.Len(t, resp.Summaries, 2)
	assert.Equal(t, "frontend", resp.Summaries[0].RootServiceName)
	assert.Equal(t, "HTTP GET /", resp.Summaries[0].RootOperationName)
	assert.Equal(t, int32(1), resp.Summaries[0].SpanCount)
	assert.Equal(t, "backend", resp.Summaries[1].RootServiceName)
	assert.Equal(t, "SELECT", resp.Summaries[1].RootOperationName)
	assert.Equal(t, int32(2), resp.Summaries[1].SpanCount)
	assert.Equal(t, "next-page", resp.GetNextPageToken())
}

func TestHTTPGatewayFindTraceSummariesError(t *testing.T) {
	q, qp := mockHTTPFindQueries()
	gw := setupHTTPGatewayNoServer(t, "")

	gw.qs.
		On("FindTraceSummaries", matchContext, qp).
		Return(asFailedSeq2[querysvc.PageChunk[[]tracestore.TraceSummary]](assert.AnError)).Once()

	r, err := http.NewRequest(http.MethodGet, "/api/v3/trace-summaries?"+q.Encode(), http.NoBody)
	require.NoError(t, err)
	w := httptest.NewRecorder()
	gw.router.ServeHTTP(w, r)
	assert.Equal(t, http.StatusInternalServerError, w.Code)
	assert.Contains(t, w.Body.String(), assert.AnError.Error())
}

func TestHTTPGatewayFindTraceSummariesInvalidQuery(t *testing.T) {
	gw := setupHTTPGatewayNoServer(t, "")
	gw.qs.
		On("FindTraceSummaries", matchContext, querysvc.TraceQueryParams{Attributes: pcommon.NewMap()}).
		Return(asFailedSeq2[querysvc.PageChunk[[]tracestore.TraceSummary]](errMissingTraceTimeRange)).Once()
	r := httptest.NewRequest(http.MethodGet, "/api/v3/trace-summaries", http.NoBody)
	w := httptest.NewRecorder()

	gw.router.ServeHTTP(w, r)

	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Contains(t, w.Body.String(), "min and max start time are required")
}

// mockHTTPFindSpansQuery builds the query params for a well-formed span search, and the equivalent
// querysvc.SpanQueryParams that the gateway passes to the query service: the caller sent no pagination, so the page
// size is left unset.
func mockHTTPFindSpansQuery() (url.Values, querysvc.SpanQueryParams) {
	tMin := time.Now().Add(-time.Hour).UTC().Truncate(time.Nanosecond)
	tMax := time.Now().UTC().Truncate(time.Nanosecond)
	q := url.Values{}
	q.Set("query.startTimeMin", tMin.Format(time.RFC3339Nano))
	q.Set("query.startTimeMax", tMax.Format(time.RFC3339Nano))

	return q, querysvc.SpanQueryParams{
		StartTimeMin: tMin,
		StartTimeMax: tMax,
	}
}

func TestHTTPGatewayFindSpans(t *testing.T) {
	q, qp := mockHTTPFindSpansQuery()
	gw := setupHTTPGatewayNoServer(t, "")
	gw.qs.
		On("FindSpans", matchContext, qp).
		Return(asSeq2(
			tracestore.PageChunk[ptrace.Traces]{Results: makeTestTrace()},
			tracestore.PageChunk[ptrace.Traces]{Results: ptrace.NewTraces(), NextPageToken: "next-page"},
		)).Once()

	r, err := http.NewRequest(http.MethodGet, "/api/v3/spans?"+q.Encode(), http.NoBody)
	require.NoError(t, err)
	w := httptest.NewRecorder()
	gw.router.ServeHTTP(w, r)

	require.Equal(t, http.StatusOK, w.Code)
	// RFC 0018 §6.1: FindSpans has no proto message typed to carry it as GRPCGatewayWrapper.Result
	// does for the trace endpoints, so the buffered response is wrapped at the JSON level.
	var wrapper struct {
		Result json.RawMessage `json:"result"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &wrapper))
	var resp api_v3.FindSpansResponse
	require.NoError(t, jsonpb.Unmarshal(bytes.NewReader(wrapper.Result), &resp))
	assert.Equal(t, 1, resp.GetSpans().ToTraces().SpanCount())
	assert.Equal(t, "next-page", resp.GetNextPageToken())
}

func TestHTTPGatewayFindSpansError(t *testing.T) {
	q, qp := mockHTTPFindSpansQuery()
	gw := setupHTTPGatewayNoServer(t, "")
	gw.qs.
		On("FindSpans", matchContext, qp).
		Return(asFailedSeq2[tracestore.PageChunk[ptrace.Traces]](assert.AnError)).Once()

	r, err := http.NewRequest(http.MethodGet, "/api/v3/spans?"+q.Encode(), http.NoBody)
	require.NoError(t, err)
	w := httptest.NewRecorder()
	gw.router.ServeHTTP(w, r)
	assert.Equal(t, http.StatusInternalServerError, w.Code)
	assert.Contains(t, w.Body.String(), assert.AnError.Error())
}

func TestHTTPGatewayFindSpansUnsupported(t *testing.T) {
	q, qp := mockHTTPFindSpansQuery()
	gw := setupHTTPGatewayNoServer(t, "")
	gw.qs.
		On("FindSpans", matchContext, qp).
		Return(asFailedSeq2[tracestore.PageChunk[ptrace.Traces]](querysvc.ErrSpanSearchUnsupported)).Once()

	r, err := http.NewRequest(http.MethodGet, "/api/v3/spans?"+q.Encode(), http.NoBody)
	require.NoError(t, err)
	w := httptest.NewRecorder()
	gw.router.ServeHTTP(w, r)
	assert.Equal(t, http.StatusNotImplemented, w.Code)
	assert.Contains(t, w.Body.String(), "does not declare span search support")
}

// TestHTTPGatewayFindSpansInvalidQuery pins that the refusal of the query service for a span search without a time
// range reaches the HTTP caller as a 400 that carries the reason.
func TestHTTPGatewayFindSpansInvalidQuery(t *testing.T) {
	gw := setupHTTPGatewayNoServer(t, "")
	gw.qs.
		On("FindSpans", matchContext, querysvc.SpanQueryParams{}).
		Return(asFailedSeq2[tracestore.PageChunk[ptrace.Traces]](errMissingSpanTimeRange)).Once()
	r := httptest.NewRequest(http.MethodGet, "/api/v3/spans", http.NoBody)
	w := httptest.NewRecorder()

	gw.router.ServeHTTP(w, r)

	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Contains(t, w.Body.String(), "start_time_min and start_time_max are required")
}

// TestHTTPGatewayFindSpansMalformedQuery pins the parser's own 400, as distinct from a
// querysvc-level refusal (TestHTTPGatewayFindSpansInvalidQuery): a query string the parser
// itself cannot read never reaches the query service at all.
func TestHTTPGatewayFindSpansMalformedQuery(t *testing.T) {
	q, _ := mockHTTPFindSpansQuery()
	q.Set("query.filter", `{"op":"eq",`)
	gw := setupHTTPGatewayNoServer(t, "")

	r := httptest.NewRequest(http.MethodGet, "/api/v3/spans?"+q.Encode(), http.NoBody)
	w := httptest.NewRecorder()

	gw.router.ServeHTTP(w, r)

	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Contains(t, w.Body.String(), "malformed parameter query.filter")
}

// TestHTTPGatewayFindSpansPaginationRefusal pins that a pagination refusal decided in the query
// service (here, the feature gate) reaches the HTTP caller as a 501, since another deployment
// serves the same query, and not as a 500.
func TestHTTPGatewayFindSpansPaginationRefusal(t *testing.T) {
	q, qp := mockHTTPFindSpansQuery()
	q.Set("query.pagination.pageToken", "opaque-cursor")
	qp.Pagination.PageToken = "opaque-cursor"
	gw := setupHTTPGatewayNoServer(t, "")
	gw.qs.
		On("FindSpans", matchContext, qp).
		Return(asFailedSeq2[tracestore.PageChunk[ptrace.Traces]](querysvc.ErrPaginationDisabled)).Once()

	r, err := http.NewRequest(http.MethodGet, "/api/v3/spans?"+q.Encode(), http.NoBody)
	require.NoError(t, err)
	w := httptest.NewRecorder()
	gw.router.ServeHTTP(w, r)
	assert.Equal(t, http.StatusNotImplemented, w.Code)
	assert.Contains(t, w.Body.String(), querysvc.ErrPaginationDisabled.Error())
}

func TestTraceIDFromString(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantHi  uint64
		wantLo  uint64
		wantErr bool
	}{
		{
			name:   "hex 64-bit",
			input:  "1",
			wantLo: 1,
		},
		{
			name:   "hex 128-bit",
			input:  "00000000000000010000000000000002",
			wantHi: 1,
			wantLo: 2,
		},
		{
			name:   "base64 with padding (128-bit)",
			input:  "AAAAAAAAAAEAAAAAAAAAAQ==",
			wantHi: 1,
			wantLo: 1,
		},
		{
			name:   "base64 without padding (128-bit)",
			input:  "AAAAAAAAAAEAAAAAAAAAAQ",
			wantHi: 1,
			wantLo: 1,
		},
		{
			name:   "base64 64-bit",
			input:  "AAAAAAAAAAAAAAAAAAAAAQ==",
			wantHi: 0,
			wantLo: 1,
		},
		{
			name:   "base64 with slash",
			input:  "AAAAAAAAAP///////////w==",
			wantHi: 0xFF,
			wantLo: 0xFFFFFFFFFFFFFFFF,
		},
		{
			name:   "base64 with plus",
			input:  "EjRWeJq83vD+3LqYdlQyEA==",
			wantHi: 0x123456789ABCDEF0,
			wantLo: 0xFEDCBA9876543210,
		},
		{
			name:   "url-safe base64 (dash instead of plus)",
			input:  "EjRWeJq83vD-3LqYdlQyEA==",
			wantHi: 0x123456789ABCDEF0,
			wantLo: 0xFEDCBA9876543210,
		},
		{
			name:   "url-safe base64 (underscore instead of slash)",
			input:  "AAAAAAAAAP___________w==",
			wantHi: 0xFF,
			wantLo: 0xFFFFFFFFFFFFFFFF,
		},
		{
			name:    "invalid string",
			input:   "not-a-valid-id!",
			wantErr: true,
		},
		{
			name:    "too long for trace ID",
			input:   "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAlong",
			wantErr: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tid, err := TraceIDFromString(tc.input)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantHi, tid.High)
			assert.Equal(t, tc.wantLo, tid.Low)
		})
	}
}

func TestHTTPGatewayFindSpansOrdering(t *testing.T) {
	const terms = `[{"expression":{"field":{"level":"span","name":"duration"}},"direction":"desc"},{"expression":{"field":{"level":"span","name":"traceID"}}}]`
	for _, supported := range []bool{false, true} {
		t.Run(strconv.FormatBool(supported), func(t *testing.T) {
			q, qp := mockHTTPFindSpansQuery()
			gw := setupHTTPGatewayNoServer(t, "")
			qp.OrderBy = []tracestore.SpanSortOrder{
				tracestore.OrderBySpanField("duration", tracestore.SortDescending),
				tracestore.OrderBySpanField("traceID", ""),
			}
			// The mock returns spans when the backend sorts spans, and the refusal of the query service when it does
			// not.
			result := asFailedSeq2[tracestore.PageChunk[ptrace.Traces]](tracestore.SearchCapabilities{}.ValidateSpanSorting(qp.OrderBy))
			if supported {
				var chunks []tracestore.PageChunk[ptrace.Traces]
				for _, service := range []string{"service-a", "service-b", "service-a"} {
					trace := makeTestTrace()
					trace.ResourceSpans().At(0).Resource().Attributes().PutStr("service.name", service)
					chunks = append(chunks, tracestore.PageChunk[ptrace.Traces]{Results: trace})
				}
				result = asSeq2(chunks...)
			}
			gw.qs.On("FindSpans", matchContext, qp).Return(result).Once()
			q.Set("query.orderBy", terms)
			r := httptest.NewRequest(http.MethodGet, "/api/v3/spans?"+q.Encode(), http.NoBody)

			w := httptest.NewRecorder()
			gw.router.ServeHTTP(w, r)
			if !supported {
				assert.Equal(t, http.StatusNotImplemented, w.Code)
				assert.Contains(t, w.Body.String(), "does not support explicit span ordering")
				return
			}
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			var wrapper struct {
				Result json.RawMessage `json:"result"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &wrapper))
			var response api_v3.FindSpansResponse
			require.NoError(t, jsonpb.Unmarshal(bytes.NewReader(wrapper.Result), &response))
			var services []string
			for _, resource := range response.Spans.ToTraces().ResourceSpans().All() {
				value, _ := resource.Resource().Attributes().Get("service.name")
				services = append(services, value.Str())
			}
			assert.Equal(t, []string{"service-a", "service-b", "service-a"}, services)
		})
	}
}

func TestHTTPGatewayFindSpansMalformedOrder(t *testing.T) {
	for _, tc := range []struct {
		raw, want string
	}{
		{`[`, "malformed parameter query.orderBy"},
		{`[null]`, "malformed parameter query.orderBy"},
		{`[{}]`, "malformed parameter query.orderBy"},
		// Valid JSON that is not a list of sort terms fails protobuf decoding rather than json.Valid.
		{`{"not":"an array"}`, "malformed parameter query.orderBy"},
		{`[{"bogus":true}]`, "malformed parameter query.orderBy"},
		// Content after the array would otherwise be spliced into the wrapper object unnoticed.
		{`[]}{"garbage":true}`, "not a single JSON value"},
		{`[{"expression":{"field":{"level":"span","name":"duration"}}}],"orderBy":[]`, "not a single JSON value"},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			q, _ := mockHTTPFindSpansQuery()
			q.Set("query.orderBy", tc.raw)
			gw := setupHTTPGatewayNoServer(t, "")
			w := httptest.NewRecorder()
			gw.router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v3/spans?"+q.Encode(), http.NoBody))
			assert.Equal(t, http.StatusBadRequest, w.Code)
			assert.Contains(t, w.Body.String(), tc.want)
			gw.qs.AssertNotCalled(t, "FindSpans", mock.Anything, mock.Anything)
		})
	}
}

// TestHTTPGatewayFindSpansOrderRefusedByQueryService pins that an order that the gateway can decode and the query
// service refuses reaches the HTTP caller as a 400 that carries the reason.
func TestHTTPGatewayFindSpansOrderRefusedByQueryService(t *testing.T) {
	q, qp := mockHTTPFindSpansQuery()
	q.Set("query.orderBy", `[{"expression":{"field":{"level":"span","name":"duration"}},"direction":"sideways"}]`)
	qp.OrderBy = []tracestore.SpanSortOrder{tracestore.OrderBySpanField("duration", "sideways")}
	_, refusal := tracestore.NormalizeSpanOrder(qp.OrderBy)
	require.ErrorIs(t, refusal, tracestore.ErrSpanOrderInvalid)
	gw := setupHTTPGatewayNoServer(t, "")
	gw.qs.On("FindSpans", matchContext, qp).
		Return(asFailedSeq2[tracestore.PageChunk[ptrace.Traces]](refusal)).Once()

	w := httptest.NewRecorder()
	gw.router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v3/spans?"+q.Encode(), http.NoBody))

	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Contains(t, w.Body.String(), `direction \"sideways\" is unsupported`)
}
