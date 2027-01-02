// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/config/configauth"
	"go.opentelemetry.io/collector/config/confighttp"
	"go.opentelemetry.io/collector/config/configoptional"
	"go.opentelemetry.io/collector/pdata/ptrace"
	nooptrace "go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger-idl/proto-gen/api_v2"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/internal/jaegerai"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
	"github.com/jaegertracing/jaeger/components/extension/jaegerquery/queryinterceptor"
	"github.com/jaegertracing/jaeger/internal/proto-gen/api_v2/metrics"
	"github.com/jaegertracing/jaeger/internal/proto/api_v3"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/metricstore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/depstore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/testutils"
)

const (
	timeRangeParams = "query.startTimeMin=1970-01-01T00:00:00Z&query.startTimeMax=1970-01-02T00:00:00Z"

	capabilitiesPath             = "/api/v3/capabilities"
	servicesPath                 = "/api/v3/services"
	dependenciesPath             = "/api/dependencies?endTs=1000&lookback=1000"
	archivePath                  = "/api/archive/1"
	findSpansPath                = "/api/v3/spans?" + timeRangeParams
	findTracesPath               = "/api/v3/traces?query.serviceName=svc&" + timeRangeParams
	findSummariesPath            = "/api/v3/trace-summaries?query.serviceName=svc&" + timeRangeParams
	findSummariesAnyServicesPath = "/api/v3/trace-summaries?" + timeRangeParams
)

var (
	_ tracestore.Reader  = (*stubStorage)(nil)
	_ tracestore.Writer  = (*stubStorage)(nil)
	_ depstore.Reader    = (*stubStorage)(nil)
	_ metricstore.Reader = (*stubMetrics)(nil)

	// storageRoutes are the HTTP routes of the query API that call a storage.
	storageRoutes = []struct {
		method string
		path   string
	}{
		{
			method: http.MethodGet,
			path:   "/api/v3/traces/1",
		},
		{
			method: http.MethodGet,
			path:   findTracesPath,
		},
		{
			method: http.MethodGet,
			path:   findSummariesPath,
		},
		{
			method: http.MethodGet,
			path:   findSpansPath,
		},
		{
			method: http.MethodGet,
			path:   servicesPath,
		},
		{
			method: http.MethodGet,
			path:   "/api/v3/operations?service=svc",
		},
		{
			method: http.MethodPost,
			path:   archivePath,
		},
		{
			method: http.MethodGet,
			path:   dependenciesPath,
		},
		{
			method: http.MethodGet,
			path:   "/api/metrics/latencies?service=svc&quantile=0.95",
		},
		{
			method: http.MethodGet,
			path:   "/api/metrics/calls?service=svc",
		},
		{
			method: http.MethodGet,
			path:   "/api/metrics/calls?service=svc&filter=key:value",
		},
		{
			method: http.MethodGet,
			path:   "/api/metrics/errors?service=svc",
		},
		{
			method: http.MethodGet,
			path:   "/api/metrics/dimensions",
		},
	}
)

// stubStorage is a storage of traces and dependencies that holds no data and whose calls
// return the error returned by storageCallResult.
type stubStorage struct {
	storageCallResult func(ctx context.Context) error
	// failsCapabilities makes SearchCapabilities fail like the other calls. The query service
	// calls it before a search, so it has to succeed when the search itself is tested.
	failsCapabilities bool
}

func stubSeq[T any](ctx context.Context, s *stubStorage) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		if err := s.storageCallResult(ctx); err != nil {
			var zero T
			yield(zero, err)
		}
	}
}

func (s *stubStorage) GetTraces(ctx context.Context, _ ...tracestore.GetTraceParams) iter.Seq2[[]ptrace.Traces, error] {
	return stubSeq[[]ptrace.Traces](ctx, s)
}

func (s *stubStorage) GetServices(ctx context.Context) ([]string, error) {
	return nil, s.storageCallResult(ctx)
}

