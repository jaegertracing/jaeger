// Copyright (c) 2021 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package apiv3

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/featuregate"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	expression "github.com/jaegertracing/jaeger-idl/query/expression/v1"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
	"github.com/jaegertracing/jaeger/components/extension/jaegerquery/queryinterceptor"
	_ "github.com/jaegertracing/jaeger/internal/gogocodec" // force gogo codec registration
	"github.com/jaegertracing/jaeger/internal/jptrace"
	"github.com/jaegertracing/jaeger/internal/proto/api_v3"
	expressionproto "github.com/jaegertracing/jaeger/internal/proto/expression/v1"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/depstore"
	dependencystoremocks "github.com/jaegertracing/jaeger/internal/storage/v2/api/depstore/mocks"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	tracestoremocks "github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore/mocks"
)

var matchContext = mock.Anything

func newGrpcServer(t *testing.T, handler *Handler) (*grpc.Server, net.Addr) {
	server := grpc.NewServer()
	api_v3.RegisterQueryServiceServer(server, handler)
	api_v3.RegisterCapabilitiesServer(server, &CapabilitiesHandler{QueryService: handler.QueryService})

	lis, err := net.Listen("tcp", ":0")
	require.NoError(t, err)
	go func() {
		err := server.Serve(lis)
		assert.NoError(t, err)
	}()
	t.Cleanup(func() { server.Stop() })
	return server, lis.Addr()
}

type testServerClient struct {
	server     *grpc.Server
	address    net.Addr
	reader     *tracestoremocks.Reader
	depsReader *dependencystoremocks.Reader
	client     api_v3.QueryServiceClient
	caps       api_v3.CapabilitiesClient
}

// fakeStream records the last response the handler sends, or fails the send with sendErr when
// one is set. It stands in for the grpc.ServerStream a handler streams a response over, for
// whichever response message type T the RPC under test uses.
type fakeStream[T any] struct {
	grpc.ServerStream
	response *T
	sendErr  error
}

func (*fakeStream[T]) Context() context.Context {
	return context.Background()
}

func (s *fakeStream[T]) Send(response *T) error {
	if s.sendErr != nil {
		return s.sendErr
	}
	s.response = response
	return nil
}

// newTestServerClient stands up the handler over a backend that requires a service name and
// evaluates no filter, which is what most of these tests want.
func newTestServerClient(t *testing.T) *testServerClient {
	return newTestServerClientWithCapabilities(t, tracestore.SearchCapabilities{})
}

func newTestServerClientWithCapabilities(t *testing.T, caps tracestore.SearchCapabilities) *testServerClient {
	tsc := &testServerClient{
		reader:     &tracestoremocks.Reader{},
		depsReader: &dependencystoremocks.Reader{},
	}
	// The mock reader models a backend without native trace summaries: FindTraceSummaries
	// yields ErrUnsupported so the query service falls back to FindTraces + aggregation.
	tsc.reader.On("FindTraceSummaries", mock.Anything, mock.Anything).
		Return(iter.Seq2[tracestore.PageChunk[[]tracestore.TraceSummary], error](func(yield func(tracestore.PageChunk[[]tracestore.TraceSummary], error) bool) {
			yield(tracestore.PageChunk[[]tracestore.TraceSummary]{}, fmt.Errorf("unsupported: %w", errors.ErrUnsupported))
		})).Maybe()

	tsc.reader.On("SearchCapabilities", mock.Anything).Return(caps, nil).Maybe()
	q := querysvc.NewQueryService(
		tsc.reader,
		tsc.depsReader,
		querysvc.QueryServiceOptions{},
	)
	h := &Handler{
		QueryService: q,
	}
	tsc.server, tsc.address = newGrpcServer(t, h)

	conn, err := grpc.NewClient(
		tsc.address.String(),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() })
	tsc.client = api_v3.NewQueryServiceClient(conn)
	tsc.caps = api_v3.NewCapabilitiesClient(conn)

	return tsc
}

func TestGetTrace(t *testing.T) {
	testCases := []struct {
		name          string
		expectedQuery tracestore.GetTraceParams
		request       api_v3.GetTraceRequest
	}{
		{
			"TestGetTrace",
			tracestore.GetTraceParams{
				TraceID: traceID,
				Start:   time.Time{},
				End:     time.Time{},
			},
			api_v3.GetTraceRequest{TraceId: "1"},
		},
		{
			"TestGetTraceWithTimeWindow",
			tracestore.GetTraceParams{
				TraceID: traceID,
				Start:   time.Unix(1, 2).UTC(),
				End:     time.Unix(3, 4).UTC(),
			},
			api_v3.GetTraceRequest{
				TraceId:   "1",
				StartTime: time.Unix(1, 2).UTC(),
				EndTime:   time.Unix(3, 4).UTC(),
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			tsc := newTestServerClient(t)
			tsc.reader.On("GetTraces", matchContext, []tracestore.GetTraceParams{tc.expectedQuery}).
				Return(iter.Seq2[[]ptrace.Traces, error](func(yield func([]ptrace.Traces, error) bool) {
					yield([]ptrace.Traces{makeTestTrace()}, nil)
				})).Once()

			getTraceStream, err := tsc.client.GetTrace(context.Background(), &tc.request)
			require.NoError(t, err)
			recv, err := getTraceStream.Recv()
			require.NoError(t, err)
			td := recv.ToTraces()
			require.Equal(t, 1, td.SpanCount())
			assert.Equal(t, "foobar",
				td.ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0).Name())
			recv, err = getTraceStream.Recv()
			require.ErrorIs(t, err, io.EOF)
			assert.Nil(t, recv)
		})
	}
}

func TestGetTraceNotFound(t *testing.T) {
	tests := []struct {
		name    string
		batches [][]ptrace.Traces
	}{
		{name: "empty iterator"},
		{name: "empty batch", batches: [][]ptrace.Traces{{}}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			tsc := newTestServerClient(t)
			tsc.reader.On("GetTraces", matchContext, []tracestore.GetTraceParams{{TraceID: traceID}}).
				Return(iter.Seq2[[]ptrace.Traces, error](func(yield func([]ptrace.Traces, error) bool) {
					for _, batch := range test.batches {
						yield(batch, nil)
					}
				})).Once()

			getTraceStream, err := tsc.client.GetTrace(context.Background(), &api_v3.GetTraceRequest{TraceId: "1"})
			require.NoError(t, err)
			recv, err := getTraceStream.Recv()
			require.Equal(t, codes.NotFound, status.Code(err))
			require.ErrorContains(t, err, "trace not found")
			assert.Nil(t, recv)
		})
	}
}

