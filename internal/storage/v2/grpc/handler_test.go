// Copyright (c) 2025 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.opentelemetry.io/collector/pdata/ptrace/ptraceotlp"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	expression "github.com/jaegertracing/jaeger-idl/query/expression/v1"
	"github.com/jaegertracing/jaeger/internal/jptrace"
	"github.com/jaegertracing/jaeger/internal/jptrace/sanitizer"
	"github.com/jaegertracing/jaeger/internal/proto-gen/storage/v2"
	expressionproto "github.com/jaegertracing/jaeger/internal/proto/expression/v1"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/depstore"
	depstoremocks "github.com/jaegertracing/jaeger/internal/storage/v2/api/depstore/mocks"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	tracestoremocks "github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore/mocks"
)

type testStream struct {
	grpc.ServerStream
	sent    []*jptrace.TracesData
	sendErr error
}

func (*testStream) Context() context.Context {
	return context.Background()
}

func (f *testStream) Send(td *jptrace.TracesData) error {
	if f.sendErr != nil {
		return f.sendErr
	}
	f.sent = append(f.sent, td)
	return nil
}

func TestHandler_GetTraces(t *testing.T) {
	start := time.Now()
	end := start.Add(time.Minute)
	query := []tracestore.GetTraceParams{
		{
			TraceID: pcommon.TraceID([16]byte{1}),
			Start:   start,
			End:     end,
		},
	}
	trace := makeTestTrace()
	td := jptrace.TracesData(trace)

	tests := []struct {
		name         string
		traces       [][]ptrace.Traces
		expectedSent []*jptrace.TracesData
		sendErr      error
		getTraceErr  error
		expectedErr  error
	}{
		{
			name:   "single trace",
			traces: [][]ptrace.Traces{{trace}},
			expectedSent: []*jptrace.TracesData{
				&td,
			},
		},
		{
			name:         "multiple traces",
			traces:       [][]ptrace.Traces{{trace, trace}},
			expectedSent: []*jptrace.TracesData{&td, &td},
		},
		{
			name:         "multiple chunks",
			traces:       [][]ptrace.Traces{{trace, trace}, {trace, trace}},
			expectedSent: []*jptrace.TracesData{&td, &td, &td, &td},
		},
		{
			name:        "storage error",
			getTraceErr: assert.AnError,
			expectedErr: assert.AnError,
		},
		{
			name:        "send error",
			traces:      [][]ptrace.Traces{{trace, trace}},
			sendErr:     assert.AnError,
			expectedErr: assert.AnError,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			reader := new(tracestoremocks.Reader)
			writer := new(tracestoremocks.Writer)
			depReader := new(depstoremocks.Reader)
			reader.On("GetTraces", mock.Anything, query).
				Return(iter.Seq2[[]ptrace.Traces, error](func(yield func([]ptrace.Traces, error) bool) {
					if test.getTraceErr != nil {
						yield(nil, test.getTraceErr)
						return
					}
					for _, traces := range test.traces {
						if !yield(traces, nil) {
							return
						}
					}
				})).Once()

			server := NewHandler(reader, writer, depReader)
			stream := &testStream{
				sendErr: test.sendErr,
			}
			err := server.GetTraces(&storage.GetTracesRequest{
				Query: []*storage.GetTraceParams{
					{
						TraceId:   []byte{1},
						StartTime: start,
						EndTime:   end,
					},
				},
			}, stream)
			if test.expectedErr != nil {
				require.ErrorIs(t, err, test.expectedErr)
			} else {
				require.NoError(t, err)
				require.Equal(t, test.expectedSent, stream.sent)
			}
		})
	}
}

func TestHandler_GetTraces_EightByteTraceID(t *testing.T) {
	start := time.Now()
	end := start.Add(time.Minute)
	// 8-byte trace ID must be placed in the low 64-bit half, matching model.TraceIDFromBytes semantics.
	expectedTraceID := pcommon.TraceID([16]byte{0, 0, 0, 0, 0, 0, 0, 0, 1, 2, 3, 4, 5, 6, 7, 8})
	query := []tracestore.GetTraceParams{
		{
			TraceID: expectedTraceID,
			Start:   start,
			End:     end,
		},
	}
	trace := makeTestTrace()
	td := jptrace.TracesData(trace)

	reader := new(tracestoremocks.Reader)
	writer := new(tracestoremocks.Writer)
	depReader := new(depstoremocks.Reader)
	reader.On("GetTraces", mock.Anything, query).
		Return(iter.Seq2[[]ptrace.Traces, error](func(yield func([]ptrace.Traces, error) bool) {
			yield([]ptrace.Traces{trace}, nil)
		})).Once()

	server := NewHandler(reader, writer, depReader)
	stream := &testStream{}
	err := server.GetTraces(&storage.GetTracesRequest{
		Query: []*storage.GetTraceParams{
			{
				TraceId:   []byte{1, 2, 3, 4, 5, 6, 7, 8},
				StartTime: start,
				EndTime:   end,
			},
		},
	}, stream)
	require.NoError(t, err)
	require.Equal(t, []*jptrace.TracesData{&td}, stream.sent)
}

func TestHandler_GetServices(t *testing.T) {
	tests := []struct {
		name             string
		services         []string
		err              error
		expectedServices []string
		expectedErr      error
	}{
		{
			name:             "success",
			services:         []string{"service1", "service2"},
			expectedServices: []string{"service1", "service2"},
		},
		{
			name:             "empty",
			services:         []string{},
			expectedServices: []string{},
		},
		{
			name:        "error",
			err:         assert.AnError,
			expectedErr: assert.AnError,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			reader := new(tracestoremocks.Reader)
			writer := new(tracestoremocks.Writer)
			depReader := new(depstoremocks.Reader)
			reader.On("GetServices", mock.Anything).
				Return(test.services, test.err).Once()

			server := NewHandler(reader, writer, depReader)
			resp, err := server.GetServices(context.Background(), &storage.GetServicesRequest{})
			if test.expectedErr == nil {
				require.NoError(t, err)
				require.Equal(t, test.expectedServices, resp.Services)
			} else {
				require.ErrorIs(t, err, test.expectedErr)
			}
		})
	}
}