func (s *stubStorage) GetOperations(ctx context.Context, _ tracestore.OperationQueryParams) ([]tracestore.Operation, error) {
	return nil, s.storageCallResult(ctx)
}

func (s *stubStorage) FindSpans(ctx context.Context, _ tracestore.SpanQueryParams) iter.Seq2[tracestore.PageChunk[ptrace.Traces], error] {
	return stubSeq[tracestore.PageChunk[ptrace.Traces]](ctx, s)
}

func (s *stubStorage) FindTraceIDs(ctx context.Context, _ tracestore.TraceQueryParams) iter.Seq2[tracestore.PageChunk[[]tracestore.FoundTraceID], error] {
	return stubSeq[tracestore.PageChunk[[]tracestore.FoundTraceID]](ctx, s)
}

func (s *stubStorage) FindTraceSummaries(ctx context.Context, _ tracestore.TraceQueryParams) iter.Seq2[tracestore.PageChunk[[]tracestore.TraceSummary], error] {
	return stubSeq[tracestore.PageChunk[[]tracestore.TraceSummary]](ctx, s)
}

func (s *stubStorage) SearchCapabilities(ctx context.Context) (tracestore.SearchCapabilities, error) {
	if s.failsCapabilities {
		return tracestore.SearchCapabilities{}, s.storageCallResult(ctx)
	}
	return tracestore.SearchCapabilities{SpanSearch: true}, nil
}

func (s *stubStorage) WriteTraces(ctx context.Context, _ ptrace.Traces) error {
	return s.storageCallResult(ctx)
}

func (s *stubStorage) GetDependencies(ctx context.Context, _ depstore.QueryParameters) ([]model.DependencyLink, error) {
	return nil, s.storageCallResult(ctx)
}

// stubMetrics is the metric storage counterpart of stubStorage.
type stubMetrics struct {
	storageCallResult func(ctx context.Context) error
}

func (m *stubMetrics) GetLatencies(ctx context.Context, _ *metricstore.LatenciesQueryParameters) (*metrics.MetricFamily, error) {
	return nil, m.storageCallResult(ctx)
}

func (m *stubMetrics) GetCallRates(ctx context.Context, _ *metricstore.CallRateQueryParameters) (*metrics.MetricFamily, error) {
	return nil, m.storageCallResult(ctx)
}

func (m *stubMetrics) GetErrorRates(ctx context.Context, _ *metricstore.ErrorRateQueryParameters) (*metrics.MetricFamily, error) {
	return nil, m.storageCallResult(ctx)
}

func (m *stubMetrics) GetDimensions(ctx context.Context) ([]metricstore.Dimension, error) {
	return nil, m.storageCallResult(ctx)
}

// blockUntilDone fails only when the context is done. The fallback keeps a test of a
// request without a deadline from hanging.
func blockUntilDone(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(10 * time.Second):
		return errors.New("the request was not stopped")
	}
}

// failByOwnTimeout fails as a storage client does when its own timeout passes.
func failByOwnTimeout(context.Context) error {
	return fmt.Errorf("storage client: %w", context.DeadlineExceeded)
}

func newTimeoutTestServer(
	t *testing.T,
	storageCallResult func(ctx context.Context) error,
	failsCapabilities bool,
	configure func(*QueryOptions),
) *Server {
	serveAPIV2QueryService(t)
	testutils.SetFeatureGate(t, querysvc.DisableFindTracesGate, false)
	storage := &stubStorage{
		storageCallResult: storageCallResult,
		failsCapabilities: failsCapabilities,
	}
	qs := querysvc.NewQueryService(storage, storage, querysvc.QueryServiceOptions{
		ArchiveTraceReader: storage,
		ArchiveTraceWriter: storage,
	})
	opts := DefaultQueryOptions()
	opts.HTTP.NetAddr.Endpoint = "127.0.0.1:0"
	opts.GRPC.NetAddr.Endpoint = "127.0.0.1:0"
	configure(&opts)
	server, err := NewServer(context.Background(), qs, &stubMetrics{storageCallResult: storageCallResult}, &opts, noBackendCaps, noopTenancyMgr(),
		initTelSet(zaptest.NewLogger(t, zaptest.Level(zap.FatalLevel)), nooptrace.NewTracerProvider()))
	require.NoError(t, err)
	require.NoError(t, server.Start(context.Background()))
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	return server
}