func TestGetTraceEmptyBatchBeforeTrace(t *testing.T) {
	tsc := newTestServerClient(t)
	tsc.reader.On("GetTraces", matchContext, []tracestore.GetTraceParams{{TraceID: traceID}}).
		Return(iter.Seq2[[]ptrace.Traces, error](func(yield func([]ptrace.Traces, error) bool) {
			yield([]ptrace.Traces{}, nil)
			yield([]ptrace.Traces{makeTestTrace()}, nil)
		})).Once()

	getTraceStream, err := tsc.client.GetTrace(context.Background(), &api_v3.GetTraceRequest{TraceId: "1"})
	require.NoError(t, err)
	recv, err := getTraceStream.Recv()
	require.NoError(t, err)
	require.NotNil(t, recv)
	recv, err = getTraceStream.Recv()
	require.ErrorIs(t, err, io.EOF)
	assert.Nil(t, recv)
}

func TestGetTraceStorageError(t *testing.T) {
	tsc := newTestServerClient(t)
	tsc.reader.On("GetTraces", matchContext, []tracestore.GetTraceParams{{TraceID: traceID}}).
		Return(iter.Seq2[[]ptrace.Traces, error](func(yield func([]ptrace.Traces, error) bool) {
			yield(nil, assert.AnError)
		})).Once()

	getTraceStream, err := tsc.client.GetTrace(context.Background(), &api_v3.GetTraceRequest{
		TraceId: "1",
	})
	require.NoError(t, err)
	recv, err := getTraceStream.Recv()
	require.ErrorContains(t, err, assert.AnError.Error())
	assert.Nil(t, recv)
}

func TestGetTraceTraceIDError(t *testing.T) {
	tsc := newTestServerClient(t)
	tsc.reader.On("GetTraces", matchContext, mock.AnythingOfType("tracestore.GetTraceParams")).
		Return(iter.Seq2[[]ptrace.Traces, error](func(yield func([]ptrace.Traces, error) bool) {
			yield([]ptrace.Traces{}, nil)
		})).Once()

	getTraceStream, err := tsc.client.GetTrace(context.Background(), &api_v3.GetTraceRequest{
		TraceId:   "Z",
		StartTime: time.Now().Add(-2 * time.Hour),
		EndTime:   time.Now(),
	})
	require.NoError(t, err)
	recv, err := getTraceStream.Recv()
	require.ErrorContains(t, err, "strconv.ParseUint:")
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
	assert.Nil(t, recv)
}

func TestFindTraces(t *testing.T) {
	tsc := newTestServerClient(t)
	tsc.reader.On("FindTraces", matchContext, mock.AnythingOfType("tracestore.TraceQueryParams")).
		Return(iter.Seq2[[]ptrace.Traces, error](func(yield func([]ptrace.Traces, error) bool) {
			yield([]ptrace.Traces{makeTestTrace()}, nil)
		})).Once()

	responseStream, err := tsc.client.FindTraces(context.Background(), &api_v3.FindTracesRequest{
		Query: &api_v3.TraceQueryParameters{
			ServiceName:   "myservice",
			OperationName: "foobar",
			Attributes:    map[string]string{"foo": "bar"},
			StartTimeMin:  time.Now().Add(-2 * time.Hour),
			StartTimeMax:  time.Now(),
			DurationMin:   1 * time.Second,
			DurationMax:   2 * time.Second,
			SearchDepth:   10,
		},
	})
	require.NoError(t, err)
	recv, err := responseStream.Recv()
	require.NoError(t, err)
	td := recv.ToTraces()
	require.Equal(t, 1, td.SpanCount())
}

func TestTraceQueryParamsSearchDepth(t *testing.T) {
	baseQuery := func() *api_v3.TraceQueryParameters {
		return &api_v3.TraceQueryParameters{
			StartTimeMin: time.Now().Add(-2 * time.Hour),
			StartTimeMax: time.Now(),
		}
	}
	tests := []struct {
		name        string
		searchDepth int32
		expected    uint32
		wantErr     bool
	}{
		// The handler translates; the query service applies the default and refuses a negative
		// value, so both reach it as sent.
		{name: "unset passes through", searchDepth: 0, expected: 0},
		{name: "negative rejected", searchDepth: -1, wantErr: true},
		{name: "explicit value preserved", searchDepth: 42, expected: 42},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			query := baseQuery()
			query.SearchDepth = test.searchDepth
			params, err := traceQueryParams(query)
			if test.wantErr {
				require.ErrorIs(t, err, tracestore.ErrInvalidQuery)
				assert.Equal(t, codes.InvalidArgument, status.Code(asStatusError(err)))
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.expected, params.SearchDepth)
		})
	}
}

// TestTraceQueryParamsPagination pins that an api_v3.Pagination on the wire reaches
// querysvc.TraceQueryParams unchanged, and that an absent one leaves the zero value, which
// prepareSearchQuery reads as "not a paginated request" (RFC 0014 §4).
func TestTraceQueryParamsPagination(t *testing.T) {
	baseQuery := func() *api_v3.TraceQueryParameters {
		return &api_v3.TraceQueryParameters{
			StartTimeMin: time.Now().Add(-2 * time.Hour),
			StartTimeMax: time.Now(),
		}
	}
	t.Run("absent pagination", func(t *testing.T) {
		params, err := traceQueryParams(baseQuery())
		require.NoError(t, err)
		assert.Nil(t, params.Pagination)
	})
	t.Run("pagination present", func(t *testing.T) {
		query := baseQuery()
		query.Pagination = &api_v3.Pagination{PageSize: 25, PageToken: "opaque-cursor"}
		params, err := traceQueryParams(query)
		require.NoError(t, err)
		assert.Equal(t, &querysvc.Pagination{PageSize: 25, PageToken: "opaque-cursor"}, params.Pagination)
		assert.Zero(t, params.SearchDepth,
			"search_depth must not be defaulted when Pagination is present, or every paginated "+
				"request would trip the query service's mutual-exclusivity check")
	})
	t.Run("present but empty pagination keeps its presence", func(t *testing.T) {
		query := baseQuery()
		query.Pagination = &api_v3.Pagination{}
		params, err := traceQueryParams(query)
		require.NoError(t, err)
		assert.Equal(t, &querysvc.Pagination{}, params.Pagination,
			"the query service refuses this for its missing page size, so it must not read as absent")
	})
}

func TestFindTracesDefaultsSearchDepth(t *testing.T) {
	// A FindTraces request without search_depth (proto3 default 0) reaches the storage
	// backend with the default the query service applies. Some backends (e.g. the in-memory
	// store) reject a literal 0.
	tsc := newTestServerClient(t)
	tsc.reader.On("FindTraces", matchContext, mock.MatchedBy(func(q tracestore.TraceQueryParams) bool {
		return q.SearchDepth == querysvc.DefaultSearchDepth
	})).
		Return(iter.Seq2[[]ptrace.Traces, error](func(yield func([]ptrace.Traces, error) bool) {
			yield([]ptrace.Traces{makeTestTrace()}, nil)
		})).Once()

	responseStream, err := tsc.client.FindTraces(context.Background(), &api_v3.FindTracesRequest{
		Query: &api_v3.TraceQueryParameters{
			ServiceName:  "myservice",
			StartTimeMin: time.Now().Add(-2 * time.Hour),
			StartTimeMax: time.Now(),
		},
	})
	require.NoError(t, err)
	recv, err := responseStream.Recv()
	require.NoError(t, err)
	td := recv.ToTraces()
	require.Equal(t, 1, td.SpanCount())
	tsc.reader.AssertExpectations(t)
}

