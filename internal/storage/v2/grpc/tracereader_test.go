// Copyright (c) 2025 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"context"
	"errors"
	"iter"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	expression "github.com/jaegertracing/jaeger-idl/query/expression/v1"
	"github.com/jaegertracing/jaeger/internal/jiter"
	"github.com/jaegertracing/jaeger/internal/jptrace"
	"github.com/jaegertracing/jaeger/internal/proto-gen/storage/v2"
	expressionproto "github.com/jaegertracing/jaeger/internal/proto/expression/v1"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	tracestoremocks "github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore/mocks"
)

func flattenPageChunks[T any](seq iter.Seq2[tracestore.PageChunk[[]T], error]) ([]T, error) {
	var results []T
	for chunk, err := range seq {
		if err != nil {
			return nil, err
		}
		results = append(results, chunk.Results...)
	}
	return results, nil
}

// testServer implements the storage.TraceReaderServer interface
// to simulate responses for testing.
type testServer struct {
	storage.UnimplementedTraceReaderServer

	traces        []*jptrace.TracesData
	services      []string
	operations    []*storage.Operation
	traceIDs      []*storage.FoundTraceID
	summaries     []*storage.TraceSummary
	nextPageToken string
	err           error
}

func (ts *testServer) GetTraces(_ *storage.GetTracesRequest, s storage.TraceReader_GetTracesServer) error {
	for _, trace := range ts.traces {
		s.Send(trace)
	}
	return ts.err
}

func (ts *testServer) GetServices(
	context.Context,
	*storage.GetServicesRequest,
) (*storage.GetServicesResponse, error) {
	return &storage.GetServicesResponse{
		Services: ts.services,
	}, ts.err
}

func (ts *testServer) GetOperations(
	context.Context,
	*storage.GetOperationsRequest,
) (*storage.GetOperationsResponse, error) {
	return &storage.GetOperationsResponse{
		Operations: ts.operations,
	}, ts.err
}

func (ts *testServer) FindTraces(
	_ *storage.FindTracesRequest,
	s storage.TraceReader_FindTracesServer,
) error {
	for _, trace := range ts.traces {
		s.Send(trace)
	}
	return ts.err
}

func (ts *testServer) FindTraceIDs(
	context.Context,
	*storage.FindTraceIDsRequest,
) (*storage.FindTraceIDsResponse, error) {
	return &storage.FindTraceIDsResponse{
		TraceIds:      ts.traceIDs,
		NextPageToken: ts.nextPageToken,
	}, ts.err
}

func (ts *testServer) FindTraceSummaries(
	_ *storage.FindTraceSummariesRequest,
	s storage.TraceReader_FindTraceSummariesServer,
) error {
	if ts.err != nil {
		return ts.err
	}
	if len(ts.summaries) > 0 {
		return s.Send(&storage.FindTraceSummariesResponse{
			Summaries:     ts.summaries,
			NextPageToken: ts.nextPageToken,
		})
	}
	return nil
}

func startTestServer(t *testing.T, testServer *testServer) *grpc.ClientConn {
	listener, err := net.Listen("tcp", ":0")
	require.NoError(t, err)

	server := grpc.NewServer()
	storage.RegisterTraceReaderServer(server, testServer)

	return startServer(t, server, listener)
}

func startServer(t *testing.T, server *grpc.Server, listener net.Listener) *grpc.ClientConn {
	go func() {
		server.Serve(listener)
	}()

	conn, err := grpc.NewClient(
		listener.Addr().String(),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)

	t.Cleanup(
		func() {
			conn.Close()
			server.Stop()
			listener.Close()
		},
	)

	return conn
}

func makeTestTrace() ptrace.Traces {
	trace := ptrace.NewTraces()
	resources := trace.ResourceSpans().AppendEmpty()
	scopes := resources.ScopeSpans().AppendEmpty()

	spanA := scopes.Spans().AppendEmpty()
	spanA.SetName("foobar")
	spanA.SetTraceID(pcommon.TraceID([16]byte{1}))
	spanA.SetSpanID(pcommon.SpanID([8]byte{2}))
	spanA.SetKind(ptrace.SpanKindServer)
	spanA.Status().SetCode(ptrace.StatusCodeError)

	return trace
}

func TestTraceReader_GetTraces(t *testing.T) {
	tests := []struct {
		name           string
		testServer     *testServer
		traces         []*jptrace.TracesData
		expectedTraces []ptrace.Traces
		expectedError  string
	}{
		{
			name: "single trace",
			testServer: &testServer{
				traces: func() []*jptrace.TracesData {
					trace := makeTestTrace()
					traces := []*jptrace.TracesData{(*jptrace.TracesData)(&trace)}
					return traces
				}(),
			},
			expectedTraces: []ptrace.Traces{makeTestTrace()},
		},
		{
			name: "multiple traces",
			testServer: &testServer{
				traces: func() []*jptrace.TracesData {
					traceA := makeTestTrace()
					traceB := makeTestTrace()
					traces := []*jptrace.TracesData{
						(*jptrace.TracesData)(&traceA),
						(*jptrace.TracesData)(&traceB),
					}
					return traces
				}(),
			},
			expectedTraces: []ptrace.Traces{makeTestTrace(), makeTestTrace()},
		},
		{
			name: "error",
			testServer: &testServer{
				traces: func() []*jptrace.TracesData {
					trace := ptrace.NewTraces()
					traces := []*jptrace.TracesData{(*jptrace.TracesData)(&trace)}
					return traces
				}(),
				err: assert.AnError,
			},
			expectedError: "received error from grpc stream",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			conn := startTestServer(t, test.testServer)

			reader := NewTraceReader(conn)
			getTracesIter := reader.GetTraces(context.Background(), tracestore.GetTraceParams{})
			traces, err := jiter.FlattenWithErrors(getTracesIter)

			if test.expectedError != "" {
				require.ErrorContains(t, err, test.expectedError)
			} else {
				require.NoError(t, err)
				require.Equal(t, test.expectedTraces, traces)
			}
		})
	}
}

func TestTraceReader_GetTraces_YieldStopsIteration(t *testing.T) {
	traceA := makeTestTrace()
	traceB := makeTestTrace()
	testServer := &testServer{
		traces: []*jptrace.TracesData{
			(*jptrace.TracesData)(&traceA),
			(*jptrace.TracesData)(&traceB),
		},
	}

	conn := startTestServer(t, testServer)
	reader := NewTraceReader(conn)

	getTracesIter := reader.GetTraces(context.Background(), tracestore.GetTraceParams{})
	var gotTraces []ptrace.Traces
	getTracesIter(func(traces []ptrace.Traces, _ error) bool {
		gotTraces = append(gotTraces, traces...)
		return false
	})

	require.Len(t, gotTraces, 1)
}