func requestStatus(t *testing.T, server *Server, method, path string) int {
	req, err := http.NewRequest(method, "http://"+server.HTTPAddr()+path, http.NoBody)
	require.NoError(t, err)
	resp, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	return resp.StatusCode
}

func TestRequestTimeout_HTTPStatus(t *testing.T) {
	tests := []struct {
		name              string
		storageCallResult func(ctx context.Context) error
		basePath          string
		timeout           time.Duration
		expected          int
	}{
		{
			name:              "deadline of the request",
			storageCallResult: blockUntilDone,
			timeout:           5 * time.Millisecond,
			expected:          http.StatusGatewayTimeout,
		},
		{
			name:              "deadline of the request with base path",
			storageCallResult: blockUntilDone,
			basePath:          "/jaeger",
			timeout:           5 * time.Millisecond,
			expected:          http.StatusGatewayTimeout,
		},
		{
			name:              "timeout of the storage client",
			storageCallResult: failByOwnTimeout,
			timeout:           DefaultRequestTimeout,
			expected:          http.StatusInternalServerError,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			configure := func(opts *QueryOptions) {
				opts.BasePath = test.basePath
				opts.RequestTimeout = test.timeout
			}
			server := newTimeoutTestServer(t, test.storageCallResult, false, configure)
			for _, route := range storageRoutes {
				assert.Equal(t, test.expected, requestStatus(t, server, route.method, test.basePath+route.path), route.path)
			}
			server = newTimeoutTestServer(t, test.storageCallResult, true, configure)
			assert.Equal(t, test.expected, requestStatus(t, server, http.MethodGet, test.basePath+capabilitiesPath))
		})
	}
}

// TestRequestTimeout_HTTPStatusOfRefusal checks that an answer that was decided for another
// reason than the deadline is not replaced with 504 when it comes after the deadline.
func TestRequestTimeout_HTTPStatusOfRefusal(t *testing.T) {
	tests := []struct {
		name       string
		method     string
		path       string
		storageErr error
		expected   int
	}{
		{
			name:       "invalid query",
			method:     http.MethodGet,
			path:       servicesPath,
			storageErr: tracestore.ErrInvalidQuery,
			expected:   http.StatusBadRequest,
		},
		{
			name:       "denied access",
			method:     http.MethodGet,
			path:       servicesPath,
			storageErr: queryinterceptor.ErrAccessDenied,
			expected:   http.StatusForbidden,
		},
		{
			name:     "search without a match",
			method:   http.MethodGet,
			path:     findTracesPath,
			expected: http.StatusNotFound,
		},
		{
			name:     "archiving of a missing trace",
			method:   http.MethodPost,
			path:     archivePath,
			expected: http.StatusNotFound,
		},
		{
			name:       "unsupported call of API v3",
			method:     http.MethodGet,
			path:       servicesPath,
			storageErr: errors.ErrUnsupported,
			expected:   http.StatusNotImplemented,
		},
		{
			name:       "unsupported call of the legacy API",
			method:     http.MethodGet,
			path:       dependenciesPath,
			storageErr: errors.ErrUnsupported,
			expected:   http.StatusNotImplemented,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			answerAfterDeadline := func(ctx context.Context) error {
				if err := blockUntilDone(ctx); !errors.Is(err, context.DeadlineExceeded) {
					return err
				}
				return test.storageErr
			}
			server := newTimeoutTestServer(t, answerAfterDeadline, false, func(opts *QueryOptions) {
				opts.RequestTimeout = 5 * time.Millisecond
			})
			// The query service does not call the storage once the deadline has passed. In the
			// bubble the deadline passes only while the storage waits for it. The handler is
			// called directly, because network I/O would keep the clock of the bubble from advancing.
			synctest.Test(t, func(t *testing.T) {
				recorder := httptest.NewRecorder()
				request := httptest.NewRequest(test.method, test.path, http.NoBody).WithContext(t.Context())
				server.httpServer.Handler.ServeHTTP(recorder, request)
				assert.Equal(t, test.expected, recorder.Code)
			})
		})
	}
}