func TestFindTracesSendError(t *testing.T) {
	reader := new(tracestoremocks.Reader)
	reader.On("FindTraces", mock.Anything, mock.AnythingOfType("tracestore.TraceQueryParams")).
		Return(iter.Seq2[[]ptrace.Traces, error](func(yield func([]ptrace.Traces, error) bool) {
			yield([]ptrace.Traces{makeTestTrace()}, nil)
		})).Once()
	h := &Handler{
		QueryService: querysvc.NewQueryService(
			reader,
			new(dependencystoremocks.Reader),
			querysvc.QueryServiceOptions{},
		),
	}
	err := h.internalFindTraces(
		context.Background(),
		&api_v3.FindTracesRequest{
			Query: &api_v3.TraceQueryParameters{
				ServiceName:  "myservice",
				StartTimeMin: time.Now().Add(-2 * time.Hour),
				StartTimeMax: time.Now(),
			},
		},
		/* streamSend= */ func(*jptrace.TracesData) error {
			return assert.AnError
		},
	)
	require.ErrorContains(t, err, assert.AnError.Error())
	require.ErrorContains(t, err, "failed to send response")
}

// TestFindTracesRefusesSearchDepthOutOfRange pins that a negative search_depth, which this
// handler used to replace with the default, and one above the maximum, which it used to
// forward, are both InvalidArgument end to end. No FindTraces expectation is set, so a request
// reaching storage aborts the test.
func TestFindTracesRefusesSearchDepthOutOfRange(t *testing.T) {
	for name, depth := range map[string]int32{
		"negative":          -1,
		"above the maximum": int32(tracestore.MaxSearchDepth + 1),
	} {
		t.Run(name, func(t *testing.T) {
			tsc := newTestServerClient(t)
			responseStream, err := tsc.client.FindTraces(context.Background(), &api_v3.FindTracesRequest{
				Query: &api_v3.TraceQueryParameters{
					ServiceName:  "myservice",
					StartTimeMin: time.Now().Add(-2 * time.Hour),
					StartTimeMax: time.Now(),
					SearchDepth:  depth,
				},
			})
			require.NoError(t, err)
			recv, err := responseStream.Recv()
			require.ErrorContains(t, err, "search depth must be in [0, 10000]")
			assert.Equal(t, codes.InvalidArgument, status.Code(err))
			assert.Nil(t, recv)
		})
	}
}

func TestFindTracesQueryNil(t *testing.T) {
	tsc := newTestServerClient(t)
	responseStream, err := tsc.client.FindTraces(context.Background(), &api_v3.FindTracesRequest{})
	require.NoError(t, err)
	recv, err := responseStream.Recv()
	require.ErrorContains(t, err, "missing query")
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
	assert.Nil(t, recv)

	responseStream, err = tsc.client.FindTraces(context.Background(), &api_v3.FindTracesRequest{
		Query: &api_v3.TraceQueryParameters{},
	})
	require.NoError(t, err)
	recv, err = responseStream.Recv()
	require.ErrorContains(t, err, "min and max start time are required")
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
	assert.Nil(t, recv)
}

func TestFindTracesStorageError(t *testing.T) {
	tsc := newTestServerClient(t)
	tsc.reader.On("FindTraces", matchContext, mock.AnythingOfType("tracestore.TraceQueryParams")).
		Return(iter.Seq2[[]ptrace.Traces, error](func(yield func([]ptrace.Traces, error) bool) {
			yield(nil, assert.AnError)
		})).Once()

	responseStream, err := tsc.client.FindTraces(context.Background(), &api_v3.FindTracesRequest{
		Query: &api_v3.TraceQueryParameters{
			ServiceName:  "myservice",
			StartTimeMin: time.Now().Add(-2 * time.Hour),
			StartTimeMax: time.Now(),
		},
	})
	require.NoError(t, err)
	recv, err := responseStream.Recv()
	require.ErrorContains(t, err, assert.AnError.Error())
	assert.Nil(t, recv)
}

func TestGetServices(t *testing.T) {
	tsc := newTestServerClient(t)
	tsc.reader.On("GetServices", matchContext).Return(
		[]string{"foo"}, nil,
	).Once()

	response, err := tsc.client.GetServices(context.Background(), &api_v3.GetServicesRequest{})
	require.NoError(t, err)
	assert.Equal(t, []string{"foo"}, response.GetServices())
}

func TestGetServicesStorageError(t *testing.T) {
	tsc := newTestServerClient(t)
	tsc.reader.On("GetServices", matchContext).Return(
		nil, assert.AnError,
	).Once()

	response, err := tsc.client.GetServices(context.Background(), &api_v3.GetServicesRequest{})
	require.ErrorContains(t, err, assert.AnError.Error())
	assert.Nil(t, response)
}

func TestGetOperations(t *testing.T) {
	tsc := newTestServerClient(t)
	tsc.reader.On("GetOperations", matchContext, mock.AnythingOfType("tracestore.OperationQueryParams")).Return(
		[]tracestore.Operation{
			{
				Name: "get_users",
			},
		}, nil,
	).Once()

	response, err := tsc.client.GetOperations(context.Background(), &api_v3.GetOperationsRequest{})
	require.NoError(t, err)
	assert.Equal(t, []*api_v3.Operation{
		{
			Name: "get_users",
		},
	}, response.GetOperations())
}

func TestFindTraceSummaries(t *testing.T) {
	tsc := newTestServerClient(t)
	tsc.reader.On("FindTraces", matchContext, mock.AnythingOfType("tracestore.TraceQueryParams")).
		Return(iter.Seq2[[]ptrace.Traces, error](func(yield func([]ptrace.Traces, error) bool) {
			yield([]ptrace.Traces{makeTestTrace()}, nil)
		})).Once()

	responseStream, err := tsc.client.FindTraceSummaries(context.Background(), &api_v3.FindTraceSummariesRequest{
		Query: &api_v3.TraceQueryParameters{
			ServiceName:  "myservice",
			StartTimeMin: time.Now().Add(-2 * time.Hour),
			StartTimeMax: time.Now(),
		},
	})
	require.NoError(t, err)
	recv, err := responseStream.Recv()
	require.NoError(t, err)
	require.Len(t, recv.GetSummaries(), 1)
	assert.Equal(t, traceID.String(), recv.GetSummaries()[0].GetTraceId())
}