func TestTraceReader_GetTraces_GRPCClientError(t *testing.T) {
	conn, err := grpc.NewClient(
		":0",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	) // create client without a started server
	require.NoError(t, err)
	t.Cleanup(func() {
		conn.Close()
	})
	reader := NewTraceReader(conn)
	getTracesIter := reader.GetTraces(context.Background(), tracestore.GetTraceParams{})
	_, err = jiter.FlattenWithErrors(getTracesIter)
	require.ErrorContains(t, err, "failed to execute GetTraces")
}

func TestTraceReader_GetServices(t *testing.T) {
	tests := []struct {
		name             string
		testServer       *testServer
		expectedServices []string
		expectedError    string
	}{
		{
			name: "success",
			testServer: &testServer{
				services: []string{"service-a", "service-b"},
			},
			expectedServices: []string{"service-a", "service-b"},
		},
		{
			name: "error",
			testServer: &testServer{
				err: assert.AnError,
			},
			expectedError: "failed to execute GetServices",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			conn := startTestServer(t, test.testServer)

			reader := NewTraceReader(conn)
			services, err := reader.GetServices(context.Background())

			if test.expectedError != "" {
				require.ErrorContains(t, err, test.expectedError)
			} else {
				require.Equal(t, test.expectedServices, services)
			}
		})
	}
}

func TestTraceReader_GetOperations(t *testing.T) {
	tests := []struct {
		name          string
		testServer    *testServer
		expectedOps   []tracestore.Operation
		expectedError string
	}{
		{
			name: "success",
			testServer: &testServer{
				operations: []*storage.Operation{
					{Name: "operation-a", SpanKind: "kind"},
					{Name: "operation-b", SpanKind: "kind"},
				},
			},
			expectedOps: []tracestore.Operation{
				{Name: "operation-a", SpanKind: "kind"},
				{Name: "operation-b", SpanKind: "kind"},
			},
		},
		{
			name: "error",
			testServer: &testServer{
				err: assert.AnError,
			},
			expectedError: "failed to execute GetOperations",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			conn := startTestServer(t, test.testServer)

			reader := NewTraceReader(conn)
			ops, err := reader.GetOperations(context.Background(), tracestore.OperationQueryParams{
				ServiceName: "service-a",
				SpanKind:    "kind",
			})

			if test.expectedError != "" {
				require.ErrorContains(t, err, test.expectedError)
			} else {
				require.Equal(t, test.expectedOps, ops)
			}
		})
	}
}

func TestTraceReader_FindTraces(t *testing.T) {
	queryParams := tracestore.TraceQueryParams{
		ServiceName:   "service-a",
		OperationName: "operation-a",
		Attributes:    pcommon.NewMap(),
	}
	tests := []struct {
		name           string
		testServer     *testServer
		traces         []*jptrace.TracesData
		expectedTraces []ptrace.Traces
		expectedError  string
	}{
		{
			name: "single trace",
			testServer: &testServer{
				traces: func() []*jptrace.TracesData {
					trace := makeTestTrace()
					traces := []*jptrace.TracesData{(*jptrace.TracesData)(&trace)}
					return traces
				}(),
			},
			expectedTraces: []ptrace.Traces{makeTestTrace()},
		},
		{
			name: "multiple traces",
			testServer: &testServer{
				traces: func() []*jptrace.TracesData {
					traceA := makeTestTrace()
					traceB := makeTestTrace()
					traces := []*jptrace.TracesData{
						(*jptrace.TracesData)(&traceA),
						(*jptrace.TracesData)(&traceB),
					}
					return traces
				}(),
			},
			expectedTraces: []ptrace.Traces{makeTestTrace(), makeTestTrace()},
		},
		{
			name: "error",
			testServer: &testServer{
				traces: func() []*jptrace.TracesData {
					trace := ptrace.NewTraces()
					traces := []*jptrace.TracesData{(*jptrace.TracesData)(&trace)}
					return traces
				}(),
				err: assert.AnError,
			},
			expectedError: "received error from grpc stream",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			conn := startTestServer(t, test.testServer)

			reader := NewTraceReader(conn)
			getTracesIter := reader.FindTraces(context.Background(), queryParams)
			traces, err := jiter.FlattenWithErrors(getTracesIter)

			if test.expectedError != "" {
				require.ErrorContains(t, err, test.expectedError)
			} else {
				require.NoError(t, err)
				require.Equal(t, test.expectedTraces, traces)
			}
		})
	}
}

func TestTraceReader_FindTraces_YieldStopsIteration(t *testing.T) {
	queryParams := tracestore.TraceQueryParams{
		ServiceName:   "service-a",
		OperationName: "operation-a",
		Attributes:    pcommon.NewMap(),
	}
	traceA := makeTestTrace()
	traceB := makeTestTrace()
	testServer := &testServer{
		traces: []*jptrace.TracesData{
			(*jptrace.TracesData)(&traceA),
			(*jptrace.TracesData)(&traceB),
		},
	}

	conn := startTestServer(t, testServer)
	reader := NewTraceReader(conn)

	getTracesIter := reader.FindTraces(context.Background(), queryParams)
	var gotTraces []ptrace.Traces
	getTracesIter(func(traces []ptrace.Traces, _ error) bool {
		gotTraces = append(gotTraces, traces...)
		return false
	})

	require.Len(t, gotTraces, 1)
}

func TestTraceReader_FindTraces_GRPCClientError(t *testing.T) {
	queryParams := tracestore.TraceQueryParams{
		ServiceName:   "service-a",
		OperationName: "operation-a",
		Attributes:    pcommon.NewMap(),
	}
	conn, err := grpc.NewClient(
		":0",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	) // create client without a started server
	require.NoError(t, err)
	t.Cleanup(func() {
		conn.Close()
	})
	reader := NewTraceReader(conn)
	getTracesIter := reader.FindTraces(context.Background(), queryParams)
	_, err = jiter.FlattenWithErrors(getTracesIter)
	require.ErrorContains(t, err, "failed to execute FindTraces")
}