// firstReceiveError returns the error of the first message of a stream.
func firstReceiveError[M any, S interface{ Recv() (M, error) }](stream S, err error) error {
	if err != nil {
		return err
	}
	_, err = stream.Recv()
	return err
}

func TestRequestTimeout_GRPCStatus(t *testing.T) {
	start, end := time.Unix(0, 0), time.Unix(3600, 0)
	v3Query := &api_v3.TraceQueryParameters{
		ServiceName:  "svc",
		StartTimeMin: start,
		StartTimeMax: end,
	}
	v2TraceID := model.NewTraceID(0, 1)
	type call struct {
		name string
		do   func(ctx context.Context, conn *grpc.ClientConn) error
		// ownTimeoutCode is the status when the storage client times out by itself.
		ownTimeoutCode codes.Code
	}
	findSpans := call{
		name: "v3 FindSpans",
		do: func(ctx context.Context, conn *grpc.ClientConn) error {
			return firstReceiveError(api_v3.NewQueryServiceClient(conn).FindSpans(ctx, &api_v3.FindSpansRequest{
				Query: &api_v3.SpanQueryParameters{
					StartTimeMin: start,
					StartTimeMax: end,
				},
			}))
		},
		ownTimeoutCode: codes.DeadlineExceeded,
	}
	calls := []call{
		{
			name: "v3 GetTrace",
			do: func(ctx context.Context, conn *grpc.ClientConn) error {
				return firstReceiveError(api_v3.NewQueryServiceClient(conn).GetTrace(ctx, &api_v3.GetTraceRequest{TraceId: "1"}))
			},
			ownTimeoutCode: codes.DeadlineExceeded,
		},
		{
			name: "v3 GetTraces",
			do: func(ctx context.Context, conn *grpc.ClientConn) error {
				return firstReceiveError(api_v3.NewQueryServiceClient(conn).GetTraces(ctx, &api_v3.GetTracesRequest{
					TraceIds: []*api_v3.GetTraceParams{{TraceId: "1"}, {TraceId: "2"}},
				}))
			},
			ownTimeoutCode: codes.DeadlineExceeded,
		},
		{
			name: "v3 FindTraces",
			do: func(ctx context.Context, conn *grpc.ClientConn) error {
				return firstReceiveError(api_v3.NewQueryServiceClient(conn).FindTraces(ctx, &api_v3.FindTracesRequest{Query: v3Query}))
			},
			ownTimeoutCode: codes.DeadlineExceeded,
		},
		{
			name: "v3 FindTraceSummaries",
			do: func(ctx context.Context, conn *grpc.ClientConn) error {
				return firstReceiveError(api_v3.NewQueryServiceClient(conn).FindTraceSummaries(ctx, &api_v3.FindTraceSummariesRequest{Query: v3Query}))
			},
			ownTimeoutCode: codes.DeadlineExceeded,
		},
		findSpans,
		{
			name: "v3 GetServices",
			do: func(ctx context.Context, conn *grpc.ClientConn) error {
				_, err := api_v3.NewQueryServiceClient(conn).GetServices(ctx, &api_v3.GetServicesRequest{})
				return err
			},
			ownTimeoutCode: codes.DeadlineExceeded,
		},
		{
			name: "v3 GetOperations",
			do: func(ctx context.Context, conn *grpc.ClientConn) error {
				_, err := api_v3.NewQueryServiceClient(conn).GetOperations(ctx, &api_v3.GetOperationsRequest{Service: "svc"})
				return err
			},
			ownTimeoutCode: codes.DeadlineExceeded,
		},
		{
			name: "v3 GetDependencies",
			do: func(ctx context.Context, conn *grpc.ClientConn) error {
				_, err := api_v3.NewQueryServiceClient(conn).GetDependencies(ctx, &api_v3.GetDependenciesRequest{
					StartTime: start,
					EndTime:   end,
				})
				return err
			},
			ownTimeoutCode: codes.DeadlineExceeded,
		},
		{
			name: "v2 GetTrace",
			do: func(ctx context.Context, conn *grpc.ClientConn) error {
				return firstReceiveError(api_v2.NewQueryServiceClient(conn).GetTrace(ctx, &api_v2.GetTraceRequest{TraceID: v2TraceID}))
			},
			ownTimeoutCode: codes.Internal,
		},
		{
			name: "v2 ArchiveTrace",
			do: func(ctx context.Context, conn *grpc.ClientConn) error {
				_, err := api_v2.NewQueryServiceClient(conn).ArchiveTrace(ctx, &api_v2.ArchiveTraceRequest{TraceID: v2TraceID})
				return err
			},
			ownTimeoutCode: codes.Internal,
		},
		{
			name: "v2 FindTraces",
			do: func(ctx context.Context, conn *grpc.ClientConn) error {
				return firstReceiveError(api_v2.NewQueryServiceClient(conn).FindTraces(ctx, &api_v2.FindTracesRequest{
					Query: &api_v2.TraceQueryParameters{
						ServiceName:  "svc",
						StartTimeMin: start,
						StartTimeMax: end,
					},
				}))
			},
			ownTimeoutCode: codes.Internal,
		},
		{
			name: "v2 GetServices",
			do: func(ctx context.Context, conn *grpc.ClientConn) error {
				_, err := api_v2.NewQueryServiceClient(conn).GetServices(ctx, &api_v2.GetServicesRequest{})
				return err
			},
			ownTimeoutCode: codes.Internal,
		},
		{
			name: "v2 GetOperations",
			do: func(ctx context.Context, conn *grpc.ClientConn) error {
				_, err := api_v2.NewQueryServiceClient(conn).GetOperations(ctx, &api_v2.GetOperationsRequest{Service: "svc"})
				return err
			},
			ownTimeoutCode: codes.Internal,
		},
		{
			name: "v2 GetDependencies",
			do: func(ctx context.Context, conn *grpc.ClientConn) error {
				_, err := api_v2.NewQueryServiceClient(conn).GetDependencies(ctx, &api_v2.GetDependenciesRequest{
					StartTime: start,
					EndTime:   end,
				})
				return err
			},
			ownTimeoutCode: codes.Internal,
		},
	}
	getCapabilities := call{
		name: "v3 GetCapabilities",
		do: func(ctx context.Context, conn *grpc.ClientConn) error {
			_, err := api_v3.NewCapabilitiesClient(conn).GetCapabilities(ctx, &api_v3.GetCapabilitiesRequest{})
			return err
		},
		ownTimeoutCode: codes.Internal,
	}
	findSummariesOfAnyService := call{
		name: "v3 FindTraceSummaries without a service name",
		do: func(ctx context.Context, conn *grpc.ClientConn) error {
			return firstReceiveError(api_v3.NewQueryServiceClient(conn).FindTraceSummaries(ctx, &api_v3.FindTraceSummariesRequest{
				Query: &api_v3.TraceQueryParameters{
					StartTimeMin: start,
					StartTimeMax: end,
				},
			}))
		},
	}

	check := func(t *testing.T, server *Server, calls []call, expected func(call) codes.Code) {
		conn := newGRPCClient(t, server.GRPCAddr()).conn
		t.Cleanup(func() { require.NoError(t, conn.Close()) })
		for _, c := range calls {
			// The client sets no deadline, so the status can only come from the server.
			assert.Equal(t, expected(c), status.Code(c.do(context.Background(), conn)), c.name)
		}
	}
	t.Run("deadline of the request", func(t *testing.T) {
		configure := func(opts *QueryOptions) { opts.RequestTimeout = 5 * time.Millisecond }
		expected := func(call) codes.Code { return codes.DeadlineExceeded }
		check(t, newTimeoutTestServer(t, blockUntilDone, false, configure), calls, expected)
		capabilityCalls := []call{getCapabilities, findSpans, findSummariesOfAnyService}
		check(t, newTimeoutTestServer(t, blockUntilDone, true, configure), capabilityCalls, expected)
	})
	t.Run("timeout of the storage client", func(t *testing.T) {
		configure := func(*QueryOptions) {}
		expected := func(c call) codes.Code { return c.ownTimeoutCode }
		check(t, newTimeoutTestServer(t, failByOwnTimeout, false, configure), calls, expected)
		check(t, newTimeoutTestServer(t, failByOwnTimeout, true, configure), []call{getCapabilities}, expected)
	})
}