func TestHandler_GetOperations(t *testing.T) {
	params := tracestore.OperationQueryParams{
		ServiceName: "service",
		SpanKind:    "kind",
	}
	req := &storage.GetOperationsRequest{
		Service:  "service",
		SpanKind: "kind",
	}
	tests := []struct {
		name               string
		operations         []tracestore.Operation
		err                error
		expectedOperations []*storage.Operation
		expectedErr        error
	}{
		{
			name: "success",
			operations: []tracestore.Operation{
				{Name: "operation1", SpanKind: "kind"},
				{Name: "operation2", SpanKind: "kind"},
			},
			expectedOperations: []*storage.Operation{
				{Name: "operation1", SpanKind: "kind"},
				{Name: "operation2", SpanKind: "kind"},
			},
		},
		{
			name:               "empty",
			operations:         []tracestore.Operation{},
			expectedOperations: []*storage.Operation{},
		},
		{
			name:        "error",
			err:         assert.AnError,
			expectedErr: assert.AnError,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			reader := new(tracestoremocks.Reader)
			writer := new(tracestoremocks.Writer)
			depReader := new(depstoremocks.Reader)
			reader.On("GetOperations", mock.Anything, params).
				Return(test.operations, test.err).Once()

			server := NewHandler(reader, writer, depReader)
			resp, err := server.GetOperations(context.Background(), req)
			if test.expectedErr == nil {
				require.NoError(t, err)
				require.Equal(t, test.expectedOperations, resp.Operations)
			} else {
				require.ErrorIs(t, err, test.expectedErr)
			}
		})
	}
}

func TestHandler_FindTraces(t *testing.T) {
	query := tracestore.TraceQueryParams{
		ServiceName:   "service",
		OperationName: "operation",
		Attributes:    pcommon.NewMap(),
	}
	trace := makeTestTrace()
	td := jptrace.TracesData(trace)

	start := time.Now()
	idA := tracestore.FoundTraceID{
		TraceID: pcommon.TraceID([16]byte{1}),
		Start:   start,
		End:     start.Add(time.Minute),
	}
	idB := tracestore.FoundTraceID{
		TraceID: pcommon.TraceID([16]byte{2}),
		Start:   start,
		End:     start.Add(time.Hour),
	}
	paramsA := tracestore.GetTraceParams{
		TraceID: pcommon.TraceID([16]byte{1}),
		Start:   start,
		End:     start.Add(time.Minute),
	}
	paramsB := tracestore.GetTraceParams{
		TraceID: pcommon.TraceID([16]byte{2}),
		Start:   start,
		End:     start.Add(time.Hour),
	}

	tests := []struct {
		name          string
		foundIDs      [][]tracestore.FoundTraceID
		expectedLoads [][]tracestore.GetTraceParams
		traces        [][]ptrace.Traces
		expectedSent  []*jptrace.TracesData
		sendErr       error
		searchErr     error
		loadErr       error
		expectedErr   error
	}{
		{
			name:          "single trace",
			foundIDs:      [][]tracestore.FoundTraceID{{idA}},
			expectedLoads: [][]tracestore.GetTraceParams{{paramsA}},
			traces:        [][]ptrace.Traces{{trace}},
			expectedSent:  []*jptrace.TracesData{&td},
		},
		{
			name:          "multiple traces",
			foundIDs:      [][]tracestore.FoundTraceID{{idA, idB}},
			expectedLoads: [][]tracestore.GetTraceParams{{paramsA, paramsB}},
			traces:        [][]ptrace.Traces{{trace, trace}},
			expectedSent:  []*jptrace.TracesData{&td, &td},
		},
		{
			name:          "multiple chunks of traces",
			foundIDs:      [][]tracestore.FoundTraceID{{idA, idB}},
			expectedLoads: [][]tracestore.GetTraceParams{{paramsA, paramsB}},
			traces:        [][]ptrace.Traces{{trace, trace}, {trace, trace}},
			expectedSent:  []*jptrace.TracesData{&td, &td, &td, &td},
		},
		{
			name:          "multiple chunks of found IDs",
			foundIDs:      [][]tracestore.FoundTraceID{{idA}, {idB}},
			expectedLoads: [][]tracestore.GetTraceParams{{paramsA}, {paramsB}},
			traces:        [][]ptrace.Traces{{trace}},
			expectedSent:  []*jptrace.TracesData{&td, &td},
		},
		{
			name:     "chunk without found IDs",
			foundIDs: [][]tracestore.FoundTraceID{{}},
		},
		{
			name:        "search error",
			searchErr:   assert.AnError,
			expectedErr: assert.AnError,
		},
		{
			name:          "load error",
			foundIDs:      [][]tracestore.FoundTraceID{{idA}},
			expectedLoads: [][]tracestore.GetTraceParams{{paramsA}},
			loadErr:       assert.AnError,
			expectedErr:   assert.AnError,
		},
		{
			name:          "send error",
			foundIDs:      [][]tracestore.FoundTraceID{{idA, idB}},
			expectedLoads: [][]tracestore.GetTraceParams{{paramsA, paramsB}},
			traces:        [][]ptrace.Traces{{trace, trace}},
			sendErr:       assert.AnError,
			expectedErr:   assert.AnError,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			reader := new(tracestoremocks.Reader)
			writer := new(tracestoremocks.Writer)
			depReader := new(depstoremocks.Reader)
			reader.On("FindTraceIDs", mock.Anything, query).
				Return(iter.Seq2[tracestore.PageChunk[[]tracestore.FoundTraceID], error](func(yield func(tracestore.PageChunk[[]tracestore.FoundTraceID], error) bool) {
					if test.searchErr != nil {
						yield(tracestore.PageChunk[[]tracestore.FoundTraceID]{}, test.searchErr)
						return
					}
					for _, ids := range test.foundIDs {
						if !yield(tracestore.PageChunk[[]tracestore.FoundTraceID]{Results: ids}, nil) {
							return
						}
					}
				})).Once()
			for _, traceIDs := range test.expectedLoads {
				reader.On("GetTraces", mock.Anything, traceIDs).
					Return(iter.Seq2[[]ptrace.Traces, error](func(yield func([]ptrace.Traces, error) bool) {
						if test.loadErr != nil {
							yield(nil, test.loadErr)
							return
						}
						for _, traces := range test.traces {
							if !yield(traces, nil) {
								return
							}
						}
					})).Once()
			}

			server := NewHandler(reader, writer, depReader)
			stream := &testStream{
				sendErr: test.sendErr,
			}
			err := server.FindTraces(&storage.FindTracesRequest{
				Query: &storage.TraceQueryParameters{
					ServiceName:   "service",
					OperationName: "operation",
				},
			}, stream)
			if test.expectedErr != nil {
				require.ErrorIs(t, err, test.expectedErr)
			} else {
				require.NoError(t, err)
				require.Equal(t, test.expectedSent, stream.sent)
			}
			reader.AssertExpectations(t)
		})
	}
}