func TestFindTraceSummariesPreservesNextPageToken(t *testing.T) {
	reader := &tracestoremocks.Reader{}
	reader.On("FindTraceSummaries", mock.Anything, mock.Anything).
		Return(iter.Seq2[tracestore.PageChunk[[]tracestore.TraceSummary], error](func(yield func(tracestore.PageChunk[[]tracestore.TraceSummary], error) bool) {
			yield(tracestore.PageChunk[[]tracestore.TraceSummary]{NextPageToken: "next-page"}, nil)
		})).Once()
	handler := &Handler{QueryService: querysvc.NewQueryService(
		reader,
		&dependencystoremocks.Reader{},
		querysvc.QueryServiceOptions{},
	)}
	stream := &fakeStream[api_v3.FindTraceSummariesResponse]{}

	err := handler.FindTraceSummaries(&api_v3.FindTraceSummariesRequest{
		Query: &api_v3.TraceQueryParameters{
			ServiceName:  "service-a",
			StartTimeMin: time.Now().Add(-time.Hour),
			StartTimeMax: time.Now(),
		},
	}, stream)

	require.NoError(t, err)
	require.NotNil(t, stream.response)
	assert.Equal(t, "next-page", stream.response.GetNextPageToken())
}

func TestFindTraceSummariesQueryNil(t *testing.T) {
	tsc := newTestServerClient(t)
	responseStream, err := tsc.client.FindTraceSummaries(context.Background(), &api_v3.FindTraceSummariesRequest{})
	require.NoError(t, err)
	recv, err := responseStream.Recv()
	require.ErrorContains(t, err, "missing query")
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
	assert.Nil(t, recv)

	responseStream, err = tsc.client.FindTraceSummaries(context.Background(), &api_v3.FindTraceSummariesRequest{
		Query: &api_v3.TraceQueryParameters{},
	})
	require.NoError(t, err)
	recv, err = responseStream.Recv()
	require.ErrorContains(t, err, "min and max start time are required")
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
	assert.Nil(t, recv)
}

func TestFindTraceSummariesStorageError(t *testing.T) {
	tsc := newTestServerClient(t)
	tsc.reader.On("FindTraces", matchContext, mock.AnythingOfType("tracestore.TraceQueryParams")).
		Return(iter.Seq2[[]ptrace.Traces, error](func(yield func([]ptrace.Traces, error) bool) {
			yield(nil, assert.AnError)
		})).Once()

	responseStream, err := tsc.client.FindTraceSummaries(context.Background(), &api_v3.FindTraceSummariesRequest{
		Query: &api_v3.TraceQueryParameters{
			ServiceName:  "myservice",
			StartTimeMin: time.Now().Add(-2 * time.Hour),
			StartTimeMax: time.Now(),
		},
	})
	require.NoError(t, err)
	recv, err := responseStream.Recv()
	require.ErrorContains(t, err, assert.AnError.Error())
	assert.Nil(t, recv)
}

func TestFindTraceSummariesSendError(t *testing.T) {
	reader := new(tracestoremocks.Reader)
	reader.On("FindTraceSummaries", mock.Anything, mock.Anything).
		Return(iter.Seq2[tracestore.PageChunk[[]tracestore.TraceSummary], error](func(yield func(tracestore.PageChunk[[]tracestore.TraceSummary], error) bool) {
			yield(tracestore.PageChunk[[]tracestore.TraceSummary]{Results: []tracestore.TraceSummary{{TraceID: traceID}}}, nil)
		})).Once()
	h := &Handler{
		QueryService: querysvc.NewQueryService(
			reader,
			new(dependencystoremocks.Reader),
			querysvc.QueryServiceOptions{},
		),
	}
	err := h.FindTraceSummaries(&api_v3.FindTraceSummariesRequest{
		Query: &api_v3.TraceQueryParameters{
			ServiceName:  "myservice",
			StartTimeMin: time.Now().Add(-time.Hour),
			StartTimeMax: time.Now(),
		},
	}, &fakeStream[api_v3.FindTraceSummariesResponse]{sendErr: assert.AnError})
	require.ErrorContains(t, err, "failed to send response stream chunk")
	require.ErrorContains(t, err, assert.AnError.Error())
	reader.AssertExpectations(t)
}

// TestFindSpans covers the success path: a backend that declares SpanSearch is asked for spans
// through the handler's spanQueryParams conversion, and the result comes back as a single chunk.
func TestFindSpans(t *testing.T) {
	tsc := newTestServerClientWithCapabilities(t, tracestore.SearchCapabilities{SpanSearch: true})
	tsc.reader.On("FindSpans", matchContext, mock.AnythingOfType("tracestore.SpanQueryParams")).
		Return(iter.Seq2[tracestore.PageChunk[ptrace.Traces], error](func(yield func(tracestore.PageChunk[ptrace.Traces], error) bool) {
			yield(tracestore.PageChunk[ptrace.Traces]{Results: makeTestTrace()}, nil)
		})).Once()

	responseStream, err := tsc.client.FindSpans(context.Background(), &api_v3.FindSpansRequest{
		Query: &api_v3.SpanQueryParameters{
			StartTimeMin: time.Now().Add(-2 * time.Hour),
			StartTimeMax: time.Now(),
		},
	})
	require.NoError(t, err)
	recv, err := responseStream.Recv()
	require.NoError(t, err)
	require.Equal(t, 1, recv.GetSpans().ToTraces().SpanCount())
}

// TestFindSpansPreservesNextPageToken pins that the page token on the final chunk reaches the
// caller unchanged; the handler does not read or interpret it.
func TestFindSpansPreservesNextPageToken(t *testing.T) {
	enablePagination(t)
	reader := &tracestoremocks.Reader{}
	reader.On("SearchCapabilities", mock.Anything).Return(tracestore.SearchCapabilities{SpanSearch: true}, nil)
	reader.On("FindSpans", mock.Anything, mock.Anything).
		Return(iter.Seq2[tracestore.PageChunk[ptrace.Traces], error](func(yield func(tracestore.PageChunk[ptrace.Traces], error) bool) {
			yield(tracestore.PageChunk[ptrace.Traces]{Results: ptrace.NewTraces(), NextPageToken: "next-page"}, nil)
		})).Once()
	handler := &Handler{QueryService: querysvc.NewQueryService(
		reader,
		&dependencystoremocks.Reader{},
		querysvc.QueryServiceOptions{},
	)}
	stream := &fakeStream[api_v3.FindSpansResponse]{}

	err := handler.FindSpans(&api_v3.FindSpansRequest{
		Query: &api_v3.SpanQueryParameters{
			StartTimeMin: time.Now().Add(-time.Hour),
			StartTimeMax: time.Now(),
		},
	}, stream)

	require.NoError(t, err)
	require.NotNil(t, stream.response)
	assert.Equal(t, "next-page", stream.response.GetNextPageToken())
}

// TestFindSpansQueryNil pins the two structural refusals a query has to pass before it ever
// reaches the query service: a missing query, and a missing time range.
func TestFindSpansQueryNil(t *testing.T) {
	tsc := newTestServerClientWithCapabilities(t, tracestore.SearchCapabilities{SpanSearch: true})
	responseStream, err := tsc.client.FindSpans(context.Background(), &api_v3.FindSpansRequest{})
	require.NoError(t, err)
	recv, err := responseStream.Recv()
	require.ErrorContains(t, err, "missing query")
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
	assert.Nil(t, recv)

	responseStream, err = tsc.client.FindSpans(context.Background(), &api_v3.FindSpansRequest{
		Query: &api_v3.SpanQueryParameters{},
	})
	require.NoError(t, err)
	recv, err = responseStream.Recv()
	require.ErrorContains(t, err, "start_time_min and start_time_max are required")
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
	assert.Nil(t, recv)
}