func TestTraceReader_FindTraceIDs(t *testing.T) {
	queryParams := tracestore.TraceQueryParams{
		ServiceName:   "service-a",
		OperationName: "operation-a",
		Attributes:    pcommon.NewMap(),
	}
	now := time.Now().UTC()
	tests := []struct {
		name          string
		testServer    *testServer
		queryParams   tracestore.TraceQueryParams
		expectedIDs   []tracestore.FoundTraceID
		expectedError string
	}{
		{
			name: "success",
			testServer: &testServer{
				nextPageToken: "next-page",
				traceIDs: []*storage.FoundTraceID{
					{
						TraceId: []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16},
						Start:   now,
						End:     now.Add(1 * time.Second),
					},
					{
						TraceId: []byte{2, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16},
						Start:   now,
						End:     now.Add(1 * time.Minute),
					},
				},
			},
			queryParams: queryParams,
			expectedIDs: []tracestore.FoundTraceID{
				{
					TraceID: pcommon.TraceID([16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}),
					Start:   now,
					End:     now.Add(1 * time.Second),
				},
				{
					TraceID: pcommon.TraceID([16]byte{2, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}),
					Start:   now,
					End:     now.Add(1 * time.Minute),
				},
			},
		},
		{
			name: "trace ID with less than 16 bytes",
			testServer: &testServer{
				traceIDs: []*storage.FoundTraceID{
					{
						TraceId: []byte{1, 2, 3, 4, 5, 6, 7, 8},
						Start:   now,
						End:     now.Add(1 * time.Second),
					},
				},
			},
			queryParams: queryParams,
			expectedIDs: []tracestore.FoundTraceID{
				{
					TraceID: pcommon.TraceID([16]byte{0, 0, 0, 0, 0, 0, 0, 0, 1, 2, 3, 4, 5, 6, 7, 8}),
					Start:   now,
					End:     now.Add(1 * time.Second),
				},
			},
		},
		{
			name: "trace ID with more than 16 bytes",
			testServer: &testServer{
				traceIDs: []*storage.FoundTraceID{
					{
						TraceId: []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17},
						Start:   now,
						End:     now.Add(1 * time.Second),
					},
				},
			},
			queryParams: queryParams,
			expectedIDs: []tracestore.FoundTraceID{
				{
					TraceID: pcommon.TraceID([16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}),
					Start:   now,
					End:     now.Add(1 * time.Second),
				},
			},
		},
		{
			name: "error",
			testServer: &testServer{
				err: assert.AnError,
			},
			queryParams:   queryParams,
			expectedError: "failed to execute FindTraceIDs",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			conn := startTestServer(t, test.testServer)

			reader := NewTraceReader(conn)

			chunks, err := jiter.CollectWithErrors(reader.FindTraceIDs(context.Background(), test.queryParams))

			if test.expectedError != "" {
				require.ErrorContains(t, err, test.expectedError)
			} else {
				require.NoError(t, err)
				require.Len(t, chunks, 1)
				require.Equal(t, test.expectedIDs, chunks[0].Results)
				if test.name == "success" {
					assert.Equal(t, tracestore.PageToken("next-page"), chunks[0].NextPageToken)
				}
			}
		})
	}
}

// TestTraceReader_InvalidArgumentBecomesPaginationInvalid pins the client half of the wire
// mapping (RFC 0014 §6): an InvalidArgument status marked with the pagination reason is
// ErrPaginationInvalid again, and an InvalidArgument without the reason, which the server gives
// a malformed filter, is left alone.
func TestTraceReader_InvalidArgumentBecomesPaginationInvalid(t *testing.T) {
	query := tracestore.TraceQueryParams{
		Attributes: pcommon.NewMap(),
		Pagination: &tracestore.Pagination{PageSize: 10, PageToken: "stale"},
	}
	marked, err := status.New(codes.InvalidArgument, "page token does not match the query").
		WithDetails(&errdetails.ErrorInfo{Reason: tracestore.PaginationInvalidReason, Domain: errorInfoDomain})
	require.NoError(t, err)
	unmarked := status.Error(codes.InvalidArgument, "filter is malformed")

	for name, find := range map[string]func(*TraceReader) error{
		"FindTraceIDs": func(reader *TraceReader) error {
			_, err := jiter.CollectWithErrors(reader.FindTraceIDs(context.Background(), query))
			return err
		},
		"FindTraceSummaries": func(reader *TraceReader) error {
			_, err := jiter.CollectWithErrors(reader.FindTraceSummaries(context.Background(), query))
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			err := find(NewTraceReader(startTestServer(t, &testServer{err: marked.Err()})))
			require.ErrorIs(t, err, tracestore.ErrPaginationInvalid)
			require.ErrorContains(t, err, "page token does not match the query")

			err = find(NewTraceReader(startTestServer(t, &testServer{err: unmarked})))
			require.NotErrorIs(t, err, tracestore.ErrPaginationInvalid)
			require.Equal(t, codes.InvalidArgument, status.Code(err))
		})
	}
}