func TestHandler_FindTracesRefusesPagination(t *testing.T) {
	tests := []struct {
		name       string
		pagination *storage.Pagination
	}{
		{
			name:       "page size",
			pagination: &storage.Pagination{PageSize: 10},
		},
		{
			name:       "page token",
			pagination: &storage.Pagination{PageToken: "token"},
		},
		{
			name:       "present but empty",
			pagination: &storage.Pagination{},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			reader := new(tracestoremocks.Reader)
			handler := NewHandler(reader, new(tracestoremocks.Writer), new(depstoremocks.Reader))

			err := handler.FindTraces(&storage.FindTracesRequest{
				Query: &storage.TraceQueryParameters{
					ServiceName: "service",
					SearchDepth: 50,
					Pagination:  test.pagination,
				},
			}, &testStream{})

			require.Equal(t, codes.InvalidArgument, status.Code(err))
			require.ErrorContains(t, err, tracestore.ErrPaginationUnsupportedByFindTraces.Error())
			reader.AssertNotCalled(t, "FindTraceIDs", mock.Anything, mock.Anything)
			reader.AssertNotCalled(t, "GetTraces", mock.Anything, mock.Anything)
		})
	}
}

// TestHandler_FindTracesRefusalStatus checks that a refusal of the reader's search crosses the
// FindTraces rpc in a status from which a client restores the type of the refusal, and that
// any other error keeps its status.
func TestHandler_FindTracesRefusalStatus(t *testing.T) {
	for _, backendErr := range []error{errors.ErrUnsupported, tracestore.ErrFilterUnsupported, tracestore.ErrFilterInvalid, status.Error(codes.Internal, "broken")} {
		reader := new(tracestoremocks.Reader)
		reader.On("FindTraceIDs", mock.Anything, mock.Anything).Return(iter.Seq2[tracestore.PageChunk[[]tracestore.FoundTraceID], error](func(yield func(tracestore.PageChunk[[]tracestore.FoundTraceID], error) bool) {
			yield(tracestore.PageChunk[[]tracestore.FoundTraceID]{}, backendErr)
		}))
		stream, err := spanRemote(t, reader).client.FindTraces(t.Context(), &storage.FindTracesRequest{
			Query: &storage.TraceQueryParameters{ServiceName: "svc"},
		})
		require.NoError(t, err)
		_, err = stream.Recv()
		err = readerError(err)
		if status.Code(backendErr) == codes.Internal {
			assert.Equal(t, codes.Internal, status.Code(err))
		} else {
			require.ErrorIs(t, err, backendErr)
			assert.Equal(t, tracestore.ErrorReason(backendErr), tracestore.ErrorReason(err), "a typed refusal keeps its reason and a bare ErrUnsupported has none")
		}
	}
}

func TestHandler_FindTraceIDs(t *testing.T) {
	query := tracestore.TraceQueryParams{
		ServiceName:   "service",
		OperationName: "operation",
		Attributes:    pcommon.NewMap(),
	}
	now := time.Now()
	traceIDA := [16]byte{1}
	traceIDB := [16]byte{2}
	tests := []struct {
		name             string
		traceIDs         []tracestore.FoundTraceID
		nextPageToken    string
		expectedTraceIDs []*storage.FoundTraceID
		findTraceIDsErr  error
		expectedErr      error
	}{
		{
			name:          "success",
			nextPageToken: "next-page",
			traceIDs: []tracestore.FoundTraceID{
				{
					TraceID: traceIDA,
					Start:   now,
					End:     now.Add(time.Minute),
				},
				{
					TraceID: traceIDB,
					Start:   now,
					End:     now.Add(time.Hour),
				},
			},
			expectedTraceIDs: []*storage.FoundTraceID{
				{
					TraceId: traceIDA[:],
					Start:   now,
					End:     now.Add(time.Minute),
				},
				{
					TraceId: traceIDB[:],
					Start:   now,
					End:     now.Add(time.Hour),
				},
			},
		},
		{
			name:             "empty",
			traceIDs:         []tracestore.FoundTraceID{},
			expectedTraceIDs: []*storage.FoundTraceID{},
		},
		{
			name:            "error",
			findTraceIDsErr: assert.AnError,
			expectedErr:     assert.AnError,
		},
	}

	for _, test := range tests {
		reader := new(tracestoremocks.Reader)
		writer := new(tracestoremocks.Writer)
		depReader := new(depstoremocks.Reader)
		reader.On("FindTraceIDs", mock.Anything, query).
			Return(iter.Seq2[tracestore.PageChunk[[]tracestore.FoundTraceID], error](func(yield func(tracestore.PageChunk[[]tracestore.FoundTraceID], error) bool) {
				yield(tracestore.PageChunk[[]tracestore.FoundTraceID]{
					Results:       test.traceIDs,
					NextPageToken: tracestore.PageToken(test.nextPageToken),
				}, test.findTraceIDsErr)
			})).Once()
		server := NewHandler(reader, writer, depReader)

		response, err := server.FindTraceIDs(context.Background(), &storage.FindTraceIDsRequest{
			Query: &storage.TraceQueryParameters{
				ServiceName:   "service",
				OperationName: "operation",
			},
		})
		if test.expectedErr != nil {
			require.ErrorIs(t, err, test.expectedErr)
		} else {
			require.NoError(t, err)
			require.Equal(t, test.expectedTraceIDs, response.TraceIds)
			require.Equal(t, test.nextPageToken, response.NextPageToken)
		}
	}
}

// TestHandler_PaginationInvalidBecomesInvalidArgument pins the wire mapping of a rejected page
// token (RFC 0014 §6): the reader's ErrPaginationInvalid leaves the server as InvalidArgument
// carrying the pagination reason, so a remote client can tell a bad token from any other
// refusal and from a failing backend.
func TestHandler_PaginationInvalidBecomesInvalidArgument(t *testing.T) {
	readerErr := fmt.Errorf("%w: page token does not match the query", tracestore.ErrPaginationInvalid)
	assertPaginationStatus := func(t *testing.T, err error) {
		t.Helper()
		st := status.Convert(err)
		require.Equal(t, codes.InvalidArgument, st.Code())
		assert.Contains(t, st.Message(), "page token does not match the query")
		require.Len(t, st.Details(), 1)
		info, ok := st.Details()[0].(*errdetails.ErrorInfo)
		require.True(t, ok)
		assert.Equal(t, tracestore.PaginationInvalidReason, info.GetReason())
	}
	t.Run("FindTraceIDs", func(t *testing.T) {
		reader := new(tracestoremocks.Reader)
		reader.On("FindTraceIDs", mock.Anything, mock.Anything).
			Return(iter.Seq2[tracestore.PageChunk[[]tracestore.FoundTraceID], error](func(yield func(tracestore.PageChunk[[]tracestore.FoundTraceID], error) bool) {
				yield(tracestore.PageChunk[[]tracestore.FoundTraceID]{}, readerErr)
			})).Once()
		handler := NewHandler(reader, new(tracestoremocks.Writer), new(depstoremocks.Reader))

		_, err := handler.FindTraceIDs(context.Background(), &storage.FindTraceIDsRequest{
			Query: &storage.TraceQueryParameters{},
		})
		assertPaginationStatus(t, err)
	})
	t.Run("FindTraceSummaries", func(t *testing.T) {
		reader := new(tracestoremocks.Reader)
		reader.On("FindTraceSummaries", mock.Anything, mock.Anything).
			Return(iter.Seq2[tracestore.PageChunk[[]tracestore.TraceSummary], error](func(yield func(tracestore.PageChunk[[]tracestore.TraceSummary], error) bool) {
				yield(tracestore.PageChunk[[]tracestore.TraceSummary]{}, readerErr)
			})).Once()
		handler := NewHandler(reader, new(tracestoremocks.Writer), new(depstoremocks.Reader))

		err := handler.FindTraceSummaries(&storage.FindTraceSummariesRequest{
			Query: &storage.TraceQueryParameters{},
		}, &summaryStream{})
		assertPaginationStatus(t, err)
	})
}

