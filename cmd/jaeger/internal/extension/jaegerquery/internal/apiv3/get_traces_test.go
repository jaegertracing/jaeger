// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package apiv3

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
	"github.com/jaegertracing/jaeger/components/extension/jaegerquery/queryinterceptor"
	"github.com/jaegertracing/jaeger/internal/jptrace"
	"github.com/jaegertracing/jaeger/internal/proto/api_v3"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
)

// getTracesStub answers GetTraces with result and keeps the parameters of the last call. It has no
// other call of the query service.
type getTracesStub struct {
	QueryService
	result    func(ctx context.Context) iter.Seq2[[]tracestore.TraceChunk, error]
	gotParams *querysvc.GetTraceParams
}

func (s *getTracesStub) GetTraces(ctx context.Context, params querysvc.GetTraceParams) iter.Seq2[[]tracestore.TraceChunk, error] {
	s.gotParams = &params
	return s.result(ctx)
}

func newGetTracesClient(t *testing.T, stub *getTracesStub) api_v3.QueryServiceClient {
	_, address := newGrpcServer(t, &Handler{QueryService: stub})
	conn, err := grpc.NewClient(address.String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	return api_v3.NewQueryServiceClient(conn)
}

func requestOf(traceIDs ...string) *api_v3.GetTracesRequest {
	request := &api_v3.GetTracesRequest{}
	for _, id := range traceIDs {
		request.TraceIds = append(request.TraceIds, &api_v3.GetTraceParams{TraceId: id})
	}
	return request
}

// traceChunk returns a chunk with the given span names. The last byte of its trace ID is id.
func traceChunk(id byte, truncated bool, spanNames ...string) tracestore.TraceChunk {
	chunk := tracestore.TraceChunk{
		TraceID:   pcommon.TraceID{15: id},
		Spans:     ptrace.NewTraces(),
		Truncated: truncated,
	}
	if len(spanNames) == 0 {
		return chunk
	}
	spans := chunk.Spans.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans()
	for _, name := range spanNames {
		span := spans.AppendEmpty()
		span.SetTraceID(chunk.TraceID)
		span.SetName(name)
	}
	return chunk
}

// describeMessage writes each chunk of a message as its trace ID in hex, its span names, and
// "truncated" when it is.
func describeMessage(message *api_v3.GetTracesResponse) []string {
	var descriptions []string
	for _, chunk := range message.Chunks {
		var spanNames []string
		for _, span := range jptrace.SpanIter(chunk.Spans.ToTraces()) {
			spanNames = append(spanNames, span.Name())
		}
		description := fmt.Sprintf("%x %v", chunk.TraceId, spanNames)
		if chunk.Truncated {
			description += " truncated"
		}
		descriptions = append(descriptions, description)
	}
	return descriptions
}

// receiveMessages reads the stream to its end and returns nil in place of io.EOF.
func receiveMessages(t *testing.T, client api_v3.QueryServiceClient, request *api_v3.GetTracesRequest) ([][]string, error) {
	stream, err := client.GetTraces(t.Context(), request)
	require.NoError(t, err)
	var messages [][]string
	for {
		message, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return messages, nil
		}
		if err != nil {
			return messages, err
		}
		messages = append(messages, describeMessage(message))
	}
}

func TestGetTraces_Stream(t *testing.T) {
	const (
		traceID1 = "00000000000000000000000000000001"
		traceID2 = "00000000000000000000000000000002"
	)
	tests := []struct {
		name         string
		slices       [][]tracestore.TraceChunk
		err          error
		wantMessages [][]string
		wantCode     codes.Code
		wantErr      string
	}{
		{
			name:     "no trace found",
			wantCode: codes.NotFound,
			wantErr:  "no trace found",
		},
		{
			name:         "one of the traces is found",
			slices:       [][]tracestore.TraceChunk{{traceChunk(2, false, "a")}},
			wantMessages: [][]string{{traceID2 + " [a]"}},
		},
		{
			name: "each slice is one message",
			slices: [][]tracestore.TraceChunk{
				{traceChunk(1, false, "a", "b")},
				{traceChunk(1, true, "c"), traceChunk(2, false, "d")},
			},
			wantMessages: [][]string{
				{traceID1 + " [a b]"},
				{traceID1 + " [c] truncated", traceID2 + " [d]"},
			},
		},
		{
			name: "a truncated chunk without spans",
			slices: [][]tracestore.TraceChunk{
				{traceChunk(1, false, "a")},
				{traceChunk(1, true)},
			},
			wantMessages: [][]string{
				{traceID1 + " [a]"},
				{traceID1 + " [] truncated"},
			},
		},
		{
			name:     "the storage fails before the first trace",
			err:      assert.AnError,
			wantCode: codes.Unknown,
			wantErr:  assert.AnError.Error(),
		},
		{
			name:         "the storage fails after a trace",
			slices:       [][]tracestore.TraceChunk{{traceChunk(1, false, "a")}},
			err:          assert.AnError,
			wantMessages: [][]string{{traceID1 + " [a]"}},
			wantCode:     codes.Unknown,
			wantErr:      assert.AnError.Error(),
		},
		{
			name:     "the query service refuses the limit of the request",
			err:      querysvc.ErrMaxSpansPerTraceTooHigh,
			wantCode: codes.InvalidArgument,
			wantErr:  "max_spans_per_trace is above the limit of the server",
		},
		{
			name:     "an interceptor denies access",
			err:      queryinterceptor.ErrAccessDenied,
			wantCode: codes.PermissionDenied,
			wantErr:  queryinterceptor.ErrAccessDenied.Error(),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stub := &getTracesStub{result: func(context.Context) iter.Seq2[[]tracestore.TraceChunk, error] {
				return func(yield func([]tracestore.TraceChunk, error) bool) {
					for _, chunks := range tt.slices {
						if !yield(chunks, nil) {
							return
						}
					}
					if tt.err != nil {
						yield(nil, tt.err)
					}
				}
			}}
			messages, err := receiveMessages(t, newGetTracesClient(t, stub), requestOf("1", "2"))
			assert.Equal(t, tt.wantMessages, messages)
			assert.Equal(t, tt.wantCode, status.Code(err))
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
			}
		})
	}
}

