// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package apiv3

import (
	"fmt"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
	"github.com/jaegertracing/jaeger/internal/jptrace"
	"github.com/jaegertracing/jaeger/internal/proto/api_v3"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/v1adapter"
)

// GetTraces implements api_v3.QueryServiceServer's GetTraces
func (h *Handler) GetTraces(request *api_v3.GetTracesRequest, stream api_v3.QueryService_GetTracesServer) error {
	params, err := getTraceParams(request)
	if err != nil {
		return asStatusError(err)
	}
	traceFound := false
	for chunks, err := range h.QueryService.GetTraces(stream.Context(), params) {
		if err != nil {
			return asStatusError(err)
		}
		traceFound = true
		if err := stream.Send(&api_v3.GetTracesResponse{Chunks: toProtoTraceChunks(chunks)}); err != nil {
			return err
		}
	}
	if !traceFound {
		return status.Error(codes.NotFound, "no trace found")
	}
	return nil
}

func getTraceParams(request *api_v3.GetTracesRequest) (querysvc.GetTraceParams, error) {
	requestedTraceIDs := request.GetTraceIds()
	traceIDs := make([]tracestore.GetTraceParams, len(requestedTraceIDs))
	for i, params := range requestedTraceIDs {
		traceID, err := model.TraceIDFromString(params.GetTraceId())
		if err != nil {
			return querysvc.GetTraceParams{}, fmt.Errorf("%w: malformed trace ID: %w", tracestore.ErrInvalidQuery, err)
		}
		traceIDs[i] = tracestore.GetTraceParams{
			TraceID: v1adapter.FromV1TraceID(traceID),
			Start:   params.GetStartTimeHint(),
			End:     params.GetEndTimeHint(),
		}
	}
	return querysvc.GetTraceParams{
		TraceIDs:         traceIDs,
		RawTraces:        request.GetRawTraces(),
		MaxSpansPerTrace: int(request.GetMaxSpansPerTrace()),
	}, nil
}

func toProtoTraceChunks(chunks []tracestore.TraceChunk) []*api_v3.TraceChunk {
	out := make([]*api_v3.TraceChunk, len(chunks))
	for i, chunk := range chunks {
		spans := jptrace.TracesData(chunk.Spans)
		out[i] = &api_v3.TraceChunk{
			TraceId:   chunk.TraceID[:],
			Spans:     &spans,
			Truncated: chunk.Truncated,
		}
	}
	return out
}