func TestHandler_FindTraceIDsUsesFinalChunkNextPageToken(t *testing.T) {
	query := tracestore.TraceQueryParams{
		ServiceName: "service",
		Attributes:  pcommon.NewMap(),
	}
	firstID := pcommon.TraceID([16]byte{1})
	secondID := pcommon.TraceID([16]byte{2})
	reader := new(tracestoremocks.Reader)
	reader.On("FindTraceIDs", mock.Anything, query).
		Return(iter.Seq2[tracestore.PageChunk[[]tracestore.FoundTraceID], error](func(yield func(tracestore.PageChunk[[]tracestore.FoundTraceID], error) bool) {
			yield(tracestore.PageChunk[[]tracestore.FoundTraceID]{
				Results: []tracestore.FoundTraceID{{TraceID: firstID}},
			}, nil)
			yield(tracestore.PageChunk[[]tracestore.FoundTraceID]{
				Results:       []tracestore.FoundTraceID{{TraceID: secondID}},
				NextPageToken: "next-page",
			}, nil)
		})).Once()
	server := NewHandler(reader, new(tracestoremocks.Writer), new(depstoremocks.Reader))

	response, err := server.FindTraceIDs(context.Background(), &storage.FindTraceIDsRequest{
		Query: &storage.TraceQueryParameters{ServiceName: "service"},
	})

	require.NoError(t, err)
	require.Len(t, response.TraceIds, 2)
	assert.Equal(t, firstID[:], response.TraceIds[0].GetTraceId())
	assert.Equal(t, secondID[:], response.TraceIds[1].GetTraceId())
	assert.Equal(t, "next-page", response.GetNextPageToken())
}

func TestHandler_Export(t *testing.T) {
	tests := []struct {
		name           string
		writeTracesErr error
		expectedErr    error
	}{
		{
			name: "success",
		},
		{
			name:           "write error",
			expectedErr:    assert.AnError,
			writeTracesErr: assert.AnError,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			reader := new(tracestoremocks.Reader)
			writer := tracestoremocks.NewWriter(t)
			depReader := new(depstoremocks.Reader)
			writer.On("WriteTraces", mock.Anything, sanitizer.Sanitize(makeTestTrace())).Return(test.writeTracesErr).Once()
			server := NewHandler(reader, writer, depReader)

			response, err := server.Export(context.Background(), ptraceotlp.NewExportRequestFromTraces(makeTestTrace()))
			if test.expectedErr != nil {
				require.ErrorIs(t, err, test.expectedErr)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, ptraceotlp.NewExportResponse(), response)
		})
	}
}

func TestHandler_GetDependencies(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name                 string
		dependencies         []model.DependencyLink
		expectedDependencies []*storage.Dependency
		err                  error
		expectedError        error
	}{
		{
			name: "success",
			dependencies: []model.DependencyLink{
				{
					Parent:    "serviceA",
					Child:     "serviceB",
					CallCount: 10,
					Source:    "sourceA",
				},
				{
					Parent:    "serviceC",
					Child:     "serviceD",
					CallCount: 20,
					Source:    "sourceB",
				},
			},
			expectedDependencies: []*storage.Dependency{
				{
					Parent:    "serviceA",
					Child:     "serviceB",
					CallCount: 10,
					Source:    "sourceA",
				},
				{
					Parent:    "serviceC",
					Child:     "serviceD",
					CallCount: 20,
					Source:    "sourceB",
				},
			},
		},
		{
			name:                 "empty",
			dependencies:         []model.DependencyLink{},
			expectedDependencies: []*storage.Dependency{},
		},
		{
			name:          "error",
			err:           assert.AnError,
			expectedError: assert.AnError,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			reader := new(tracestoremocks.Reader)
			writer := new(tracestoremocks.Writer)
			depReader := new(depstoremocks.Reader)
			depReader.On("GetDependencies", mock.Anything, depstore.QueryParameters{
				StartTime: now,
				EndTime:   now.Add(time.Minute),
			}).
				Return(test.dependencies, test.err).Once()

			server := NewHandler(reader, writer, depReader)
			response, err := server.GetDependencies(context.Background(), &storage.GetDependenciesRequest{
				StartTime: now,
				EndTime:   now.Add(time.Minute),
			})
			if test.expectedError != nil {
				require.ErrorIs(t, err, test.expectedError)
			} else {
				require.NoError(t, err)
				require.Equal(t, test.expectedDependencies, response.Dependencies)
			}
		})
	}
}