// TestSpanQueryParamsPagination pins that an api_v3.Pagination on the wire reaches the query
// service as sent: the handler translates and decides nothing, the same as traceQueryParams. An
// absent message and an empty one are the same request, one the query service bounds itself.
func TestSpanQueryParamsPagination(t *testing.T) {
	query := &api_v3.SpanQueryParameters{
		StartTimeMin: time.Now().Add(-2 * time.Hour),
		StartTimeMax: time.Now(),
	}
	t.Run("absent", func(t *testing.T) {
		params, err := spanQueryParams(query)
		require.NoError(t, err)
		assert.Zero(t, params.Pagination)
	})
	t.Run("present", func(t *testing.T) {
		query.Pagination = &api_v3.Pagination{PageSize: 25, PageToken: "opaque-cursor"}
		params, err := spanQueryParams(query)
		require.NoError(t, err)
		assert.Equal(t, querysvc.Pagination{PageSize: 25, PageToken: "opaque-cursor"}, params.Pagination)
	})
}

// TestFindSpansUnsupported pins the refusal for a backend that does not declare SpanSearch
// (RFC 0016 §4.5): the request is well-formed but this deployment cannot serve it, so it is
// Unimplemented rather than InvalidArgument or the Unknown a bare error would produce.
func TestFindSpansUnsupported(t *testing.T) {
	tsc := newTestServerClient(t)

	responseStream, err := tsc.client.FindSpans(context.Background(), &api_v3.FindSpansRequest{
		Query: &api_v3.SpanQueryParameters{
			StartTimeMin: time.Now().Add(-2 * time.Hour),
			StartTimeMax: time.Now(),
		},
	})
	require.NoError(t, err)
	_, err = responseStream.Recv()
	require.ErrorContains(t, err, "does not declare span search support")
	assert.Equal(t, codes.Unimplemented, status.Code(err))
}

func TestFindSpansStorageError(t *testing.T) {
	tsc := newTestServerClientWithCapabilities(t, tracestore.SearchCapabilities{SpanSearch: true})
	tsc.reader.On("FindSpans", matchContext, mock.AnythingOfType("tracestore.SpanQueryParams")).
		Return(iter.Seq2[tracestore.PageChunk[ptrace.Traces], error](func(yield func(tracestore.PageChunk[ptrace.Traces], error) bool) {
			yield(tracestore.PageChunk[ptrace.Traces]{}, assert.AnError)
		})).Once()

	responseStream, err := tsc.client.FindSpans(context.Background(), &api_v3.FindSpansRequest{
		Query: &api_v3.SpanQueryParameters{
			StartTimeMin: time.Now().Add(-2 * time.Hour),
			StartTimeMax: time.Now(),
		},
	})
	require.NoError(t, err)
	recv, err := responseStream.Recv()
	require.ErrorContains(t, err, assert.AnError.Error())
	assert.Nil(t, recv)
}

func TestFindSpansSendError(t *testing.T) {
	reader := new(tracestoremocks.Reader)
	reader.On("SearchCapabilities", mock.Anything).Return(tracestore.SearchCapabilities{SpanSearch: true}, nil)
	reader.On("FindSpans", mock.Anything, mock.Anything).
		Return(iter.Seq2[tracestore.PageChunk[ptrace.Traces], error](func(yield func(tracestore.PageChunk[ptrace.Traces], error) bool) {
			yield(tracestore.PageChunk[ptrace.Traces]{Results: makeTestTrace()}, nil)
		})).Once()
	h := &Handler{
		QueryService: querysvc.NewQueryService(
			reader,
			new(dependencystoremocks.Reader),
			querysvc.QueryServiceOptions{},
		),
	}
	err := h.FindSpans(&api_v3.FindSpansRequest{
		Query: &api_v3.SpanQueryParameters{
			StartTimeMin: time.Now().Add(-time.Hour),
			StartTimeMax: time.Now(),
		},
	}, &fakeStream[api_v3.FindSpansResponse]{sendErr: assert.AnError})
	require.ErrorContains(t, err, "failed to send response stream chunk")
	require.ErrorContains(t, err, assert.AnError.Error())
	reader.AssertExpectations(t)
}

// TestFindSpansWithFilter covers what the handler contributes to the filter plumbing: it
// decodes the proto filter into the AST and hands it to the query service.
func TestFindSpansWithFilter(t *testing.T) {
	tsc := newTestServerClientWithCapabilities(t, tracestore.SearchCapabilities{
		SpanSearch: true,
		Filter: &tracestore.FilterCapabilities{
			Levels:    []expression.Level{expression.LevelSpan},
			Operators: []expression.Operator{expression.OpEq},
		},
	})
	var dispatched tracestore.SpanQueryParams
	tsc.reader.On("FindSpans", matchContext, mock.AnythingOfType("tracestore.SpanQueryParams")).
		Run(func(args mock.Arguments) {
			dispatched = args.Get(1).(tracestore.SpanQueryParams)
		}).
		Return(iter.Seq2[tracestore.PageChunk[ptrace.Traces], error](func(yield func(tracestore.PageChunk[ptrace.Traces], error) bool) {
			yield(tracestore.PageChunk[ptrace.Traces]{Results: makeTestTrace()}, nil)
		})).Once()

	responseStream, err := tsc.client.FindSpans(context.Background(), &api_v3.FindSpansRequest{
		Query: &api_v3.SpanQueryParameters{
			StartTimeMin: time.Now().Add(-2 * time.Hour),
			StartTimeMax: time.Now(),
			Filter: &expressionproto.Call{Op: "eq", Args: []*expressionproto.Expression{
				{Term: &expressionproto.Expression_Attr{Attr: &expressionproto.AttributeReference{Key: "http.route", Level: "span"}}},
				{Term: &expressionproto.Expression_Scalar{Scalar: &expressionproto.Scalar{Value: "/cart"}}},
			}},
		},
	})
	require.NoError(t, err)
	recv, err := responseStream.Recv()
	require.NoError(t, err)
	require.Equal(t, 1, recv.GetSpans().ToTraces().SpanCount())

	assert.Equal(t, p.Span().Attr("http.route").Eq("/cart"), dispatched.Filter)
}

// TestFindSpansMalformedFilter pins that a filter this build cannot make sense of reaches the
// caller as InvalidArgument rather than as an unknown error.
func TestFindSpansMalformedFilter(t *testing.T) {
	tsc := newTestServerClient(t)

	responseStream, err := tsc.client.FindSpans(context.Background(), &api_v3.FindSpansRequest{
		Query: &api_v3.SpanQueryParameters{
			StartTimeMin: time.Now().Add(-2 * time.Hour),
			StartTimeMax: time.Now(),
			Filter:       &expressionproto.Call{Op: "matches"},
		},
	})
	require.NoError(t, err)

	_, err = responseStream.Recv()
	require.ErrorContains(t, err, `unknown filter operator "matches"`)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
}