// TestRequestTimeout_HTTPStatusWhileReadingCapabilities covers the searches for which the
// query service asks the storage for its capabilities first.
func TestRequestTimeout_HTTPStatusWhileReadingCapabilities(t *testing.T) {
	server := newTimeoutTestServer(t, blockUntilDone, true, func(opts *QueryOptions) {
		opts.RequestTimeout = 5 * time.Millisecond
	})
	for _, path := range []string{findSpansPath, findSummariesAnyServicesPath} {
		assert.Equal(t, http.StatusGatewayTimeout, requestStatus(t, server, http.MethodGet, path), path)
	}
}

// TestRequestTimeout_Deadline checks the deadline that the storage sees, for a server with
// the default options.
func TestRequestTimeout_Deadline(t *testing.T) {
	const clientTimeout = 20 * time.Second
	deadlines := make(chan time.Time, 1)
	server := newTimeoutTestServer(t, func(ctx context.Context) error {
		deadline, _ := ctx.Deadline()
		deadlines <- deadline
		return errors.New("failed")
	}, false, func(*QueryOptions) {})
	conn := newGRPCClient(t, server.GRPCAddr()).conn
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	client := api_v3.NewQueryServiceClient(conn)

	tests := []struct {
		name string
		do   func(ctx context.Context)
	}{
		{
			name: "HTTP",
			do: func(ctx context.Context) {
				req := httptest.NewRequest(http.MethodGet, servicesPath, http.NoBody).WithContext(ctx)
				server.httpServer.Handler.ServeHTTP(httptest.NewRecorder(), req)
			},
		},
		{
			name: "gRPC unary",
			do: func(ctx context.Context) {
				_, err := client.GetServices(ctx, &api_v3.GetServicesRequest{})
				require.Error(t, err)
			},
		},
		{
			name: "gRPC stream",
			do: func(ctx context.Context) {
				require.Error(t, firstReceiveError(client.GetTrace(ctx, &api_v3.GetTraceRequest{TraceId: "1"})))
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			before := time.Now()
			test.do(context.Background())
			assert.WithinRange(t, <-deadlines, before.Add(DefaultRequestTimeout), time.Now().Add(DefaultRequestTimeout))
		})
		t.Run(test.name+" with a shorter client deadline", func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), clientTimeout)
			defer cancel()
			test.do(ctx)
			// The client sends its deadline as a rounded duration, hence the margin.
			assert.WithinDuration(t, time.Now().Add(clientTimeout), <-deadlines, 5*time.Second)
		})
	}
}