func TestConvertKeyValueListToMap(t *testing.T) {
	tests := []struct {
		name     string
		input    []*storage.KeyValue
		expected pcommon.Map
	}{
		{
			name:     "empty list",
			input:    []*storage.KeyValue{},
			expected: pcommon.NewMap(),
		},
		{
			name:     "nil entry",
			input:    []*storage.KeyValue{nil},
			expected: pcommon.NewMap(),
		},
		{
			name: "nil value",
			input: []*storage.KeyValue{
				{
					Key:   "key1",
					Value: nil,
				},
			},
			expected: pcommon.NewMap(),
		},
		{
			name: "primitive types",
			input: []*storage.KeyValue{
				{
					Key: "key1",
					Value: &storage.AnyValue{
						Value: &storage.AnyValue_StringValue{StringValue: "value1"},
					},
				},
				{
					Key: "key2",
					Value: &storage.AnyValue{
						Value: &storage.AnyValue_IntValue{IntValue: 42},
					},
				},
				{
					Key: "key3",
					Value: &storage.AnyValue{
						Value: &storage.AnyValue_DoubleValue{DoubleValue: 3.14},
					},
				},
				{
					Key: "key4",
					Value: &storage.AnyValue{
						Value: &storage.AnyValue_BoolValue{BoolValue: true},
					},
				},
				{
					Key: "key5",
					Value: &storage.AnyValue{
						Value: &storage.AnyValue_BytesValue{BytesValue: []byte{1, 2}},
					},
				},
			},
			expected: func() pcommon.Map {
				m := pcommon.NewMap()
				m.PutStr("key1", "value1")
				m.PutInt("key2", 42)
				m.PutDouble("key3", 3.14)
				m.PutBool("key4", true)
				m.PutEmptyBytes("key5").FromRaw([]byte{1, 2})
				return m
			}(),
		},
		{
			name: "nested map",
			input: []*storage.KeyValue{
				{
					Key: "key1",
					Value: &storage.AnyValue{
						Value: &storage.AnyValue_KvlistValue{
							KvlistValue: &storage.KeyValueList{
								Values: []*storage.KeyValue{
									{
										Key: "nestedKey",
										Value: &storage.AnyValue{
											Value: &storage.AnyValue_StringValue{StringValue: "nestedValue"},
										},
									},
									{
										Key:   "nilValueKey",
										Value: nil, // should be skipped
									},
								},
							},
						},
					},
				},
				nil, // should be skipped
			},
			expected: func() pcommon.Map {
				m := pcommon.NewMap()
				nested := m.PutEmptyMap("key1")
				nested.PutStr("nestedKey", "nestedValue")
				return m
			}(),
		},
		{
			name: "array",
			input: []*storage.KeyValue{
				{
					Key: "key1",
					Value: &storage.AnyValue{
						Value: &storage.AnyValue_ArrayValue{
							ArrayValue: &storage.ArrayValue{
								Values: []*storage.AnyValue{
									{
										Value: &storage.AnyValue_StringValue{StringValue: "value1"},
									},
									{
										Value: &storage.AnyValue_IntValue{IntValue: 42},
									},
									{
										Value: &storage.AnyValue_DoubleValue{DoubleValue: 3.14},
									},
									{
										Value: &storage.AnyValue_BoolValue{BoolValue: true},
									},
									{
										Value: &storage.AnyValue_BytesValue{BytesValue: []byte{1, 2}},
									},
									{
										Value: &storage.AnyValue_KvlistValue{
											KvlistValue: &storage.KeyValueList{
												Values: []*storage.KeyValue{
													{
														Key: "nestedKey",
														Value: &storage.AnyValue{
															Value: &storage.AnyValue_StringValue{StringValue: "nestedValue"},
														},
													},
													{
														Key:   "nilValueKey",
														Value: nil, // should be skipped
													},
													nil, // should be skipped
												},
											},
										},
									},
									nil,
								},
							},
						},
					},
				},
			},
			expected: func() pcommon.Map {
				m := pcommon.NewMap()
				slice := m.PutEmptySlice("key1")
				slice.AppendEmpty().SetStr("value1")
				slice.AppendEmpty().SetInt(42)
				slice.AppendEmpty().SetDouble(3.14)
				slice.AppendEmpty().SetBool(true)
				slice.AppendEmpty().SetEmptyBytes().FromRaw([]byte{1, 2})
				nested := slice.AppendEmpty().SetEmptyMap()
				nested.PutStr("nestedKey", "nestedValue")
				slice.AppendEmpty() // for the nil entry
				return m
			}(),
		},
		{
			name: "nested array",
			input: []*storage.KeyValue{
				{
					Key: "key1",
					Value: &storage.AnyValue{
						Value: &storage.AnyValue_ArrayValue{
							ArrayValue: &storage.ArrayValue{
								Values: []*storage.AnyValue{
									{
										Value: &storage.AnyValue_ArrayValue{
											ArrayValue: &storage.ArrayValue{
												Values: []*storage.AnyValue{
													{
														Value: &storage.AnyValue_StringValue{StringValue: "inner1"},
													},
													nil,
												},
											},
										},
									},
									nil,
								},
							},
						},
					},
				},
			},
			expected: func() pcommon.Map {
				m := pcommon.NewMap()
				slice := m.PutEmptySlice("key1")
				nestedSlice := slice.AppendEmpty().SetEmptySlice()
				nestedSlice.AppendEmpty().SetStr("inner1")
				nestedSlice.AppendEmpty() // for the nil entry
				slice.AppendEmpty()       // for the nil entry
				return m
			}(),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result := convertKeyValueListToMap(test.input)
			assert.Equal(t, test.expected, result)
		})
	}
}

// summaryStream captures sent FindTraceSummaries responses.
type summaryStream struct {
	grpc.ServerStream
	sent    []*storage.FindTraceSummariesResponse
	sendErr error
}

func (*summaryStream) Context() context.Context { return context.Background() }

func (s *summaryStream) Send(r *storage.FindTraceSummariesResponse) error {
	if s.sendErr != nil {
		return s.sendErr
	}
	s.sent = append(s.sent, r)
	return nil
}

func TestHandler_FindTraceSummaries_NotImplemented(t *testing.T) {
	// A backend that cannot compute summaries natively yields errors.ErrUnsupported;
	// the handler must translate that into gRPC Unimplemented.
	reader := new(tracestoremocks.Reader)
	reader.On("FindTraceSummaries", mock.Anything, mock.Anything).
		Return(iter.Seq2[tracestore.PageChunk[[]tracestore.TraceSummary], error](func(yield func(tracestore.PageChunk[[]tracestore.TraceSummary], error) bool) {
			yield(tracestore.PageChunk[[]tracestore.TraceSummary]{}, fmt.Errorf("bare reader: %w", errors.ErrUnsupported))
		})).Once()
	handler := NewHandler(reader, new(tracestoremocks.Writer), new(depstoremocks.Reader))

	err := handler.FindTraceSummaries(&storage.FindTraceSummariesRequest{
		Query: &storage.TraceQueryParameters{},
	}, &summaryStream{})
	require.Error(t, err)
	require.Equal(t, codes.Unimplemented, status.Code(err))
	require.Empty(t, status.Convert(err).Details(), "a missing method has no reason to restore")
	require.ErrorIs(t, tracestore.ErrorFromStatus(err, errorInfoDomain), errors.ErrUnsupported,
		"the client reads the status back as the missing capability the reader reported")
}

