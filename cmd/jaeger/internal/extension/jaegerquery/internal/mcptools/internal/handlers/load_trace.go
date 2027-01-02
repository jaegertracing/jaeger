// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package handlers

import (
	"context"
	"errors"
	"fmt"
	"iter"

	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
)

type queryServiceGetTracesInterface interface {
	GetTraces(ctx context.Context, params querysvc.GetTraceParams) iter.Seq2[[]tracestore.TraceChunk, error]
}

// loadTrace returns the one trace that params asks for, with its chunks merged. The result is
// Truncated when any of the chunks is. It returns an error when the trace is not found.
func loadTrace(
	ctx context.Context,
	queryService queryServiceGetTracesInterface,
	params querysvc.GetTraceParams,
) (tracestore.TraceChunk, error) {
	for trace, err := range querysvc.AggregateTraceChunks(queryService.GetTraces(ctx, params)) {
		if err != nil {
			return tracestore.TraceChunk{}, fmt.Errorf("failed to get trace: %w", err)
		}
		return trace, nil
	}
	return tracestore.TraceChunk{}, errors.New("trace not found")
}