// TestFindSpansUndecodableFilter covers the refusal the handler makes itself, on a filter the
// AST has no node for: the request never reaches the query service, so the reader here has no
// expectations and a call to it would fail the test.
func TestFindSpansUndecodableFilter(t *testing.T) {
	tsc := newTestServerClient(t)

	responseStream, err := tsc.client.FindSpans(context.Background(), &api_v3.FindSpansRequest{
		Query: &api_v3.SpanQueryParameters{
			StartTimeMin: time.Now().Add(-2 * time.Hour),
			StartTimeMax: time.Now(),
			Filter: &expressionproto.Call{Op: "eq", Args: []*expressionproto.Expression{
				{Term: &expressionproto.Expression_Attr{Attr: &expressionproto.AttributeReference{Key: "a"}}},
				{},
			}},
		},
	})
	require.NoError(t, err)

	_, err = responseStream.Recv()
	require.ErrorContains(t, err, "filter argument is empty")
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
}

func TestGetOperationsStorageError(t *testing.T) {
	tsc := newTestServerClient(t)
	tsc.reader.On("GetOperations", matchContext, mock.AnythingOfType("tracestore.OperationQueryParams")).Return(
		nil, assert.AnError,
	).Once()

	response, err := tsc.client.GetOperations(context.Background(), &api_v3.GetOperationsRequest{})
	require.ErrorContains(t, err, assert.AnError.Error())
	assert.Nil(t, response)
}

func TestGetDependencies(t *testing.T) {
	tsc := newTestServerClient(t)
	endTime := time.Now().UTC()
	lookback := 24 * time.Hour

	expectedDeps := []model.DependencyLink{
		{
			Parent:    "frontend",
			Child:     "backend",
			CallCount: 100,
			Source:    "traces",
		},
	}

	tsc.depsReader.On("GetDependencies", matchContext, mock.MatchedBy(func(p depstore.QueryParameters) bool {
		return p.EndTime.Equal(endTime) && p.StartTime.Equal(endTime.Add(-lookback))
	})).Return(expectedDeps, nil).Once()

	response, err := tsc.client.GetDependencies(context.Background(), &api_v3.GetDependenciesRequest{
		StartTime: endTime.Add(-lookback),
		EndTime:   endTime,
	})
	require.NoError(t, err)
	assert.Len(t, response.GetDependencies(), 1)
	assert.Equal(t, "frontend", response.GetDependencies()[0].Parent)
	assert.Equal(t, "backend", response.GetDependencies()[0].Child)
	assert.Equal(t, uint64(100), response.GetDependencies()[0].CallCount)
}

func TestGetDependenciesStorageError(t *testing.T) {
	tsc := newTestServerClient(t)
	tsc.depsReader.On("GetDependencies", matchContext, mock.Anything).Return(
		nil, assert.AnError,
	).Once()

	endTime := time.Now().UTC()
	response, err := tsc.client.GetDependencies(context.Background(), &api_v3.GetDependenciesRequest{
		StartTime: endTime.Add(-24 * time.Hour),
		EndTime:   endTime,
	})
	require.ErrorContains(t, err, assert.AnError.Error())
	assert.Nil(t, response)
}

func TestGetDependencies_InvalidArguments(t *testing.T) {
	tests := []struct {
		name    string
		request *api_v3.GetDependenciesRequest
		errMsg  string
	}{
		{
			name:    "zero StartTime",
			request: &api_v3.GetDependenciesRequest{EndTime: time.Now().UTC()},
			errMsg:  "start_time is required",
		},
		{
			name:    "zero EndTime",
			request: &api_v3.GetDependenciesRequest{StartTime: time.Now().UTC()},
			errMsg:  "end_time is required",
		},
		{
			name:    "end_time before start_time",
			request: &api_v3.GetDependenciesRequest{StartTime: time.Now().UTC(), EndTime: time.Now().UTC().Add(-1 * time.Hour)},
			errMsg:  "end_time must be after start_time",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tsc := newTestServerClient(t)
			response, err := tsc.client.GetDependencies(context.Background(), tt.request)
			require.ErrorContains(t, err, tt.errMsg)
			assert.Nil(t, response)
		})
	}
}

// enablePagination turns the pagination feature gate on for one test and restores it afterwards.
// The query service returns a reader's continuation token only while the gate is enabled.
func enablePagination(t *testing.T) {
	setPagination(t, true)
}

// setPagination sets the pagination feature gate for one test and restores it afterwards.
func setPagination(t *testing.T, enabled bool) {
	gate := querysvc.PaginationGate
	original := gate.IsEnabled()
	require.NoError(t, featuregate.GlobalRegistry().Set(gate.ID(), enabled))
	t.Cleanup(func() {
		require.NoError(t, featuregate.GlobalRegistry().Set(gate.ID(), original))
	})
}

// TestFindTracesWithFilter covers what the handler contributes to the filter plumbing: it
// decodes the proto filter into the AST and hands it to the query service. The backend here
// declares filter support so the filter arrives at the reader as the handler built it; what
// the query service does for a backend that declares none is that package's own test.
func TestFindTracesWithFilter(t *testing.T) {
	tsc := newTestServerClientWithCapabilities(t, tracestore.SearchCapabilities{
		WithoutServiceName: true,
		Filter: &tracestore.FilterCapabilities{
			Levels:    []expression.Level{expression.LevelResource},
			Operators: []expression.Operator{expression.OpAnd, expression.OpEq},
		},
	})
	var dispatched tracestore.TraceQueryParams
	tsc.reader.On("FindTraces", matchContext, mock.AnythingOfType("tracestore.TraceQueryParams")).
		Run(func(args mock.Arguments) {
			dispatched = args.Get(1).(tracestore.TraceQueryParams)
		}).
		Return(iter.Seq2[[]ptrace.Traces, error](func(yield func([]ptrace.Traces, error) bool) {
			yield([]ptrace.Traces{makeTestTrace()}, nil)
		})).Once()

	responseStream, err := tsc.client.FindTraces(context.Background(), &api_v3.FindTracesRequest{
		Query: &api_v3.TraceQueryParameters{
			StartTimeMin: time.Now().Add(-2 * time.Hour),
			StartTimeMax: time.Now(),
			Filter: &expressionproto.Call{Op: "and", Args: []*expressionproto.Expression{
				{Term: &expressionproto.Expression_Call{Call: &expressionproto.Call{Op: "eq", Args: []*expressionproto.Expression{
					{Term: &expressionproto.Expression_Field{Field: &expressionproto.FieldReference{Name: "service", Level: "resource"}}},
					{Term: &expressionproto.Expression_Scalar{Scalar: &expressionproto.Scalar{Value: "myservice"}}},
				}}}},
				{Term: &expressionproto.Expression_Call{Call: &expressionproto.Call{Op: "eq", Args: []*expressionproto.Expression{
					{Term: &expressionproto.Expression_Attr{Attr: &expressionproto.AttributeReference{Key: "foo"}}},
					{Term: &expressionproto.Expression_Scalar{Scalar: &expressionproto.Scalar{Value: "bar"}}},
				}}}},
			}},
		},
	})
	require.NoError(t, err)
	recv, err := responseStream.Recv()
	require.NoError(t, err)
	require.Equal(t, 1, recv.ToTraces().SpanCount())

	// The service name is compared as text because expression.ResolveConstants read the untyped
	// constant as the type resource.service declares.
	assert.Equal(t, p.And(
		p.Resource().Service.Eq(p.String("myservice")),
		p.Attr("foo").Eq("bar"),
	), dispatched.Filter)
}