func TestHandler_MissingQueryReturnsInvalidArgument(t *testing.T) {
	// An omitted nested query message is valid protobuf. All three search handlers
	// must refuse it before they dereference it, without calling the storage reader.
	assertMissingQuery := func(t *testing.T, err error) {
		t.Helper()
		require.Error(t, err)
		assert.Equal(t, codes.InvalidArgument, status.Code(err))
		assert.Equal(t, "missing query", status.Convert(err).Message())
	}
	t.Run("FindTraces", func(t *testing.T) {
		reader := new(tracestoremocks.Reader)
		handler := NewHandler(reader, new(tracestoremocks.Writer), new(depstoremocks.Reader))
		assertMissingQuery(t, handler.FindTraces(&storage.FindTracesRequest{}, &testStream{}))
		reader.AssertNotCalled(t, "FindTraceIDs", mock.Anything, mock.Anything)
		reader.AssertExpectations(t)
	})
	t.Run("FindTraceIDs", func(t *testing.T) {
		reader := new(tracestoremocks.Reader)
		handler := NewHandler(reader, new(tracestoremocks.Writer), new(depstoremocks.Reader))
		_, err := handler.FindTraceIDs(context.Background(), &storage.FindTraceIDsRequest{})
		assertMissingQuery(t, err)
		reader.AssertNotCalled(t, "FindTraceIDs", mock.Anything, mock.Anything)
		reader.AssertExpectations(t)
	})
	t.Run("FindTraceSummaries", func(t *testing.T) {
		reader := new(tracestoremocks.Reader)
		handler := NewHandler(reader, new(tracestoremocks.Writer), new(depstoremocks.Reader))
		assertMissingQuery(t, handler.FindTraceSummaries(&storage.FindTraceSummariesRequest{}, &summaryStream{}))
		reader.AssertNotCalled(t, "FindTraceSummaries", mock.Anything, mock.Anything)
		reader.AssertExpectations(t)
	})
}

func TestHandler_FindTraceSummaries_Success(t *testing.T) {
	now := time.Unix(1000, 0).UTC()
	want := []tracestore.TraceSummary{
		{
			TraceID:           pcommon.TraceID([16]byte{1}),
			RootServiceName:   "frontend",
			RootOperationName: "HTTP GET /",
			MinStartTime:      now,
			MaxEndTime:        now.Add(time.Second),
			SpanCount:         3,
			ErrorSpanCount:    1,
			OrphanSpanCount:   0,
			Services: []tracestore.ServiceSummary{
				{Name: "frontend", SpanCount: 2, ErrorSpanCount: 1},
				{Name: "backend", SpanCount: 1, ErrorSpanCount: 0},
			},
		},
	}
	reader := new(tracestoremocks.Reader)
	reader.On("FindTraceSummaries", mock.Anything, mock.Anything).
		Return(iter.Seq2[tracestore.PageChunk[[]tracestore.TraceSummary], error](func(yield func(tracestore.PageChunk[[]tracestore.TraceSummary], error) bool) {
			yield(tracestore.PageChunk[[]tracestore.TraceSummary]{
				Results:       want,
				NextPageToken: "next-page",
			}, nil)
		})).Once()

	handler := NewHandler(reader, new(tracestoremocks.Writer), new(depstoremocks.Reader))
	stream := &summaryStream{}

	err := handler.FindTraceSummaries(&storage.FindTraceSummariesRequest{
		Query: &storage.TraceQueryParameters{},
	}, stream)
	require.NoError(t, err)
	require.Len(t, stream.sent, 1)
	assert.Equal(t, "next-page", stream.sent[0].GetNextPageToken())
	got := stream.sent[0].GetSummaries()
	require.Len(t, got, 1)
	assert.Equal(t, want[0].TraceID[:], got[0].GetTraceId())
	assert.Equal(t, "frontend", got[0].GetRootServiceName())
	assert.Equal(t, "HTTP GET /", got[0].GetRootOperationName())
	assert.EqualValues(t, 3, got[0].GetSpanCount())
	assert.EqualValues(t, 1, got[0].GetErrorSpanCount())
	require.Len(t, got[0].GetServices(), 2)
	assert.Equal(t, "frontend", got[0].GetServices()[0].GetName())
	assert.Equal(t, "backend", got[0].GetServices()[1].GetName())
}

func TestHandler_FindTraceSummaries_StorageError(t *testing.T) {
	reader := new(tracestoremocks.Reader)
	reader.On("FindTraceSummaries", mock.Anything, mock.Anything).
		Return(iter.Seq2[tracestore.PageChunk[[]tracestore.TraceSummary], error](func(yield func(tracestore.PageChunk[[]tracestore.TraceSummary], error) bool) {
			yield(tracestore.PageChunk[[]tracestore.TraceSummary]{}, assert.AnError)
		})).Once()

	handler := NewHandler(reader, new(tracestoremocks.Writer), new(depstoremocks.Reader))

	err := handler.FindTraceSummaries(&storage.FindTraceSummariesRequest{
		Query: &storage.TraceQueryParameters{},
	}, &summaryStream{})
	require.ErrorIs(t, err, assert.AnError)
}

func TestHandler_FindTraceSummaries_SendError(t *testing.T) {
	reader := new(tracestoremocks.Reader)
	reader.On("FindTraceSummaries", mock.Anything, mock.Anything).
		Return(iter.Seq2[tracestore.PageChunk[[]tracestore.TraceSummary], error](func(yield func(tracestore.PageChunk[[]tracestore.TraceSummary], error) bool) {
			yield(tracestore.PageChunk[[]tracestore.TraceSummary]{Results: []tracestore.TraceSummary{{TraceID: pcommon.TraceID([16]byte{1})}}}, nil)
		})).Once()

	handler := NewHandler(reader, new(tracestoremocks.Writer), new(depstoremocks.Reader))

	err := handler.FindTraceSummaries(&storage.FindTraceSummariesRequest{
		Query: &storage.TraceQueryParameters{},
	}, &summaryStream{sendErr: assert.AnError})
	require.ErrorIs(t, err, assert.AnError)
}