// deadlineRecordingAuthenticator admits every request and records whether it has a deadline.
type deadlineRecordingAuthenticator struct {
	component.StartFunc
	component.ShutdownFunc
	hasDeadline []bool
}

func (a *deadlineRecordingAuthenticator) Authenticate(ctx context.Context, _ map[string][]string) (context.Context, error) {
	_, ok := ctx.Deadline()
	a.hasDeadline = append(a.hasDeadline, ok)
	return ctx, nil
}

// TestRequestTimeout_OtherRoutesHaveNoDeadline uses a timeout that passes before a handler
// runs, so a route that had the deadline would fail.
func TestRequestTimeout_OtherRoutesHaveNoDeadline(t *testing.T) {
	var storageHasDeadline []bool
	storage := &stubStorage{storageCallResult: func(ctx context.Context) error {
		_, ok := ctx.Deadline()
		storageHasDeadline = append(storageHasDeadline, ok)
		return nil
	}}
	qs := querysvc.NewQueryService(storage, storage, querysvc.QueryServiceOptions{})

	upstream := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(upstream.Close)

	authID := component.MustNewID("test_auth")
	auth := &deadlineRecordingAuthenticator{}
	telset := initTelSet(zaptest.NewLogger(t), nooptrace.NewTracerProvider())
	telset.Host = &hostWithExtensions{extensions: map[component.ID]component.Component{authID: auth}}

	opts := DefaultQueryOptions()
	opts.RequestTimeout = time.Nanosecond
	opts.OTLPProxy = configoptional.Some(OTLPProxyConfig{Target: upstream.URL})
	aiCfg := jaegerai.Config{
		AgentURL:           "ws://localhost:1",
		MCP:                configoptional.Some(jaegerai.MCPConfig{}),
		MaxRequestBodySize: 1 << 20,
	}
	aiCfg.Auth = configoptional.Some(confighttp.AuthConfig{Config: configauth.Config{AuthenticatorID: authID}})
	opts.AI = configoptional.Some(aiCfg)

	var uiHasDeadline []bool
	backendCaps := func(r *http.Request) BackendCapabilities {
		_, ok := r.Context().Deadline()
		uiHasDeadline = append(uiHasDeadline, ok)
		return BackendCapabilities{}
	}
	handler, cs, err := initRouter(context.Background(), qs, nil, &opts, backendCaps, noopTenancyMgr(), telset)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cs.Close()) })
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)

	t.Run("OTLP proxy", func(t *testing.T) {
		resp, err := ts.Client().Post(ts.URL+"/api/otlp/v1/traces", "application/json", strings.NewReader("{}"))
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		assert.Equal(t, http.StatusOK, resp.StatusCode)
	})
	t.Run("UI", func(t *testing.T) {
		resp, err := ts.Client().Get(ts.URL + "/")
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, []bool{false}, uiHasDeadline)
	})
	t.Run("AI chat", func(t *testing.T) {
		auth.hasDeadline = nil
		resp, err := ts.Client().Post(ts.URL+"/api/ai/chat", "application/json", strings.NewReader("{}"))
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		assert.Equal(t, []bool{false}, auth.hasDeadline)
	})
	t.Run("MCP", func(t *testing.T) {
		client := mcp.NewClient(&mcp.Implementation{
			Name:    "test-client",
			Version: "0.0.0",
		}, nil)
		session, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{
			Endpoint:   ts.URL + "/api/ai/mcp/",
			HTTPClient: ts.Client(),
		}, nil)
		require.NoError(t, err)
		defer session.Close()
		storageHasDeadline = nil
		result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "get_services"})
		require.NoError(t, err)
		assert.False(t, result.IsError)
		assert.Equal(t, []bool{false}, storageHasDeadline)
	})
}