// TestFindTracesMalformedFilter pins that a filter this build cannot make sense of reaches the
// caller as InvalidArgument rather than as an unknown error. The refusal itself belongs to the
// query service, which is where a decoded tree is validated; what this asserts is the gRPC
// mapping of it.
func TestFindTracesMalformedFilter(t *testing.T) {
	tsc := newTestServerClient(t)

	responseStream, err := tsc.client.FindTraces(context.Background(), &api_v3.FindTracesRequest{
		Query: &api_v3.TraceQueryParameters{
			StartTimeMin: time.Now().Add(-2 * time.Hour),
			StartTimeMax: time.Now(),
			Filter:       &expressionproto.Call{Op: "matches"},
		},
	})
	require.NoError(t, err)

	_, err = responseStream.Recv()
	require.ErrorContains(t, err, `unknown filter operator "matches"`)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
}

// TestFindTracesUndecodableFilter covers the refusal the handler makes itself, on a filter the
// AST has no node for: the request never reaches the query service, so the reader here has no
// expectations and a call to it would fail the test.
func TestFindTracesUndecodableFilter(t *testing.T) {
	tsc := newTestServerClient(t)

	responseStream, err := tsc.client.FindTraces(context.Background(), &api_v3.FindTracesRequest{
		Query: &api_v3.TraceQueryParameters{
			StartTimeMin: time.Now().Add(-2 * time.Hour),
			StartTimeMax: time.Now(),
			Filter: &expressionproto.Call{Op: "eq", Args: []*expressionproto.Expression{
				{Term: &expressionproto.Expression_Attr{Attr: &expressionproto.AttributeReference{Key: "a"}}},
				{},
			}},
		},
	})
	require.NoError(t, err)

	_, err = responseStream.Recv()
	require.ErrorContains(t, err, "filter argument is empty")
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
}

// TestFindTracesServiceNameRequired pins the status code for a query this deployment's
// storage cannot serve: the request is well-formed, so it is Unimplemented rather than
// InvalidArgument or the Unknown a bare error would produce (RFC 0013 §3.3).
func TestFindTracesServiceNameRequired(t *testing.T) {
	tsc := newTestServerClient(t)

	responseStream, err := tsc.client.FindTraces(context.Background(), &api_v3.FindTracesRequest{
		Query: &api_v3.TraceQueryParameters{
			StartTimeMin: time.Now().Add(-2 * time.Hour),
			StartTimeMax: time.Now(),
		},
	})
	require.NoError(t, err)

	_, err = responseStream.Recv()
	require.ErrorContains(t, err, "requires a service name")
	assert.Equal(t, codes.Unimplemented, status.Code(err))
}

func TestFindTraceSummariesServiceNameRequired(t *testing.T) {
	tsc := newTestServerClient(t)

	responseStream, err := tsc.client.FindTraceSummaries(context.Background(), &api_v3.FindTraceSummariesRequest{
		Query: &api_v3.TraceQueryParameters{
			StartTimeMin: time.Now().Add(-2 * time.Hour),
			StartTimeMax: time.Now(),
		},
	})
	require.NoError(t, err)

	_, err = responseStream.Recv()
	require.ErrorContains(t, err, "requires a service name")
	assert.Equal(t, codes.Unimplemented, status.Code(err))
}

func TestAsStatusError(t *testing.T) {
	tests := []struct {
		name       string
		err        error
		wantCode   codes.Code
		wantReason string
	}{
		{
			name:       "invalid ordering retains its reason",
			err:        fmt.Errorf("invalid: %w", tracestore.ErrSpanOrderInvalid),
			wantCode:   codes.InvalidArgument,
			wantReason: tracestore.SpanOrderInvalidReason,
		},
		{
			name:       "unsupported ordering is Unimplemented and retains its reason",
			err:        fmt.Errorf("unsupported: %w", tracestore.ErrSpanOrderUnsupported),
			wantCode:   codes.Unimplemented,
			wantReason: tracestore.SpanOrderUnsupportedReason,
		},
		{
			name:       "invalid pagination retains its reason",
			err:        fmt.Errorf("token: %w", tracestore.ErrPaginationInvalid),
			wantCode:   codes.InvalidArgument,
			wantReason: tracestore.PaginationInvalidReason,
		},
		{
			name:     "access denied maps to PermissionDenied",
			err:      fmt.Errorf("acl: denied: %w", queryinterceptor.ErrAccessDenied),
			wantCode: codes.PermissionDenied,
		},
		{
			name:     "malformed query maps to InvalidArgument",
			err:      fmt.Errorf("%w: search depth", tracestore.ErrInvalidQuery),
			wantCode: codes.InvalidArgument,
		},
		{
			name:     "capability the deployment lacks maps to Unimplemented",
			err:      querysvc.ErrServiceNameRequired,
			wantCode: codes.Unimplemented,
		},
		{
			name:       "filter the backend cannot evaluate is Unimplemented and retains its reason",
			err:        fmt.Errorf("%w: level scope", tracestore.ErrFilterUnsupported),
			wantCode:   codes.Unimplemented,
			wantReason: tracestore.FilterUnsupportedReason,
		},
		{
			name:     "generic error passes through",
			err:      errors.New("something broke"),
			wantCode: codes.Unknown,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := asStatusError(tt.err)
			assert.Equal(t, tt.wantCode, status.Code(got))
			details := status.Convert(got).Details()
			if tt.wantReason == "" {
				assert.Empty(t, details)
			} else {
				require.Len(t, details, 1)
				info, ok := details[0].(*errdetails.ErrorInfo)
				require.True(t, ok)
				assert.Equal(t, errorInfoDomain, info.GetDomain())
				assert.Equal(t, tt.wantReason, info.GetReason())
			}
		})
	}
}