// TestHandler_GetCapabilities covers what the server makes of each answer its reader gives.
func TestHandler_GetCapabilities(t *testing.T) {
	tests := []struct {
		name         string
		caps         tracestore.SearchCapabilities
		readerErr    error
		expected     *storage.SearchCapabilities
		expectedCode codes.Code
	}{
		{
			name:     "capability is reported",
			caps:     tracestore.SearchCapabilities{WithoutServiceName: true},
			expected: &storage.SearchCapabilities{WithoutServiceName: true},
		},
		{
			name:     "absence is reported",
			caps:     tracestore.SearchCapabilities{},
			expected: &storage.SearchCapabilities{},
		},
		{
			name: "every capability is reported",
			caps: tracestore.SearchCapabilities{
				WithoutServiceName:  true,
				SameSpanConjunction: true,
				Filter: &tracestore.FilterCapabilities{
					Levels:    []expression.Level{expression.LevelSpan, expression.LevelResource},
					Operators: []expression.Operator{expression.OpAnd, expression.OpEq, expression.OpRegex},
				},
				Paginated: true,
			},
			expected: &storage.SearchCapabilities{
				WithoutServiceName:  true,
				SameSpanConjunction: true,
				Filter: &storage.FilterCapabilities{
					Levels:    []string{"span", "resource"},
					Operators: []string{"and", "eq", "regex"},
				},
				Paginated: true,
			},
		},
		{
			name:         "a reader that cannot answer becomes Unimplemented",
			readerErr:    fmt.Errorf("cannot ask: %w", errors.ErrUnsupported),
			expectedCode: codes.Unimplemented,
		},
		{
			name:         "any other failure is Internal",
			readerErr:    assert.AnError,
			expectedCode: codes.Internal,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			reader := new(tracestoremocks.Reader)
			reader.On("SearchCapabilities", mock.Anything).Return(test.caps, test.readerErr).Once()

			server := NewHandler(reader, new(tracestoremocks.Writer), new(depstoremocks.Reader))
			resp, err := server.GetCapabilities(context.Background(), &storage.GetCapabilitiesRequest{})

			if test.expectedCode != codes.OK {
				require.Error(t, err)
				assert.Equal(t, test.expectedCode, status.Code(err))
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.expected, resp.GetSearch())
		})
	}
}

// TestHandler_RefusesUnusableFilter covers the refusal every search method shares: a filter the
// caller has to change never reaches the reader, because a reader handed a filter it was not asked
// about would answer the time range instead and call that a match.
func TestHandler_RefusesUnusableFilter(t *testing.T) {
	// An operator no vocabulary lists survives decoding and is refused by Finalize, which is the
	// refusal these methods have to carry back as InvalidArgument.
	query := &storage.TraceQueryParameters{
		Filter: &expressionproto.Call{Op: "no-such-operator"},
	}
	tests := []struct {
		name   string
		method string
		call   func(*Handler) error
	}{
		{
			name:   "FindTraces",
			method: "FindTraceIDs",
			call: func(h *Handler) error {
				return h.FindTraces(&storage.FindTracesRequest{Query: query}, &testStream{})
			},
		},
		{
			name:   "FindTraceSummaries",
			method: "FindTraceSummaries",
			call: func(h *Handler) error {
				return h.FindTraceSummaries(&storage.FindTraceSummariesRequest{Query: query}, &summaryStream{})
			},
		},
		{
			name:   "FindTraceIDs",
			method: "FindTraceIDs",
			call: func(h *Handler) error {
				_, err := h.FindTraceIDs(context.Background(), &storage.FindTraceIDsRequest{Query: query})
				return err
			},
		},
		{
			name:   "FindSpans",
			method: "FindSpans",
			call: func(h *Handler) error {
				return h.FindSpans(&storage.FindSpansRequest{
					Query: &storage.SpanQueryParameters{Filter: query.Filter},
				}, &spanStream{})
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			reader := new(tracestoremocks.Reader)
			handler := NewHandler(reader, new(tracestoremocks.Writer), new(depstoremocks.Reader))

			err := test.call(handler)

			require.Error(t, err)
			assert.Equal(t, codes.InvalidArgument, status.Code(err))
			assert.Contains(t, err.Error(), "no-such-operator")
			reader.AssertNotCalled(t, test.method, mock.Anything, mock.Anything)
		})
	}
}

func TestHandler_FindSpansRefusesNonPortablePattern(t *testing.T) {
	reader := new(tracestoremocks.Reader)
	handler := NewHandler(reader, new(tracestoremocks.Writer), new(depstoremocks.Reader))
	wireFilter, err := expressionproto.CallToProto(&expression.Call{
		Op: expression.OpRegex,
		Args: []expression.Expression{
			&expression.FieldRef{Level: expression.LevelSpan, Name: expression.SpanFieldKind},
			&expression.StringValue{Value: `\bserver\b`},
		},
	})
	require.NoError(t, err)

	err = handler.FindSpans(&storage.FindSpansRequest{
		Query: &storage.SpanQueryParameters{Filter: wireFilter},
	}, &spanStream{})

	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
	assert.Contains(t, err.Error(), "word boundaries")
	reader.AssertNotCalled(t, "FindSpans", mock.Anything, mock.Anything)
}

func TestHandler_FindSpansLegacyPaginationFingerprint(t *testing.T) {
	spanNameRef := &expression.FieldRef{Level: expression.LevelSpan, Name: expression.SpanFieldName}
	untypedFilter := &expression.Call{
		Op:   expression.OpEq,
		Args: []expression.Expression{spanNameRef, &expression.AnyValue{Value: "GET"}},
	}
	typedFilter := &expression.Call{
		Op:   expression.OpEq,
		Args: []expression.Expression{spanNameRef, &expression.StringValue{Value: "GET"}},
	}
	otherFilter := &expression.Call{
		Op:   expression.OpEq,
		Args: []expression.Expression{spanNameRef, &expression.StringValue{Value: "POST"}},
	}

	rawFP, err := (tracestore.SpanQueryParams{Filter: untypedFilter}).Fingerprint()
	require.NoError(t, err)
	oldServerToken, err := tracestore.NewPageToken(rawFP, []byte("cursor-1"))
	require.NoError(t, err)

	otherFP, err := (tracestore.SpanQueryParams{Filter: otherFilter}).Fingerprint()
	require.NoError(t, err)
	foreignToken, err := tracestore.NewPageToken(otherFP, []byte("cursor-2"))
	require.NoError(t, err)

	wireUntyped, err := expressionproto.CallToProto(untypedFilter)
	require.NoError(t, err)
	wireTyped, err := expressionproto.CallToProto(typedFilter)
	require.NoError(t, err)

	t.Run("old server token with unfinalized filter falls back cleanly", func(t *testing.T) {
		reader := new(tracestoremocks.Reader)
		handler := NewHandler(reader, nil, nil)

		finQuery := tracestore.SpanQueryParams{
			Filter:     typedFilter,
			Pagination: tracestore.Pagination{PageToken: oldServerToken},
		}
		rawQuery := tracestore.SpanQueryParams{
			Filter:     untypedFilter,
			Pagination: tracestore.Pagination{PageToken: oldServerToken},
		}
		reader.On("FindSpans", mock.Anything, finQuery).Return(spanSequence(nil, tracestore.ErrPaginationInvalid)).Once()
		reader.On("FindSpans", mock.Anything, rawQuery).Return(spanSequence([]tracestore.PageChunk[ptrace.Traces]{{Results: makeTestTrace()}}, nil)).Once()

		stream := &spanStream{}
		err := handler.FindSpans(&storage.FindSpansRequest{
			Query: &storage.SpanQueryParameters{
				Filter:     wireUntyped,
				Pagination: &storage.Pagination{PageToken: string(oldServerToken)},
			},
		}, stream)
		require.NoError(t, err)
		require.Len(t, stream.sent, 1)
		reader.AssertExpectations(t)
	})

	t.Run("foreign token still fails with InvalidArgument", func(t *testing.T) {
		reader := new(tracestoremocks.Reader)
		handler := NewHandler(reader, nil, nil)
		reader.On("FindSpans", mock.Anything, mock.Anything).Return(spanSequence(nil, tracestore.ErrPaginationInvalid)).Twice()

		err := handler.FindSpans(&storage.FindSpansRequest{
			Query: &storage.SpanQueryParameters{
				Filter:     wireUntyped,
				Pagination: &storage.Pagination{PageToken: string(foreignToken)},
			},
		}, &spanStream{})
		require.Error(t, err)
		assert.Equal(t, codes.InvalidArgument, status.Code(err))
		reader.AssertExpectations(t)
	})

	t.Run("finalized filter does not retry on invalid token", func(t *testing.T) {
		reader := new(tracestoremocks.Reader)
		handler := NewHandler(reader, nil, nil)
		reader.On("FindSpans", mock.Anything, mock.Anything).Return(spanSequence(nil, tracestore.ErrPaginationInvalid)).Once()

		err := handler.FindSpans(&storage.FindSpansRequest{
			Query: &storage.SpanQueryParameters{
				Filter:     wireTyped,
				Pagination: &storage.Pagination{PageToken: string(foreignToken)},
			},
		}, &spanStream{})
		require.Error(t, err)
		assert.Equal(t, codes.InvalidArgument, status.Code(err))
		reader.AssertExpectations(t)
	})

	t.Run("nil filter does not retry on invalid token", func(t *testing.T) {
		reader := new(tracestoremocks.Reader)
		handler := NewHandler(reader, nil, nil)
		reader.On("FindSpans", mock.Anything, mock.Anything).Return(spanSequence(nil, tracestore.ErrPaginationInvalid)).Once()

		err := handler.FindSpans(&storage.FindSpansRequest{
			Query: &storage.SpanQueryParameters{
				Pagination: &storage.Pagination{PageToken: string(foreignToken)},
			},
		}, &spanStream{})
		require.Error(t, err)
		assert.Equal(t, codes.InvalidArgument, status.Code(err))
		reader.AssertExpectations(t)
	})
}