func TestConvertMapToKeyValueList(t *testing.T) {
	tests := []struct {
		name          string
		attributes    pcommon.Map
		expected      []*storage.KeyValue
		expectedError string
	}{
		{
			name:       "empty map",
			attributes: pcommon.NewMap(),
			expected:   []*storage.KeyValue{},
		},
		{
			name: "empty value",
			attributes: func() pcommon.Map {
				m := pcommon.NewMap()
				m.PutEmpty("key1")
				return m
			}(),
			expectedError: `key "key1": Empty value has no wire form`,
		},
		{
			name: "empty value in slice",
			attributes: func() pcommon.Map {
				m := pcommon.NewMap()
				arr := m.PutEmptySlice("key1")
				arr.AppendEmpty().SetStr("value1")
				arr.AppendEmpty()
				return m
			}(),
			expectedError: `key "key1": index 1: Empty value has no wire form`,
		},
		{
			name: "empty value in map",
			attributes: func() pcommon.Map {
				m := pcommon.NewMap()
				nested := m.PutEmptyMap("key1")
				nested.PutStr("nestedKey", "nestedValue")
				nested.PutEmpty("emptyKey")
				return m
			}(),
			expectedError: `key "key1": key "emptyKey": Empty value has no wire form`,
		},
		{
			name: "empty value in slice in map",
			attributes: func() pcommon.Map {
				m := pcommon.NewMap()
				arr := m.PutEmptyMap("key1").PutEmptySlice("key2")
				arr.AppendEmpty().SetInt(42)
				arr.AppendEmpty().SetEmptySlice().AppendEmpty()
				return m
			}(),
			expectedError: `key "key1": key "key2": index 1: index 0: Empty value has no wire form`,
		},
		{
			name: "primitive types",
			attributes: func() pcommon.Map {
				m := pcommon.NewMap()
				m.PutStr("key1", "value1")
				m.PutInt("key2", 42)
				m.PutDouble("key3", 3.14)
				m.PutBool("key4", true)
				m.PutEmptyBytes("key5").Append(1, 2)
				return m
			}(),
			expected: []*storage.KeyValue{
				{
					Key: "key1",
					Value: &storage.AnyValue{
						Value: &storage.AnyValue_StringValue{
							StringValue: "value1",
						},
					},
				},
				{
					Key: "key2",
					Value: &storage.AnyValue{
						Value: &storage.AnyValue_IntValue{
							IntValue: 42,
						},
					},
				},
				{
					Key: "key3",
					Value: &storage.AnyValue{
						Value: &storage.AnyValue_DoubleValue{
							DoubleValue: 3.14,
						},
					},
				},
				{
					Key: "key4",
					Value: &storage.AnyValue{
						Value: &storage.AnyValue_BoolValue{
							BoolValue: true,
						},
					},
				},
				{
					Key: "key5",
					Value: &storage.AnyValue{
						Value: &storage.AnyValue_BytesValue{
							BytesValue: []byte{1, 2},
						},
					},
				},
			},
		},
		{
			name: "empty bytes",
			attributes: func() pcommon.Map {
				m := pcommon.NewMap()
				m.PutEmptyBytes("key1")
				return m
			}(),
			expected: []*storage.KeyValue{
				{
					Key: "key1",
					Value: &storage.AnyValue{
						Value: &storage.AnyValue_BytesValue{
							BytesValue: []byte{},
						},
					},
				},
			},
		},
		{
			name: "nested map",
			attributes: func() pcommon.Map {
				m := pcommon.NewMap()
				nested := pcommon.NewMap()
				nested.PutStr("nestedKey", "nestedValue")
				nested.CopyTo(m.PutEmptyMap("key1"))
				return m
			}(),
			expected: []*storage.KeyValue{
				{
					Key: "key1",
					Value: &storage.AnyValue{
						Value: &storage.AnyValue_KvlistValue{
							KvlistValue: &storage.KeyValueList{
								Values: []*storage.KeyValue{
									{
										Key: "nestedKey",
										Value: &storage.AnyValue{
											Value: &storage.AnyValue_StringValue{
												StringValue: "nestedValue",
											},
										},
									},
								},
							},
						},
					},
				},
			},
		},
		{
			name: "array attribute",
			attributes: func() pcommon.Map {
				m := pcommon.NewMap()
				arr := pcommon.NewValueSlice()
				arr.Slice().AppendEmpty().SetStr("value1")
				arr.Slice().AppendEmpty().SetInt(42)
				arr.Slice().CopyTo(m.PutEmptySlice("key1"))
				return m
			}(),
			expected: []*storage.KeyValue{
				{
					Key: "key1",
					Value: &storage.AnyValue{
						Value: &storage.AnyValue_ArrayValue{
							ArrayValue: &storage.ArrayValue{
								Values: []*storage.AnyValue{
									{
										Value: &storage.AnyValue_StringValue{
											StringValue: "value1",
										},
									},
									{
										Value: &storage.AnyValue_IntValue{
											IntValue: 42,
										},
									},
								},
							},
						},
					},
				},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result, err := convertMapToKeyValueList(test.attributes)
			if test.expectedError != "" {
				require.EqualError(t, err, test.expectedError)
				require.Nil(t, result)
			} else {
				require.NoError(t, err)
				require.Equal(t, test.expected, result)
			}
		})
	}
}

func TestTraceReader_FindTraceSummaries_Success(t *testing.T) {
	minStart := time.Unix(1000, 0).UTC()
	maxEnd := time.Unix(1001, 0).UTC()
	wantSummaries := []*storage.TraceSummary{
		{
			TraceId:              []byte{1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0},
			RootServiceName:      "frontend",
			RootOperationName:    "HTTP GET /",
			MinStartTimeUnixNano: uint64(minStart.UnixNano()),
			MaxEndTimeUnixNano:   uint64(maxEnd.UnixNano()),
			SpanCount:            3,
			ErrorSpanCount:       1,
			Services: []*storage.ServiceSummary{
				{Name: "frontend", SpanCount: 2, ErrorSpanCount: 1},
			},
		},
		{
			TraceId:              []byte{1, 2, 3, 4, 5, 6, 7, 8},
			RootServiceName:      "backend",
			RootOperationName:    "HTTP POST /data",
			MinStartTimeUnixNano: uint64(minStart.UnixNano()),
			MaxEndTimeUnixNano:   uint64(maxEnd.UnixNano()),
			SpanCount:            2,
			ErrorSpanCount:       0,
			Services: []*storage.ServiceSummary{
				{Name: "backend", SpanCount: 2, ErrorSpanCount: 0},
			},
		},
	}
	ts := &testServer{summaries: wantSummaries, nextPageToken: "next-page"}
	conn := startTestServer(t, ts)
	reader := NewTraceReader(conn)

	var got []tracestore.TraceSummary
	for chunk, err := range reader.FindTraceSummaries(context.Background(), tracestore.TraceQueryParams{
		Attributes: pcommon.NewMap(),
	}) {
		require.NoError(t, err)
		assert.Equal(t, tracestore.PageToken("next-page"), chunk.NextPageToken)
		got = append(got, chunk.Results...)
	}
	require.Len(t, got, 2)
	assert.Equal(t, pcommon.TraceID([16]byte{1}), got[0].TraceID)
	assert.Equal(t, "frontend", got[0].RootServiceName)
	assert.Equal(t, "HTTP GET /", got[0].RootOperationName)
	assert.Equal(t, minStart, got[0].MinStartTime)
	assert.Equal(t, maxEnd, got[0].MaxEndTime)
	assert.Equal(t, 3, got[0].SpanCount)
	assert.Equal(t, 1, got[0].ErrorSpanCount)
	require.Len(t, got[0].Services, 1)
	assert.Equal(t, "frontend", got[0].Services[0].Name)

	assert.Equal(t, pcommon.TraceID([16]byte{0, 0, 0, 0, 0, 0, 0, 0, 1, 2, 3, 4, 5, 6, 7, 8}), got[1].TraceID)
	assert.Equal(t, "backend", got[1].RootServiceName)
	assert.Equal(t, "HTTP POST /data", got[1].RootOperationName)
}