func TestFindSpansGRPCOrdering(t *testing.T) {
	for _, supported := range []bool{false, true} {
		t.Run(strconv.FormatBool(supported), func(t *testing.T) {
			tsc := newTestServerClientWithCapabilities(t, tracestore.SearchCapabilities{SpanSearch: true, SpanSorting: supported})
			order := []tracestore.SpanSortOrder{tracestore.OrderBySpanField("duration", tracestore.SortDescending)}
			start, end := time.Now().Add(-time.Hour).UTC(), time.Now().UTC()
			if supported {
				tsc.reader.On("FindSpans", matchContext, tracestore.SpanQueryParams{StartTimeMin: start, StartTimeMax: end, OrderBy: order, Pagination: tracestore.Pagination{PageSize: querysvc.DefaultPageSize}}).Return(iter.Seq2[tracestore.PageChunk[ptrace.Traces], error](func(yield func(tracestore.PageChunk[ptrace.Traces], error) bool) {
					yield(tracestore.PageChunk[ptrace.Traces]{Results: makeTestTrace()}, nil)
				})).Once()
			}
			encoded, err := expressionproto.ToProto(order[0].Expression)
			require.NoError(t, err)
			stream, err := tsc.client.FindSpans(t.Context(), &api_v3.FindSpansRequest{Query: &api_v3.SpanQueryParameters{StartTimeMin: start, StartTimeMax: end, OrderBy: []*api_v3.SpanSortOrder{{Expression: encoded, Direction: "desc"}}}})
			require.NoError(t, err)
			response, err := stream.Recv()
			if supported {
				require.NoError(t, err)
				assert.Equal(t, 1, response.Spans.ToTraces().SpanCount())
			} else {
				st := status.Convert(err)
				assert.Equal(t, codes.Unimplemented, st.Code())
				require.Len(t, st.Details(), 1)
				info, ok := st.Details()[0].(*errdetails.ErrorInfo)
				require.True(t, ok)
				assert.Equal(t, errorInfoDomain, info.GetDomain())
				assert.Equal(t, tracestore.SpanOrderUnsupportedReason, info.GetReason())
				tsc.reader.AssertNotCalled(t, "FindSpans", mock.Anything, mock.Anything)
			}
		})
	}
}

func TestFindSpansGRPCMissingOrderExpression(t *testing.T) {
	tsc := newTestServerClientWithCapabilities(t, tracestore.SearchCapabilities{SpanSearch: true, SpanSorting: true})
	stream, err := tsc.client.FindSpans(t.Context(), &api_v3.FindSpansRequest{Query: &api_v3.SpanQueryParameters{
		OrderBy: []*api_v3.SpanSortOrder{{}},
	}})
	require.NoError(t, err)
	_, err = stream.Recv()
	st := status.Convert(err)
	assert.Equal(t, codes.InvalidArgument, st.Code())
	require.Len(t, st.Details(), 1)
	info, ok := st.Details()[0].(*errdetails.ErrorInfo)
	require.True(t, ok)
	assert.Equal(t, errorInfoDomain, info.GetDomain())
	assert.Equal(t, tracestore.SpanOrderInvalidReason, info.GetReason())
	tsc.reader.AssertNotCalled(t, "FindSpans", mock.Anything, mock.Anything)
}

func TestLargeTraceStream(t *testing.T) {
	for _, method := range []string{"GetTraces", "FindTraces"} {
		for _, raw := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/raw=%t", method, raw), func(t *testing.T) {
				tsc := newTestServerClient(t)
				td := makeTestTrace()
				rs := td.ResourceSpans().At(0)
				rs.SetSchemaUrl("resource")
				ss := rs.ScopeSpans().At(0)
				ss.SetSchemaUrl("scope")
				ss.Scope().SetName("library")
				for i := range 5 {
					if i > 0 {
						ss.Spans().At(0).CopyTo(ss.Spans().AppendEmpty())
					}
					span := ss.Spans().At(i)
					span.SetSpanID([8]byte{byte(i + 1)})
					span.Attributes().PutStr("payload", strings.Repeat("x", 1<<20))
				}
				tsc.reader.On(method, matchContext, mock.Anything).
					Return(iter.Seq2[[]ptrace.Traces, error](func(yield func([]ptrace.Traces, error) bool) {
						yield([]ptrace.Traces{td}, nil)
					})).Once()

				var stream interface {
					Recv() (*jptrace.TracesData, error)
				}
				var err error
				if method == "GetTraces" {
					stream, err = tsc.client.GetTrace(t.Context(), &api_v3.GetTraceRequest{TraceId: "1", RawTraces: raw})
				} else {
					stream, err = tsc.client.FindTraces(t.Context(), &api_v3.FindTracesRequest{
						Query: &api_v3.TraceQueryParameters{ServiceName: "myservice", StartTimeMin: time.Now().Add(-time.Hour), StartTimeMax: time.Now(), RawTraces: raw},
					})
				}
				require.NoError(t, err)
				var ids []byte
				for {
					msg, err := stream.Recv()
					if errors.Is(err, io.EOF) {
						break
					}
					require.NoError(t, err)
					require.LessOrEqual(t, msg.Size(), 4<<20)
					resource := msg.ToTraces().ResourceSpans().At(0)
					assert.Equal(t, "resource", resource.SchemaUrl())
					scope := resource.ScopeSpans().At(0)
					assert.Equal(t, "scope", scope.SchemaUrl())
					assert.Equal(t, "library", scope.Scope().Name())
					for _, span := range scope.Spans().All() {
						ids = append(ids, span.SpanID()[0])
					}
				}
				assert.Equal(t, []byte{1, 2, 3, 4, 5}, ids)
			})
		}
	}
}

func TestTraceChunksAtMessageLimit(t *testing.T) {
	td := makeTestTrace()
	rs := td.ResourceSpans().At(0)
	spans := rs.ScopeSpans().At(0).Spans()
	// Fill a single-span message exactly, keeping the span and scope small
	// enough that their length prefixes use fewer than four bytes.
	var enc ptrace.ProtoMarshaler
	rs.SetSchemaUrl(strings.Repeat("x", maxTraceMessageSize))
	overhead := enc.TracesSize(td) - maxTraceMessageSize
	rs.SetSchemaUrl(rs.SchemaUrl()[:maxTraceMessageSize-overhead])
	require.Equal(t, maxTraceMessageSize, enc.TracesSize(td))
	spans.At(0).CopyTo(spans.AppendEmpty())
	spans.At(1).SetSpanID([8]byte{3})

	var calls int
	err := sendTraceChunks(td, func(msg *jptrace.TracesData) error {
		require.Equal(t, maxTraceMessageSize, msg.Size())
		require.Equal(t, 1, msg.ToTraces().SpanCount())
		got := msg.ToTraces().ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0)
		assert.Equal(t, spans.At(calls).SpanID(), got.SpanID())
		calls++
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, 2, calls)
}

func TestTraceChunkErrors(t *testing.T) {
	td := makeTestTrace()
	spans := td.ResourceSpans().At(0).ScopeSpans().At(0).Spans()
	spans.At(0).SetName(strings.Repeat("x", maxTraceMessageSize))
	calls := 0
	send := func(*jptrace.TracesData) error {
		calls++
		return errors.New("stream closed")
	}
	err := sendTraceChunks(td, send)
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	require.Zero(t, calls)

	spans.At(0).SetName(strings.Repeat("x", maxTraceMessageSize/2))
	spans.At(0).CopyTo(spans.AppendEmpty())
	err = sendTraceChunks(td, send)
	require.Equal(t, codes.Internal, status.Code(err))
	require.ErrorContains(t, err, "stream closed")
	require.Equal(t, 1, calls)
}
