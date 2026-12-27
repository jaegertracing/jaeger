// Copyright (c) 2025 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"sync/atomic"

	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/jaegertracing/jaeger/internal/jptrace"
	"github.com/jaegertracing/jaeger/internal/proto-gen/storage/v2"
	expressionproto "github.com/jaegertracing/jaeger/internal/proto/expression/v1"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
)

var _ tracestore.Reader = (*TraceReader)(nil)

type TraceReader struct {
	client       storage.TraceReaderClient
	capabilities storage.CapabilitiesClient

	// cachedCaps holds the backend's answer once it has given one; the proto says capabilities
	// are stable for the lifetime of a connection. Failures are not cached, so a backend that
	// was not up yet is not mistaken for one that has answered. Racing callers may each ask,
	// which is harmless because they store the same answer.
	cachedCaps atomic.Pointer[tracestore.SearchCapabilities]
}

// NewTraceReader creates a TraceReader that communicates with a remote gRPC storage server.
// The provided gRPC connection is used exclusively for reading traces, meaning it is safe
// to enable instrumentation on the connection without risk of recursively generating traces.
func NewTraceReader(conn *grpc.ClientConn) *TraceReader {
	return &TraceReader{
		client:       storage.NewTraceReaderClient(conn),
		capabilities: storage.NewCapabilitiesClient(conn),
	}
}

// SearchCapabilities asks the remote backend what it supports and remembers the answer. A
// backend that does not serve the Capabilities service answers UNIMPLEMENTED, which becomes
// ErrUnsupported, so the caller assumes the least capable backend and a backend predating the
// service keeps working (RFC 0013 §3.6).
func (tr *TraceReader) SearchCapabilities(ctx context.Context) (tracestore.SearchCapabilities, error) {
	if caps := tr.cachedCaps.Load(); caps != nil {
		return *caps, nil
	}

	resp, err := tr.capabilities.GetCapabilities(ctx, &storage.GetCapabilitiesRequest{})
	if err != nil {
		if status.Code(err) == codes.Unimplemented {
			return tracestore.SearchCapabilities{}, fmt.Errorf(
				"remote storage does not report its capabilities: %w", errors.ErrUnsupported,
			)
		}
		return tracestore.SearchCapabilities{}, err
	}
	caps := tracestore.SearchCapabilities{
		WithoutServiceName:  resp.GetSearch().GetWithoutServiceName(),
		SameSpanConjunction: resp.GetSearch().GetSameSpanConjunction(),
		Filter:              fromProtoFilterCapabilities(resp.GetSearch().GetFilter()),
		Paginated:           resp.GetSearch().GetPaginated(),
		SpanSearch:          resp.GetSearch().GetSpanSearch(),
		SpanSorting:         resp.GetSearch().GetSpanSorting(),
	}
	tr.cachedCaps.Store(&caps)
	return caps, nil
}

func (tr *TraceReader) GetTraces(
	ctx context.Context,
	traceIDs ...tracestore.GetTraceParams,
) iter.Seq2[[]ptrace.Traces, error] {
	return func(yield func([]ptrace.Traces, error) bool) {
		query := []*storage.GetTraceParams{}
		for _, traceID := range traceIDs {
			query = append(query, &storage.GetTraceParams{
				TraceId:   traceID.TraceID[:],
				StartTime: traceID.Start,
				EndTime:   traceID.End,
			})
		}
		rpcCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		stream, err := tr.client.GetTraces(rpcCtx, &storage.GetTracesRequest{
			Query: query,
		})
		if err != nil {
			yield(nil, fmt.Errorf("failed to execute GetTraces: %w", err))
			return
		}
		for received, err := stream.Recv(); !errors.Is(err, io.EOF); received, err = stream.Recv() {
			if err != nil {
				yield(nil, fmt.Errorf("received error from grpc stream: %w", err))
				return
			}
			if !yield([]ptrace.Traces{received.ToTraces()}, nil) {
				return
			}
		}
	}
}

func (tr *TraceReader) GetServices(ctx context.Context) ([]string, error) {
	resp, err := tr.client.GetServices(ctx, &storage.GetServicesRequest{})
	if err != nil {
		return nil, fmt.Errorf("failed to execute GetServices: %w", err)
	}
	return resp.Services, nil
}