func TestTraceIDFromBytes(t *testing.T) {
	tests := []struct {
		name     string
		input    []byte
		expected pcommon.TraceID
	}{
		{
			name:     "empty",
			input:    []byte{},
			expected: pcommon.TraceID{},
		},
		{
			name:     "8 bytes (placed in low 64-bit half)",
			input:    []byte{1, 2, 3, 4, 5, 6, 7, 8},
			expected: pcommon.TraceID([16]byte{0, 0, 0, 0, 0, 0, 0, 0, 1, 2, 3, 4, 5, 6, 7, 8}),
		},
		{
			name:     "16 bytes",
			input:    []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16},
			expected: pcommon.TraceID([16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}),
		},
		{
			name:     "other length (preserves copy semantics)",
			input:    []byte{1, 2, 3},
			expected: pcommon.TraceID([16]byte{1, 2, 3}),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := traceIDFromBytes(tt.input)
			assert.Equal(t, tt.expected, got)
		})
	}
}

func TestTraceReader_FindTraceSummaries_GRPCClientError(t *testing.T) {
	conn, err := grpc.NewClient(":0", grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() })
	reader := NewTraceReader(conn)

	_, err = jiter.CollectWithErrors(reader.FindTraceSummaries(context.Background(), tracestore.TraceQueryParams{
		Attributes: pcommon.NewMap(),
	}))
	require.ErrorContains(t, err, "failed to execute FindTraceSummaries")
}

func TestTraceReader_FindTraceSummaries_YieldStopsIteration(t *testing.T) {
	ts := &testServer{summaries: []*storage.TraceSummary{{TraceId: []byte{1}}}}
	conn := startTestServer(t, ts)
	reader := NewTraceReader(conn)

	var count int
	for _, err := range reader.FindTraceSummaries(context.Background(), tracestore.TraceQueryParams{
		Attributes: pcommon.NewMap(),
	}) {
		require.NoError(t, err)
		count++
		break // stop after first batch
	}
	assert.Equal(t, 1, count)
}

func TestTraceReader_FindTraceSummaries_StreamError(t *testing.T) {
	ts := &testServer{err: assert.AnError}
	conn := startTestServer(t, ts)
	reader := NewTraceReader(conn)

	_, err := jiter.CollectWithErrors(reader.FindTraceSummaries(context.Background(), tracestore.TraceQueryParams{
		Attributes: pcommon.NewMap(),
	}))
	require.ErrorContains(t, err, "received error from grpc stream")
}

// unimplementedServer is a gRPC server that returns Unimplemented for
// FindTraceSummaries (all other methods use the default Unimplemented stubs too).
type unimplementedServer struct {
	storage.UnimplementedTraceReaderServer
}

func TestTraceReader_FindTraceSummaries_Unimplemented(t *testing.T) {
	listener, netErr := net.Listen("tcp", ":0")
	require.NoError(t, netErr)
	server := grpc.NewServer()
	storage.RegisterTraceReaderServer(server, &unimplementedServer{})
	conn := startServer(t, server, listener)
	reader := NewTraceReader(conn)

	_, err := jiter.CollectWithErrors(reader.FindTraceSummaries(context.Background(), tracestore.TraceQueryParams{
		Attributes: pcommon.NewMap(),
	}))
	require.ErrorIs(t, err, errors.ErrUnsupported)
}

// capabilitiesServer serves the Capabilities service with a configured answer.
type capabilitiesServer struct {
	storage.UnimplementedCapabilitiesServer
	resp *storage.GetCapabilitiesResponse
	err  error
}

func (cs *capabilitiesServer) GetCapabilities(
	context.Context,
	*storage.GetCapabilitiesRequest,
) (*storage.GetCapabilitiesResponse, error) {
	return cs.resp, cs.err
}

// TestTraceReader_SearchCapabilities covers what the reader makes of each answer a remote
// backend can give, including the UNIMPLEMENTED case that keeps older backends working.
func TestTraceReader_SearchCapabilities(t *testing.T) {
	tests := []struct {
		name         string
		register     func(*grpc.Server)
		expected     tracestore.SearchCapabilities
		expectErrIs  error
		expectErrMsg string
	}{
		{
			name: "backend reports the capability",
			register: func(srv *grpc.Server) {
				storage.RegisterCapabilitiesServer(srv, &capabilitiesServer{
					resp: &storage.GetCapabilitiesResponse{
						Search: &storage.SearchCapabilities{WithoutServiceName: true},
					},
				})
			},
			expected: tracestore.SearchCapabilities{WithoutServiceName: true},
		},
		{
			name: "backend reports every capability",
			register: func(srv *grpc.Server) {
				storage.RegisterCapabilitiesServer(srv, &capabilitiesServer{
					resp: &storage.GetCapabilitiesResponse{
						Search: &storage.SearchCapabilities{
							WithoutServiceName:  true,
							SameSpanConjunction: true,
							Filter: &storage.FilterCapabilities{
								Levels:    []string{"span", "resource"},
								Operators: []string{"and", "eq", "regex"},
							},
							Paginated: true,
						},
					},
				})
			},
			expected: tracestore.SearchCapabilities{
				WithoutServiceName:  true,
				SameSpanConjunction: true,
				Filter: &tracestore.FilterCapabilities{
					Levels:    []expression.Level{expression.LevelSpan, expression.LevelResource},
					Operators: []expression.Operator{expression.OpAnd, expression.OpEq, expression.OpRegex},
				},
				Paginated: true,
			},
		},
		{
			name: "backend reports its absence",
			register: func(srv *grpc.Server) {
				storage.RegisterCapabilitiesServer(srv, &capabilitiesServer{
					resp: &storage.GetCapabilitiesResponse{Search: &storage.SearchCapabilities{}},
				})
			},
			expected: tracestore.SearchCapabilities{},
		},
		{
			name: "backend answers without a search group",
			register: func(srv *grpc.Server) {
				storage.RegisterCapabilitiesServer(srv, &capabilitiesServer{
					resp: &storage.GetCapabilitiesResponse{},
				})
			},
			expected: tracestore.SearchCapabilities{},
		},
		{
			name:        "backend does not serve the service",
			register:    func(*grpc.Server) {},
			expectErrIs: errors.ErrUnsupported,
		},
		{
			name: "backend serves it but does not override the method",
			register: func(srv *grpc.Server) {
				storage.RegisterCapabilitiesServer(srv, &storage.UnimplementedCapabilitiesServer{})
			},
			expectErrIs: errors.ErrUnsupported,
		},
		{
			// Not UNIMPLEMENTED, so a real error: reporting it as ErrUnsupported would let a
			// broken backend look like an old one.
			name: "backend fails for another reason",
			register: func(srv *grpc.Server) {
				storage.RegisterCapabilitiesServer(srv, &capabilitiesServer{
					err: status.Error(codes.Internal, "boom"),
				})
			},
			expectErrMsg: "boom",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			listener, netErr := net.Listen("tcp", ":0")
			require.NoError(t, netErr)
			server := grpc.NewServer()
			storage.RegisterTraceReaderServer(server, &testServer{})
			test.register(server)
			reader := NewTraceReader(startServer(t, server, listener))

			caps, err := reader.SearchCapabilities(context.Background())

			switch {
			case test.expectErrIs != nil:
				require.ErrorIs(t, err, test.expectErrIs)
			case test.expectErrMsg != "":
				require.ErrorContains(t, err, test.expectErrMsg)
				require.NotErrorIs(t, err, errors.ErrUnsupported)
			default:
				require.NoError(t, err)
				assert.Equal(t, test.expected, caps)
			}
		})
	}
}