func TestGetTraces_RequestToQueryService(t *testing.T) {
	start, end := time.Unix(1, 2).UTC(), time.Unix(3, 4).UTC()
	stub := &getTracesStub{result: func(context.Context) iter.Seq2[[]tracestore.TraceChunk, error] {
		return asSeq2([]tracestore.TraceChunk{traceChunk(1, false, "a")})
	}}
	_, err := receiveMessages(t, newGetTracesClient(t, stub), &api_v3.GetTracesRequest{
		TraceIds: []*api_v3.GetTraceParams{
			{
				TraceId:       "1",
				StartTimeHint: start,
				EndTimeHint:   end,
			},
			{TraceId: "00000000000000010000000000000001"},
		},
		RawTraces:        true,
		MaxSpansPerTrace: 7,
	})
	require.NoError(t, err)
	assert.Equal(t, &querysvc.GetTraceParams{
		TraceIDs: []tracestore.GetTraceParams{
			{
				TraceID: pcommon.TraceID{15: 1},
				Start:   start,
				End:     end,
			},
			{TraceID: pcommon.TraceID{7: 1, 15: 1}},
		},
		RawTraces:        true,
		MaxSpansPerTrace: 7,
	}, stub.gotParams)
}

func TestGetTraces_MalformedTraceID(t *testing.T) {
	tests := []struct {
		name     string
		traceIDs []string
	}{
		{
			name:     "empty",
			traceIDs: []string{"1", ""},
		},
		{
			name:     "not hexadecimal",
			traceIDs: []string{"1", "Z"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stub := &getTracesStub{result: func(context.Context) iter.Seq2[[]tracestore.TraceChunk, error] {
				return asSeq2([]tracestore.TraceChunk{traceChunk(1, false, "a")})
			}}
			messages, err := receiveMessages(t, newGetTracesClient(t, stub), requestOf(tt.traceIDs...))
			assert.Empty(t, messages)
			assert.Equal(t, codes.InvalidArgument, status.Code(err))
			require.ErrorContains(t, err, "invalid query: malformed trace ID:")
			assert.Nil(t, stub.gotParams, "a malformed trace ID must not reach the query service")
		})
	}
}

func TestGetTraces_SendError(t *testing.T) {
	sendErr := status.Error(codes.Canceled, "the client is gone")
	pulledSlices := 0
	stub := &getTracesStub{result: func(context.Context) iter.Seq2[[]tracestore.TraceChunk, error] {
		return func(yield func([]tracestore.TraceChunk, error) bool) {
			for range 2 {
				pulledSlices++
				if !yield([]tracestore.TraceChunk{traceChunk(1, false, "a")}, nil) {
					return
				}
			}
		}
	}}
	h := &Handler{QueryService: stub}
	err := h.GetTraces(requestOf("1"), &fakeStream[api_v3.GetTracesResponse]{sendErr: sendErr})
	assert.Equal(t, codes.Canceled, status.Code(err))
	assert.Equal(t, 1, pulledSlices)
}

func TestGetTraces_ClientCancels(t *testing.T) {
	storageCallEnded := make(chan error, 1)
	stub := &getTracesStub{result: func(ctx context.Context) iter.Seq2[[]tracestore.TraceChunk, error] {
		return func(yield func([]tracestore.TraceChunk, error) bool) {
			if !yield([]tracestore.TraceChunk{traceChunk(1, false, "a")}, nil) {
				return
			}
			select {
			case <-ctx.Done():
				storageCallEnded <- ctx.Err()
				yield(nil, ctx.Err())
			case <-time.After(10 * time.Second):
				storageCallEnded <- errors.New("the call was not canceled")
			}
		}
	}}
	client := newGetTracesClient(t, stub)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stream, err := client.GetTraces(ctx, requestOf("1"))
	require.NoError(t, err)
	_, err = stream.Recv()
	require.NoError(t, err)
	cancel()
	_, err = stream.Recv()
	assert.Equal(t, codes.Canceled, status.Code(err))
	require.ErrorIs(t, <-storageCallEnded, context.Canceled)
}