func (tr *TraceReader) GetOperations(
	ctx context.Context,
	params tracestore.OperationQueryParams,
) ([]tracestore.Operation, error) {
	resp, err := tr.client.GetOperations(ctx, &storage.GetOperationsRequest{
		Service:  params.ServiceName,
		SpanKind: params.SpanKind,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to execute GetOperations: %w", err)
	}
	operations := make([]tracestore.Operation, len(resp.Operations))
	for i, op := range resp.Operations {
		operations[i] = tracestore.Operation{
			Name:     op.Name,
			SpanKind: op.SpanKind,
		}
	}
	return operations, nil
}

func (tr *TraceReader) FindTraces(
	ctx context.Context,
	params tracestore.TraceQueryParams,
) iter.Seq2[[]ptrace.Traces, error] {
	return func(yield func([]ptrace.Traces, error) bool) {
		query, err := toProtoQueryParameters(params)
		if err != nil {
			yield(nil, err)
			return
		}
		rpcCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		stream, err := tr.client.FindTraces(rpcCtx, &storage.FindTracesRequest{Query: query})
		if err != nil {
			yield(nil, fmt.Errorf("failed to execute FindTraces: %w", readerError(err)))
			return
		}
		for received, err := stream.Recv(); !errors.Is(err, io.EOF); received, err = stream.Recv() {
			if err != nil {
				yield(nil, fmt.Errorf("received error from grpc stream: %w", readerError(err)))
				return
			}
			if !yield([]ptrace.Traces{received.ToTraces()}, nil) {
				return
			}
		}
	}
}

// readerError restores the error types marked by readerStatus at the storage boundary.
func readerError(err error) error {
	return tracestore.ErrorFromStatus(err, errorInfoDomain)
}

func (tr *TraceReader) FindTraceIDs(
	ctx context.Context,
	params tracestore.TraceQueryParams,
) iter.Seq2[tracestore.PageChunk[[]tracestore.FoundTraceID], error] {
	return func(yield func(tracestore.PageChunk[[]tracestore.FoundTraceID], error) bool) {
		query, err := toProtoQueryParameters(params)
		if err != nil {
			yield(tracestore.PageChunk[[]tracestore.FoundTraceID]{}, err)
			return
		}
		resp, err := tr.client.FindTraceIDs(ctx, &storage.FindTraceIDsRequest{Query: query})
		if err != nil {
			yield(tracestore.PageChunk[[]tracestore.FoundTraceID]{}, fmt.Errorf("failed to execute FindTraceIDs: %w", readerError(err)))
			return
		}
		foundTraceIDs := make([]tracestore.FoundTraceID, len(resp.TraceIds))
		for i, foundTraceID := range resp.TraceIds {
			foundTraceIDs[i] = tracestore.FoundTraceID{
				TraceID: traceIDFromBytes(foundTraceID.TraceId),
				Start:   foundTraceID.Start,
				End:     foundTraceID.End,
			}
		}
		yield(tracestore.PageChunk[[]tracestore.FoundTraceID]{
			Results:       foundTraceIDs,
			NextPageToken: tracestore.PageToken(resp.GetNextPageToken()),
		}, nil)
	}
}

func (tr *TraceReader) FindSpans(ctx context.Context, params tracestore.SpanQueryParams) iter.Seq2[tracestore.PageChunk[ptrace.Traces], error] {
	return func(yield func(tracestore.PageChunk[ptrace.Traces], error) bool) {
		query, err := toProtoSpanQuery(params)
		if err != nil {
			yield(tracestore.PageChunk[ptrace.Traces]{}, err)
			return
		}
		rpcCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		stream, err := tr.client.FindSpans(rpcCtx, &storage.FindSpansRequest{Query: query})
		if err != nil {
			yield(tracestore.PageChunk[ptrace.Traces]{}, fmt.Errorf("failed to execute FindSpans: %w", readerError(err)))
			return
		}
		for {
			resp, err := stream.Recv()
			if errors.Is(err, io.EOF) {
				return
			}
			if err != nil {
				yield(tracestore.PageChunk[ptrace.Traces]{}, fmt.Errorf("received error from grpc stream: %w", readerError(err)))
				return
			}
			traces := ptrace.NewTraces()
			if resp.Spans != nil {
				traces = resp.Spans.ToTraces()
			}
			if !yield(tracestore.PageChunk[ptrace.Traces]{Results: traces, NextPageToken: tracestore.PageToken(resp.NextPageToken)}, nil) {
				return
			}
		}
	}
}

func toProtoSpanQuery(params tracestore.SpanQueryParams) (*storage.SpanQueryParameters, error) {
	filter, err := expressionproto.CallToProto(params.Filter)
	if err != nil {
		return nil, err
	}
	query := &storage.SpanQueryParameters{
		StartTimeMin: params.StartTimeMin, StartTimeMax: params.StartTimeMax, Filter: filter,
		Pagination: &storage.Pagination{PageSize: params.Pagination.PageSize, PageToken: string(params.Pagination.PageToken)},
	}
	for _, term := range params.OrderBy {
		encoded, err := expressionproto.ToProto(term.Expression)
		if err != nil {
			return nil, err
		}
		query.OrderBy = append(query.OrderBy, &storage.SpanSortOrder{Expression: encoded, Direction: string(term.Direction)})
	}
	return query, nil
}

func (tr *TraceReader) FindTraceSummaries(
	ctx context.Context,
	params tracestore.TraceQueryParams,
) iter.Seq2[tracestore.PageChunk[[]tracestore.TraceSummary], error] {
	return func(yield func(tracestore.PageChunk[[]tracestore.TraceSummary], error) bool) {
		query, err := toProtoQueryParameters(params)
		if err != nil {
			yield(tracestore.PageChunk[[]tracestore.TraceSummary]{}, err)
			return
		}
		rpcCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		stream, err := tr.client.FindTraceSummaries(rpcCtx, &storage.FindTraceSummariesRequest{Query: query})
		if err != nil {
			yield(tracestore.PageChunk[[]tracestore.TraceSummary]{}, fmt.Errorf("failed to execute FindTraceSummaries: %w", readerError(err)))
			return
		}
		for {
			resp, err := stream.Recv()
			if errors.Is(err, io.EOF) {
				return
			}
			if err != nil {
				yield(tracestore.PageChunk[[]tracestore.TraceSummary]{}, fmt.Errorf("received error from grpc stream: %w", readerError(err)))
				return
			}
			chunk := tracestore.PageChunk[[]tracestore.TraceSummary]{
				Results:       convertSummaryBatch(resp.GetSummaries()),
				NextPageToken: tracestore.PageToken(resp.GetNextPageToken()),
			}
			if !yield(chunk, nil) {
				return
			}
		}
	}
}

func convertSummaryBatch(protos []*storage.TraceSummary) []tracestore.TraceSummary {
	batch := make([]tracestore.TraceSummary, len(protos))
	for i, ps := range protos {
		svcs := make([]tracestore.ServiceSummary, len(ps.GetServices()))
		for j, ss := range ps.GetServices() {
			svcs[j] = tracestore.ServiceSummary{
				Name:           ss.GetName(),
				SpanCount:      int(ss.GetSpanCount()),
				ErrorSpanCount: int(ss.GetErrorSpanCount()),
			}
		}
		batch[i] = tracestore.TraceSummary{
			TraceID:           traceIDFromBytes(ps.GetTraceId()),
			RootServiceName:   ps.GetRootServiceName(),
			RootOperationName: ps.GetRootOperationName(),
			MinStartTime:      jptrace.UnixNanoToTime(ps.GetMinStartTimeUnixNano()),
			MaxEndTime:        jptrace.UnixNanoToTime(ps.GetMaxEndTimeUnixNano()),
			SpanCount:         int(ps.GetSpanCount()),
			ErrorSpanCount:    int(ps.GetErrorSpanCount()),
			OrphanSpanCount:   int(ps.GetOrphanSpanCount()),
			Services:          svcs,
		}
	}
	return batch
}

// traceIDFromBytes converts a byte slice into a pcommon.TraceID.
// If the input is 8 bytes (a 64-bit trace ID), it is placed in the low 64-bit half,
// matching model.TraceIDFromBytes semantics.
func traceIDFromBytes(b []byte) pcommon.TraceID {
	var sizedTraceID [16]byte
	if len(b) == 8 {
		copy(sizedTraceID[8:], b)
	} else {
		copy(sizedTraceID[:], b)
	}
	return pcommon.TraceID(sizedTraceID)
}

// toProtoQueryParameters encodes a query for the remote server. Encoding the filter can fail, for
// a tree the wire has no form for, and asking here rather than at each RPC keeps that one refusal in
// one place: the alternative is sending a query whose filter went missing, which reads to the server
// as a search with no predicates.
func toProtoQueryParameters(t tracestore.TraceQueryParams) (*storage.TraceQueryParameters, error) {
	filter, err := expressionproto.CallToProto(t.Filter)
	if err != nil {
		return nil, fmt.Errorf("cannot send the query filter: %w", err)
	}
	// The HTTP query parser already refuses a SearchDepth outside this range,
	// but other callers (MCP, gRPC query, tests) can set it without going
	// through that parser. This client still has to refuse values that will
	// not encode cleanly as a protobuf search window.
	if t.SearchDepth > tracestore.MaxSearchDepth {
		return nil, fmt.Errorf("SearchDepth must be in [0, %d]", tracestore.MaxSearchDepth)
	}
	attributes, err := convertMapToKeyValueList(t.Attributes)
	if err != nil {
		return nil, fmt.Errorf("cannot send the query attributes: %w", err)
	}
	q := &storage.TraceQueryParameters{
		ServiceName:   t.ServiceName,
		OperationName: t.OperationName,
		Attributes:    attributes,
		StartTimeMin:  t.StartTimeMin,
		StartTimeMax:  t.StartTimeMax,
		DurationMin:   t.DurationMin,
		DurationMax:   t.DurationMax,
		SearchDepth:   int32(t.SearchDepth),
		Filter:        filter,
	}
	if t.Pagination != nil {
		q.Pagination = &storage.Pagination{
			PageSize:  t.Pagination.PageSize,
			PageToken: string(t.Pagination.PageToken),
		}
	}
	return q, nil
}

// convertMapToKeyValueList refuses a value with no wire form at any depth and names the path to it:
// the server refuses a value with no type set, and a nil array element fails marshaling.
func convertMapToKeyValueList(m pcommon.Map) ([]*storage.KeyValue, error) {
	keyValues := make([]*storage.KeyValue, 0, m.Len())
	var err error
	m.Range(func(k string, v pcommon.Value) bool {
		var av *storage.AnyValue
		av, err = convertValueToAnyValue(v)
		if err != nil {
			err = fmt.Errorf("key %q: %w", k, err)
			return false
		}
		keyValues = append(keyValues, &storage.KeyValue{Key: k, Value: av})
		return true
	})
	if err != nil {
		return nil, err
	}
	return keyValues, nil
}

func convertValueToAnyValue(v pcommon.Value) (*storage.AnyValue, error) {
	switch v.Type() {
	case pcommon.ValueTypeStr:
		return &storage.AnyValue{
			Value: &storage.AnyValue_StringValue{
				StringValue: v.Str(),
			},
		}, nil
	case pcommon.ValueTypeBool:
		return &storage.AnyValue{
			Value: &storage.AnyValue_BoolValue{
				BoolValue: v.Bool(),
			},
		}, nil
	case pcommon.ValueTypeInt:
		return &storage.AnyValue{
			Value: &storage.AnyValue_IntValue{
				IntValue: v.Int(),
			},
		}, nil
	case pcommon.ValueTypeDouble:
		return &storage.AnyValue{
			Value: &storage.AnyValue_DoubleValue{
				DoubleValue: v.Double(),
			},
		}, nil
	case pcommon.ValueTypeBytes:
		raw := v.Bytes().AsRaw()
		if raw == nil {
			raw = []byte{} // the wire drops a nil oneof payload, which the server reads as an unset value
		}
		return &storage.AnyValue{
			Value: &storage.AnyValue_BytesValue{
				BytesValue: raw,
			},
		}, nil
	case pcommon.ValueTypeSlice:
		arr := v.Slice()
		arrayValues := make([]*storage.AnyValue, 0, arr.Len())
		for i := 0; i < arr.Len(); i++ {
			elem, err := convertValueToAnyValue(arr.At(i))
			if err != nil {
				return nil, fmt.Errorf("index %d: %w", i, err)
			}
			arrayValues = append(arrayValues, elem)
		}
		return &storage.AnyValue{
			Value: &storage.AnyValue_ArrayValue{
				ArrayValue: &storage.ArrayValue{
					Values: arrayValues,
				},
			},
		}, nil
	case pcommon.ValueTypeMap:
		kvList, err := convertMapToKeyValueList(v.Map())
		if err != nil {
			return nil, err
		}
		return &storage.AnyValue{
			Value: &storage.AnyValue_KvlistValue{
				KvlistValue: &storage.KeyValueList{Values: kvList},
			},
		}, nil
	default:
		return nil, fmt.Errorf("%s value has no wire form", v.Type())
	}
}