// TestTraceReader_RefusesUnencodableFilter covers what each search method does with a filter that
// has no wire form. The query is never sent, because a receiver reading a truncated filter would
// answer a different question than the one asked.
func TestTraceReader_RefusesUnencodableFilter(t *testing.T) {
	params := tracestore.TraceQueryParams{
		ServiceName: "service-a",
		Attributes:  pcommon.NewMap(),
		// A comparison missing an operand is a tree Predicate cannot build and ToProto has no
		// wire form for, which is how a filter that was never finalized shows up here.
		Filter: &expression.Call{
			Op:   expression.OpEq,
			Args: []expression.Expression{nil, nil},
		},
	}
	conn, err := grpc.NewClient(":0", grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() {
		conn.Close()
	})
	reader := NewTraceReader(conn)

	tests := []struct {
		name string
		call func() error
	}{
		{
			name: "FindTraces",
			call: func() error {
				_, err := jiter.FlattenWithErrors(reader.FindTraces(context.Background(), params))
				return err
			},
		},
		{
			name: "FindTraceIDs",
			call: func() error {
				_, err := flattenPageChunks(reader.FindTraceIDs(context.Background(), params))
				return err
			},
		},
		{
			name: "FindTraceSummaries",
			call: func() error {
				_, err := flattenPageChunks(reader.FindTraceSummaries(context.Background(), params))
				return err
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := test.call()
			// The reader holds a client to a server that was never started, so a query that did go
			// out would fail with the call's own message instead of this one.
			require.ErrorIs(t, err, expressionproto.ErrTermNotEncodable)
			assert.ErrorContains(t, err, "cannot send the query filter")
		})
	}
}

func TestToProtoQueryParameters_SearchDepth(t *testing.T) {
	t.Run("zero and max encode as-is", func(t *testing.T) {
		for _, depth := range []uint32{0, 1, tracestore.MaxSearchDepth} {
			got, err := toProtoQueryParameters(tracestore.TraceQueryParams{
				Attributes:  pcommon.NewMap(),
				SearchDepth: depth,
			})
			require.NoError(t, err)
			assert.Equal(t, int32(depth), got.GetSearchDepth())
		}
	})

	t.Run("above max is refused", func(t *testing.T) {
		for _, depth := range []uint32{tracestore.MaxSearchDepth + 1} {
			_, err := toProtoQueryParameters(tracestore.TraceQueryParams{
				Attributes:  pcommon.NewMap(),
				SearchDepth: depth,
			})
			require.Error(t, err)
			assert.ErrorContains(t, err, "SearchDepth must be in [0,")
		}
	})
}

func TestToProtoQueryParameters_EmptyAttribute(t *testing.T) {
	t.Run("top level", func(t *testing.T) {
		attrs := pcommon.NewMap()
		attrs.PutEmpty("key1")
		q, err := toProtoQueryParameters(tracestore.TraceQueryParams{Attributes: attrs})
		require.EqualError(t, err, `cannot send the query attributes: key "key1": Empty value has no wire form`)
		require.Nil(t, q)
	})
	t.Run("in slice", func(t *testing.T) {
		attrs := pcommon.NewMap()
		attrs.PutEmptySlice("key1").AppendEmpty()
		q, err := toProtoQueryParameters(tracestore.TraceQueryParams{Attributes: attrs})
		require.EqualError(t, err, `cannot send the query attributes: key "key1": index 0: Empty value has no wire form`)
		require.Nil(t, q)
	})
	t.Run("empty bytes keep their oneof on the wire", func(t *testing.T) {
		attrs := pcommon.NewMap()
		attrs.PutEmptyBytes("key1")
		q, err := toProtoQueryParameters(tracestore.TraceQueryParams{Attributes: attrs})
		require.NoError(t, err)
		data, err := q.Marshal()
		require.NoError(t, err)
		decoded := &storage.TraceQueryParameters{}
		require.NoError(t, decoded.Unmarshal(data))
		got := decoded.GetAttributes()[0].GetValue().GetBytesValue()
		require.NotNil(t, got)
		require.Empty(t, got)
	})
}

func spanOrder() []tracestore.SpanSortOrder {
	return []tracestore.SpanSortOrder{
		tracestore.OrderBySpanField("duration", tracestore.SortDescending),
		tracestore.OrderBySpanField("traceID", tracestore.SortAscending),
	}
}

func spanRemote(t *testing.T, reader tracestore.Reader) *TraceReader {
	t.Helper()
	server := grpc.NewServer()
	handler := NewHandler(reader, nil, nil)
	storage.RegisterTraceReaderServer(server, handler)
	storage.RegisterCapabilitiesServer(server, handler)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	return NewTraceReader(startServer(t, server, listener))
}