func TestHandler_SearchDepthValidation(t *testing.T) {
	tests := []struct {
		name        string
		searchDepth int32
		expectedErr bool
		expectedVal uint32
	}{
		{
			name:        "negative search depth",
			searchDepth: -1,
			expectedErr: true,
		},
		{
			name:        "exceeding max search depth",
			searchDepth: int32(tracestore.MaxSearchDepth) + 1,
			expectedErr: true,
		},
		{
			name:        "valid positive search depth",
			searchDepth: 50,
			expectedErr: false,
			expectedVal: 50,
		},
		{
			name:        "zero search depth",
			searchDepth: 0,
			expectedErr: false,
			expectedVal: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reader := new(tracestoremocks.Reader)
			handler := NewHandler(reader, new(tracestoremocks.Writer), new(depstoremocks.Reader))

			if !tt.expectedErr {
				reader.On("FindTraceIDs", mock.Anything, mock.MatchedBy(func(p tracestore.TraceQueryParams) bool {
					return p.SearchDepth == tt.expectedVal
				})).Return(iter.Seq2[tracestore.PageChunk[[]tracestore.FoundTraceID], error](func(_ func(tracestore.PageChunk[[]tracestore.FoundTraceID], error) bool) {
					// empty iter
				})).Once()
			}

			err := handler.FindTraces(&storage.FindTracesRequest{
				Query: &storage.TraceQueryParameters{
					ServiceName: "service",
					SearchDepth: tt.searchDepth,
				},
			}, &testStream{})

			if tt.expectedErr {
				require.Error(t, err)
				assert.Equal(t, codes.InvalidArgument, status.Code(err))
				assert.Contains(t, err.Error(), "SearchDepth must be in")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func spanSequence(chunks []tracestore.PageChunk[ptrace.Traces], err error) iter.Seq2[tracestore.PageChunk[ptrace.Traces], error] {
	return func(yield func(tracestore.PageChunk[ptrace.Traces], error) bool) {
		for _, chunk := range chunks {
			if !yield(chunk, nil) {
				return
			}
		}
		if err != nil {
			yield(tracestore.PageChunk[ptrace.Traces]{}, err)
		}
	}
}

type spanStream struct {
	grpc.ServerStream
	sent []*storage.FindSpansResponse
	err  error
}

func (*spanStream) Context() context.Context { return context.Background() }
func (s *spanStream) Send(resp *storage.FindSpansResponse) error {
	s.sent = append(s.sent, resp)
	return s.err
}

func TestSpanServerRefusals(t *testing.T) {
	reader := new(tracestoremocks.Reader)
	handler := NewHandler(reader, nil, nil)
	err := handler.FindSpans(&storage.FindSpansRequest{}, &spanStream{})
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
	reader.On("FindSpans", mock.Anything, mock.Anything).Return(spanSequence([]tracestore.PageChunk[ptrace.Traces]{{Results: makeTestTrace()}}, nil))
	sendErr := errors.New("send failed")
	err = handler.FindSpans(&storage.FindSpansRequest{Query: &storage.SpanQueryParameters{}}, &spanStream{err: sendErr})
	require.ErrorIs(t, err, sendErr)
}

func TestHandler_FindSpansPreservesQuery(t *testing.T) {
	query := tracestore.SpanQueryParams{
		StartTimeMin: time.Unix(10, 0).UTC(),
		StartTimeMax: time.Unix(20, 0).UTC(),
		Filter: &expression.Call{
			Op: expression.OpEq,
			Args: []expression.Expression{
				&expression.AttributeRef{Level: expression.LevelSpan, Key: "priority"},
				&expression.StringValue{Value: "high"},
			},
		},
		OrderBy: []tracestore.SpanSortOrder{
			{Expression: &expression.AttributeRef{Level: expression.LevelSpan, Key: "priority"}},
			tracestore.OrderBySpanField("custom", "custom"),
		},
		Pagination: tracestore.Pagination{PageSize: 5, PageToken: "cursor"},
	}
	wire, err := toProtoSpanQuery(query)
	require.NoError(t, err)
	reader := new(tracestoremocks.Reader)
	reader.On("FindSpans", mock.Anything, query).Return(spanSequence(nil, nil)).Once()
	err = NewHandler(reader, nil, nil).FindSpans(&storage.FindSpansRequest{Query: wire}, &spanStream{})
	require.NoError(t, err)
	reader.AssertExpectations(t)
	reader.AssertNotCalled(t, "SearchCapabilities", mock.Anything)
}