func TestRequestTimeout_HealthWatchStaysOpen(t *testing.T) {
	server := newTimeoutTestServer(t, blockUntilDone, false, func(opts *QueryOptions) {
		opts.RequestTimeout = time.Millisecond
	})
	conn := newGRPCClient(t, server.GRPCAddr()).conn
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	client := grpc_health_v1.NewHealthClient(conn)

	_, err := client.Check(context.Background(), &grpc_health_v1.HealthCheckRequest{})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream, err := client.Watch(ctx, &grpc_health_v1.HealthCheckRequest{})
	require.NoError(t, err)
	_, err = stream.Recv()
	require.NoError(t, err)

	watchErr := make(chan error, 1)
	go func() {
		_, err := stream.Recv()
		watchErr <- err
	}()
	select {
	case err := <-watchErr:
		require.Fail(t, "the server ended the stream", "%v", err)
	case <-time.After(20 * time.Millisecond):
	}
	cancel()
	assert.Equal(t, codes.Canceled, status.Code(<-watchErr))
}

func TestBackendFailureStatus(t *testing.T) {
	expiredCtx, cancelExpired := context.WithTimeout(context.Background(), 0)
	defer cancelExpired()
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	assert.Equal(t, http.StatusInternalServerError, backendFailureStatus(context.Background()))
	assert.Equal(t, http.StatusGatewayTimeout, backendFailureStatus(expiredCtx))
	assert.Equal(t, http.StatusInternalServerError, backendFailureStatus(canceledCtx))
}