func TestSpanRemoteRoundTrip(t *testing.T) {
	for _, ordered := range []bool{false, true} {
		t.Run(map[bool]string{false: "default", true: "ordered"}[ordered], func(t *testing.T) {
			reader := new(tracestoremocks.Reader)
			caps := tracestore.SearchCapabilities{SpanSearch: true, SpanSorting: true, Paginated: true}
			reader.On("SearchCapabilities", mock.Anything).Return(caps, nil)
			query := tracestore.SpanQueryParams{Pagination: tracestore.Pagination{PageSize: 2, PageToken: "cursor"}}
			if ordered {
				query.OrderBy = spanOrder()
			}
			chunks := []tracestore.PageChunk[ptrace.Traces]{{Results: makeTestTrace()}, {Results: ptrace.NewTraces(), NextPageToken: "next"}}
			reader.On("FindSpans", mock.Anything, query).Return(spanSequence(chunks, nil)).Once()
			remote := spanRemote(t, reader)
			gotCaps, err := remote.SearchCapabilities(t.Context())
			require.NoError(t, err)
			assert.Equal(t, caps, gotCaps)
			got, err := jiter.CollectWithErrors(remote.FindSpans(t.Context(), query))
			require.NoError(t, err)
			assert.Equal(t, chunks, got)
			reader.AssertExpectations(t)
		})
	}
}

func TestTraceReader_FindSpans_Unimplemented(t *testing.T) {
	remote := NewTraceReader(startTestServer(t, &testServer{}))
	_, err := jiter.CollectWithErrors(remote.FindSpans(t.Context(), tracestore.SpanQueryParams{OrderBy: spanOrder()}))
	require.ErrorIs(t, err, errors.ErrUnsupported)
	_, err = jiter.CollectWithErrors(remote.FindSpans(t.Context(), tracestore.SpanQueryParams{}))
	require.ErrorIs(t, err, errors.ErrUnsupported)
}

func TestSpanRemoteErrors(t *testing.T) {
	for _, backendErr := range []error{errors.ErrUnsupported, tracestore.ErrFilterInvalid, tracestore.ErrFilterUnsupported, tracestore.ErrPaginationInvalid, tracestore.ErrPaginationUnsupported, tracestore.ErrSpanOrderInvalid, tracestore.ErrSpanOrderUnsupported, status.Error(codes.Internal, "broken")} {
		reader := new(tracestoremocks.Reader)
		reader.On("FindSpans", mock.Anything, mock.Anything).Return(spanSequence(nil, backendErr))
		_, err := jiter.CollectWithErrors(spanRemote(t, reader).FindSpans(t.Context(), tracestore.SpanQueryParams{}))
		if status.Code(backendErr) == codes.Internal {
			assert.Equal(t, codes.Internal, status.Code(err))
			assert.ErrorContains(t, err, "received error from grpc stream")
		} else {
			require.ErrorIs(t, err, backendErr)
			assert.Equal(t, tracestore.ErrorReason(backendErr), tracestore.ErrorReason(err), "a typed refusal keeps its reason and a bare ErrUnsupported has none")
		}
	}
}

// TestFindTracesRemoteErrors pins that a reader refusal from FindTraces keeps its type across
// the storage boundary the same way the paginated RPCs do, and that any other error keeps its
// status.
func TestFindTracesRemoteErrors(t *testing.T) {
	for _, backendErr := range []error{errors.ErrUnsupported, tracestore.ErrFilterUnsupported, tracestore.ErrFilterInvalid, status.Error(codes.Internal, "broken")} {
		reader := new(tracestoremocks.Reader)
		reader.On("FindTraces", mock.Anything, mock.Anything).Return(iter.Seq2[[]ptrace.Traces, error](func(yield func([]ptrace.Traces, error) bool) {
			yield(nil, backendErr)
		}))
		_, err := jiter.CollectWithErrors(spanRemote(t, reader).FindTraces(t.Context(), tracestore.TraceQueryParams{ServiceName: "svc", Attributes: pcommon.NewMap()}))
		if status.Code(backendErr) == codes.Internal {
			assert.Equal(t, codes.Internal, status.Code(err))
			assert.ErrorContains(t, err, "received error from grpc stream")
		} else {
			require.ErrorIs(t, err, backendErr)
			assert.Equal(t, tracestore.ErrorReason(backendErr), tracestore.ErrorReason(err), "a typed refusal keeps its reason and a bare ErrUnsupported has none")
		}
	}
}

func TestSpanQueryConversion(t *testing.T) {
	filter := p.Span().Name.Eq(p.String("operation"))
	query := tracestore.SpanQueryParams{Filter: filter, OrderBy: spanOrder()}
	wire, err := toProtoSpanQuery(query)
	require.NoError(t, err)
	got, err := toSpanQueryParams(wire)
	require.NoError(t, err)
	assert.Equal(t, query, got)
	for _, wire := range []*storage.SpanQueryParameters{
		nil,
		{OrderBy: []*storage.SpanSortOrder{nil}},
		{Filter: &expressionproto.Call{Args: []*expressionproto.Expression{nil}}},
	} {
		_, err := toSpanQueryParams(wire)
		assert.Equal(t, codes.InvalidArgument, status.Code(err))
	}
	for _, query := range []tracestore.SpanQueryParams{
		{OrderBy: []tracestore.SpanSortOrder{{}}},
		{Filter: &expression.Call{Args: []expression.Expression{nil}}},
	} {
		remote := &TraceReader{}
		_, err := jiter.CollectWithErrors(remote.FindSpans(t.Context(), query))
		require.Error(t, err)
	}
}

type failingSpanClient struct{ storage.TraceReaderClient }

func (failingSpanClient) FindSpans(context.Context, *storage.FindSpansRequest, ...grpc.CallOption) (storage.TraceReader_FindSpansClient, error) {
	return nil, status.Error(codes.Unavailable, "offline")
}

func TestSpanClientCannotStartStream(t *testing.T) {
	reader := &TraceReader{client: failingSpanClient{}}
	_, err := jiter.CollectWithErrors(reader.FindSpans(t.Context(), tracestore.SpanQueryParams{}))
	assert.Equal(t, codes.Unavailable, status.Code(err))
	assert.ErrorContains(t, err, "failed to execute FindSpans")
}

func TestSpanQueryConversionDoesNotValidate(t *testing.T) {
	query := tracestore.SpanQueryParams{
		Filter:  &expression.Call{Op: "custom", Args: []expression.Expression{}},
		OrderBy: []tracestore.SpanSortOrder{{Expression: &expression.AttributeRef{Level: expression.LevelSpan, Key: "priority"}, Direction: "custom"}},
	}
	wire, err := toProtoSpanQuery(query)
	require.NoError(t, err)
	got, err := toSpanQueryParams(wire)
	require.NoError(t, err)
	assert.Equal(t, query, got)
}

type spanProxyServer struct {
	storage.UnimplementedTraceReaderServer
	requests chan *storage.FindSpansRequest
}

func (s *spanProxyServer) FindSpans(req *storage.FindSpansRequest, stream storage.TraceReader_FindSpansServer) error {
	s.requests <- req
	return stream.Send(&storage.FindSpansResponse{NextPageToken: "next"})
}

func TestFindSpansProxiesWithoutCapabilities(t *testing.T) {
	server := grpc.NewServer()
	peer := &spanProxyServer{requests: make(chan *storage.FindSpansRequest, 1)}
	storage.RegisterTraceReaderServer(server, peer)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	reader := NewTraceReader(startServer(t, server, listener))
	query := tracestore.SpanQueryParams{
		OrderBy:    []tracestore.SpanSortOrder{{Expression: &expression.AttributeRef{Level: expression.LevelSpan, Key: "priority"}, Direction: "custom"}},
		Pagination: tracestore.Pagination{PageSize: 2, PageToken: "current"},
	}
	chunks, err := jiter.CollectWithErrors(reader.FindSpans(t.Context(), query))
	require.NoError(t, err)
	require.Len(t, chunks, 1)
	assert.Equal(t, tracestore.PageToken("next"), chunks[0].NextPageToken)
	forwarded, err := toSpanQueryParams((<-peer.requests).Query)
	require.NoError(t, err)
	assert.Equal(t, query, forwarded)
}

func TestReaderErrorDetails(t *testing.T) {
	for _, tc := range []struct {
		err    error
		reason string
		code   codes.Code
	}{
		{tracestore.ErrFilterInvalid, "FILTER_INVALID", codes.InvalidArgument},
		{tracestore.ErrFilterUnsupported, "FILTER_UNSUPPORTED", codes.Unimplemented},
		{tracestore.ErrSpanOrderInvalid, "ORDERING_INVALID", codes.InvalidArgument},
		{tracestore.ErrSpanOrderUnsupported, "ORDERING_UNSUPPORTED", codes.Unimplemented},
		{tracestore.ErrPaginationInvalid, "PAGINATION_INVALID", codes.InvalidArgument},
		{tracestore.ErrPaginationUnsupported, "PAGINATION_UNSUPPORTED", codes.Unimplemented},
	} {
		wire := readerStatus(tc.err)
		st := status.Convert(wire)
		assert.Equal(t, tc.code, st.Code())
		require.Len(t, st.Details(), 1)
		info, ok := st.Details()[0].(*errdetails.ErrorInfo)
		require.True(t, ok)
		assert.Equal(t, errorInfoDomain, info.GetDomain())
		assert.Equal(t, tc.reason, info.GetReason())
		require.ErrorIs(t, readerError(wire), tc.err)
		foreign, err := status.New(codes.InvalidArgument, "foreign error").WithDetails(&errdetails.ErrorInfo{Domain: "another.service", Reason: tc.reason})
		require.NoError(t, err)
		require.NotErrorIs(t, readerError(foreign.Err()), tc.err)
	}
}

func TestTraceReader_StreamCancelledWhenIterationStopsEarly(t *testing.T) {
	queryParams := tracestore.TraceQueryParams{Attributes: pcommon.NewMap()}
	tests := []struct {
		name   string
		method string
		// results returns the reader's sequence: it yields one item and then calls waitForCancel.
		results      func(waitForCancel func()) any
		readAndBreak func(ctx context.Context, reader *TraceReader)
	}{
		{
			name:   "GetTraces",
			method: "GetTraces",
			results: func(waitForCancel func()) any {
				return iter.Seq2[[]ptrace.Traces, error](func(yield func([]ptrace.Traces, error) bool) {
					yield([]ptrace.Traces{makeTestTrace()}, nil)
					waitForCancel()
				})
			},
			readAndBreak: func(ctx context.Context, reader *TraceReader) {
				for _, err := range reader.GetTraces(ctx, tracestore.GetTraceParams{}) {
					require.NoError(t, err)
					break
				}
			},
		},
		{
			name:   "FindTraces",
			method: "FindTraces",
			results: func(waitForCancel func()) any {
				return iter.Seq2[[]ptrace.Traces, error](func(yield func([]ptrace.Traces, error) bool) {
					yield([]ptrace.Traces{makeTestTrace()}, nil)
					waitForCancel()
				})
			},
			readAndBreak: func(ctx context.Context, reader *TraceReader) {
				for _, err := range reader.FindTraces(ctx, queryParams) {
					require.NoError(t, err)
					break
				}
			},
		},
		{
			name:   "FindTraceSummaries",
			method: "FindTraceSummaries",
			results: func(waitForCancel func()) any {
				return iter.Seq2[tracestore.PageChunk[[]tracestore.TraceSummary], error](
					func(yield func(tracestore.PageChunk[[]tracestore.TraceSummary], error) bool) {
						yield(tracestore.PageChunk[[]tracestore.TraceSummary]{Results: []tracestore.TraceSummary{{}}}, nil)
						waitForCancel()
					})
			},
			readAndBreak: func(ctx context.Context, reader *TraceReader) {
				for _, err := range reader.FindTraceSummaries(ctx, queryParams) {
					require.NoError(t, err)
					break
				}
			},
		},
		{
			name:   "FindSpans",
			method: "FindSpans",
			results: func(waitForCancel func()) any {
				return iter.Seq2[tracestore.PageChunk[ptrace.Traces], error](
					func(yield func(tracestore.PageChunk[ptrace.Traces], error) bool) {
						yield(tracestore.PageChunk[ptrace.Traces]{Results: makeTestTrace()}, nil)
						waitForCancel()
					})
			},
			readAndBreak: func(ctx context.Context, reader *TraceReader) {
				for _, err := range reader.FindSpans(ctx, tracestore.SpanQueryParams{}) {
					require.NoError(t, err)
					break
				}
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			reader := new(tracestoremocks.Reader)
			canceled := make(chan struct{})
			var rpcCtx context.Context
			waitForCancel := func() {
				<-rpcCtx.Done()
				close(canceled)
			}
			reader.On(test.method, mock.Anything, mock.Anything).
				Run(func(args mock.Arguments) { rpcCtx = args.Get(0).(context.Context) }).
				Return(test.results(waitForCancel)).Once()

			// The caller's context stays active, so only the remote reader can cancel the stream.
			test.readAndBreak(t.Context(), spanRemote(t, reader))

			select {
			case <-canceled:
			case <-time.After(5 * time.Second):
				t.Fatal("the backend reader did not receive cancellation")
			}
			reader.AssertExpectations(t)
		})
	}
}