func TestDeadlineStatus(t *testing.T) {
	expiredCtx, cancelExpired := context.WithTimeout(context.Background(), 0)
	defer cancelExpired()
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	tests := []struct {
		name     string
		ctx      context.Context
		err      error
		expected codes.Code
	}{
		{
			name:     "success after the deadline",
			ctx:      expiredCtx,
			err:      nil,
			expected: codes.OK,
		},
		{
			name:     "plain error after the deadline",
			ctx:      expiredCtx,
			err:      errors.New("failed"),
			expected: codes.DeadlineExceeded,
		},
		{
			name:     "internal error after the deadline",
			ctx:      expiredCtx,
			err:      status.Error(codes.Internal, "failed"),
			expected: codes.DeadlineExceeded,
		},
		{
			name:     "unavailable backend after the deadline",
			ctx:      expiredCtx,
			err:      status.Error(codes.Unavailable, "failed"),
			expected: codes.DeadlineExceeded,
		},
		{
			name:     "malformed request after the deadline",
			ctx:      expiredCtx,
			err:      status.Error(codes.InvalidArgument, "failed"),
			expected: codes.InvalidArgument,
		},
		{
			name:     "missing trace after the deadline",
			ctx:      expiredCtx,
			err:      status.Error(codes.NotFound, "failed"),
			expected: codes.NotFound,
		},
		{
			name:     "unsupported query after the deadline",
			ctx:      expiredCtx,
			err:      status.Error(codes.Unimplemented, "failed"),
			expected: codes.Unimplemented,
		},
		{
			name:     "denied request after the deadline",
			ctx:      expiredCtx,
			err:      status.Error(codes.PermissionDenied, "failed"),
			expected: codes.PermissionDenied,
		},
		{
			name:     "unauthenticated request after the deadline",
			ctx:      expiredCtx,
			err:      status.Error(codes.Unauthenticated, "failed"),
			expected: codes.Unauthenticated,
		},
		{
			name:     "internal error after the client canceled",
			ctx:      canceledCtx,
			err:      status.Error(codes.Internal, "failed"),
			expected: codes.Internal,
		},
		{
			name:     "internal error before the deadline",
			ctx:      context.Background(),
			err:      status.Error(codes.Internal, "failed"),
			expected: codes.Internal,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := deadlineStatus(test.ctx, test.err)
			assert.Equal(t, test.expected, status.Code(err))
			if test.err != nil {
				assert.Equal(t, "failed", status.Convert(err).Message())
			}
		})
	}
}
